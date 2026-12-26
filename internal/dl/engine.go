// Package dl implements a segmented parallel download engine with resume
// support and a single-stream fallback for servers without range support.
package dl

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultConnections is the default number of parallel range requests.
	DefaultConnections = 16
	// MaxConnections caps per-download concurrency.
	MaxConnections = 32
	// MinSegmentSize is the smallest range we are willing to split into.
	MinSegmentSize = 4 << 20 // 4 MiB
	// minChunk bounds how fine the adaptive range queue may split the file.
	minChunk = 1 << 20 // 1 MiB
	// chunkGiveUp is the number of queue-level failures of one range before
	// the segmented path aborts and the caller falls back to one stream.
	chunkGiveUp = 3
	// metaSuffix marks the resume-state sidecar of an output file.
	metaSuffix = ".turbo.json"
	// segRetries bounds per-segment attempts before the segmented path fails.
	segRetries = 4
)

// Options configures one download.
type Options struct {
	URL         string
	Output      string // target path; empty derives from URL
	Connections int    // parallel segments (1 = single stream)
	Quiet       bool   // suppress progress rendering
	UserAgent   string
	Header      http.Header // extra request headers
	NoProxy     bool        // ignore http_proxy/https_proxy env (daemon paths use this to avoid loops)
	Mirrors     []string    // alternate URLs for the same file (chunk round-robin)
	SHA256      string      // if set, verify the downloaded file against this digest
}

// Result summarizes a finished download.
type Result struct {
	ETag        string // server validator of the downloaded content
	Path        string
	Size        int64
	Transferred int64 // bytes actually moved this run (Size minus resumed prefix)
	Connections int
	Resumed     bool
	Duration    time.Duration
	Speed       float64 // bytes per second over the whole run
}

// probeResult captures what the server supports before transferring.
type probeResult struct {
	finalURL     string
	size         int64 // -1 if unknown
	acceptRanges bool
	etag         string
	lastModified string
	hosts        []string // primary final URL plus verified mirror URLs
}

func newTransport() *http.Transport {
	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		// Segments must ride separate TCP streams to defeat per-connection
		// throttling, so HTTP/2 multiplexing is deliberately off.
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          256,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		DisableCompression:    true,
		TLSClientConfig:       &tls.Config{},
	}
}

// Do downloads opt.URL to opt.Output, resuming an interrupted attempt when
// possible. It falls back to a single stream when the server does not
// support range requests or segments keep failing.
func Do(ctx context.Context, opt Options) (*Result, error) {
	if opt.Connections <= 0 {
		opt.Connections = DefaultConnections
	}
	if isSFTP(opt.URL) {
		res, err := sftpDo(ctx, opt)
		if err == nil {
			err = verifySHA256(res.Path, opt.SHA256)
		}
		return res, err
	}
	if opt.Connections > MaxConnections {
		opt.Connections = MaxConnections
	}
	if opt.UserAgent == "" {
		opt.UserAgent = "turbo/0.1 (terminal download accelerator)"
	}
	tr := newTransport()
	if opt.NoProxy {
		tr.Proxy = nil
	}
	client := &http.Client{Transport: tr}

	pr, err := probeAll(ctx, client, opt)
	if err != nil {
		return nil, err
	}
	out := opt.Output
	if out == "" {
		out = FileNameFromURL(pr.finalURL)
	}
	if dir := filepath.Dir(out); dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}

	start := time.Now()
	rep := newReporter(opt.Quiet, out, pr.size)
	defer rep.finish()

	var (
		res   *Result
		dlErr error
	)
	if pr.acceptRanges && pr.size > 2*MinSegmentSize && opt.Connections > 1 {
		res, dlErr = downloadSegmented(ctx, client, pr, out, opt, rep)
		if dlErr != nil && ctx.Err() == nil {
			// Unrecoverable segment failure (or the content changed under
			// us): start over with one stream.
			res, dlErr = downloadSingle(ctx, client, pr, out, opt, rep)
		}
	} else {
		res, dlErr = downloadSingle(ctx, client, pr, out, opt, rep)
	}
	if dlErr != nil {
		return nil, dlErr
	}
	res.Duration = time.Since(start)
	res.Duration = time.Since(start)
	moved := res.Transferred
	if moved <= 0 {
		moved = res.Size
	}
	if res.Duration > 0 {
		res.Speed = float64(moved) / res.Duration.Seconds()
	}
	res.ETag = pr.etag
	res.Path = out
	if err := verifySHA256(res.Path, opt.SHA256); err != nil {
		return nil, err
	}
	return res, nil
}

// downloadSegmented splits the file into ranges fetched over independent
// connections and writes them into a sparse .part via WriteAt.
func downloadSegmented(ctx context.Context, client *http.Client, pr *probeResult, out string, opt Options, rep *reporter) (*Result, error) {
	part := out + ".part"
	meta := out + metaSuffix

	var segs []segment
	resumed := false
	if st, ok := loadState(meta); ok && st.matches(pr) {
		segs = st.segments()
		resumed = true
	} else {
		os.Remove(meta)
	}
	if len(segs) == 0 {
		segs = newSegments(pr.size, optimalChunkCount(pr.size, opt.Connections))
	}
	base := int64(0)
	for i := range segs {
		base += segs[i].done.Load()
	}
	rep.setBase(base)

	f, err := os.OpenFile(part, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if err := f.Truncate(pr.size); err != nil {
		return nil, err
	}

	save := func() {
		st := fileState{URL: pr.finalURL, Size: pr.size, ETag: pr.etag, LastModified: pr.lastModified, Updated: time.Now()}
		for i := range segs {
			st.Segments = append(st.Segments, segs[i].state())
		}
		writeState(meta, &st)
	}
	if resumed {
		save()
	}

	// Persist progress periodically so Ctrl-C can resume mid-segment.
	stop := make(chan struct{})
	saved := make(chan struct{})
	go func() {
		defer close(saved)
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-stop:
				save()
				return
			case <-t.C:
				save()
			case <-ctx.Done():
				save()
				return
			}
		}
	}()

	err = fetchSegments(ctx, client, pr, opt, f, segs, rep)
	close(stop)
	<-saved
	if err != nil {
		return nil, err
	}
	for i := range segs {
		if segs[i].done.Load() != segs[i].end-segs[i].start+1 {
			return nil, fmt.Errorf("dl: segment %d incomplete", i)
		}
	}
	os.Remove(meta)
	if err := os.Rename(part, out); err != nil {
		return nil, err
	}
	conns := opt.Connections
	if conns > len(segs) {
		conns = len(segs)
	}
	return &Result{Size: pr.size, Transferred: pr.size - base, Connections: conns, Resumed: resumed}, nil
}

// fetchSegments runs opt.Connections workers over a shared queue of ranges.
// Every worker always grabs the largest unfinished range, so completed
// workers converge on the tail instead of idling, and slow or stalled
// connections simply get fewer ranges. Failed ranges are requeued for
// another worker (and another host, when mirrors are configured) before the
// segmented path is declared dead.
func fetchSegments(ctx context.Context, client *http.Client, pr *probeResult, opt Options, f *os.File, segs []segment, rep *reporter) error {
	q := newChunkQueue(segs)

	workers := opt.Connections
	if workers > len(segs) {
		workers = len(segs)
	}
	rep.setConns(workers)

	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
	)
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for {
				s, idx := q.take()
				if s == nil {
					return
				}
				if err := s.fetch(ctx, client, pr, opt, f, rep, idx); err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					mu.Unlock()
				}
				q.done(s, ctx.Err() != nil)
			}
		}()
	}
	wg.Wait()

	complete := true
	for i := range segs {
		if segs[i].done.Load() != segs[i].end-segs[i].start+1 {
			complete = false
			break
		}
	}
	if complete {
		return nil
	}
	return firstErr
}

// chunkQueue hands out unfinished ranges to workers, largest first, one
// holder per range. It replaces the fixed one-segment-per-worker split:
// with N*4 fine-grained ranges the tail of the file is always downloaded
// by whichever connections are still free.
type chunkQueue struct {
	mu     sync.Mutex
	cond   *sync.Cond
	segs   []*segment
	active int
	gaveUp bool
}

func newChunkQueue(segs []segment) *chunkQueue {
	q := &chunkQueue{segs: make([]*segment, len(segs))}
	for i := range segs {
		q.segs[i] = &segs[i]
	}
	q.cond = sync.NewCond(&q.mu)
	return q
}

// take blocks until an unheld range with remaining bytes exists and returns
// it with its index, or nil when everything is fetched or a range exhausted
// its retry budget.
func (q *chunkQueue) take() (*segment, int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for {
		if q.gaveUp {
			return nil, -1
		}
		var (
			best    *segment
			bestRem int64
			bestIdx = -1
		)
		for i, s := range q.segs {
			if s.inFlight {
				continue
			}
			rem := s.end - s.start + 1 - s.done.Load()
			if rem > 0 && rem > bestRem {
				best, bestRem, bestIdx = s, rem, i
			}
		}
		if best != nil {
			best.inFlight = true
			q.active++
			return best, bestIdx
		}
		if q.active == 0 {
			return nil, -1 // nothing left to fetch
		}
		q.cond.Wait()
	}
}

// done releases a held range. Failed ranges go back into the queue until
// they exhaust chunkGiveUp attempts, which stops the segmented path and
// lets the caller fall back to a single stream.
func (q *chunkQueue) done(s *segment, cancelled bool) {
	q.mu.Lock()
	q.active--
	s.inFlight = false
	if cancelled {
		q.gaveUp = true
	}
	s.attempts++
	rem := s.end - s.start + 1 - s.done.Load()
	if rem > 0 && s.attempts >= chunkGiveUp {
		q.gaveUp = true
	}
	q.cond.Broadcast()
	q.mu.Unlock()
}

// segment is one [start,end] inclusive range; done counts bytes already
// written to disk. inFlight and attempts are guarded by the chunkQueue
// mutex; done is updated atomically by the owning worker.
type segment struct {
	start, end int64
	done       atomic.Int64
	inFlight   bool
	attempts   int
}

func (s *segment) state() segState {
	return segState{Start: s.start, End: s.end, Done: s.done.Load()}
}

// fetch downloads one range with retries, writing into the file at the
// right offset until the segment is complete. With mirrors configured the
// attempt rotates across hosts; If-Range is only sent to a single host
// because mirror ETags can legitimately differ.
func (s *segment) fetch(ctx context.Context, client *http.Client, pr *probeResult, opt Options, f *os.File, rep *reporter, idx int) error {
	var lastErr error
	for attempt := 0; attempt < segRetries; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(attempt) * 500 * time.Millisecond):
			}
		}
		off := s.start + s.done.Load()
		if off > s.end {
			return nil
		}
		url := pr.finalURL
		if len(pr.hosts) > 1 {
			url = pr.hosts[(idx+attempt)%len(pr.hosts)]
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		applyHeaders(req, opt)
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", off, s.end))
		if pr.etag != "" && len(pr.hosts) == 1 {
			req.Header.Set("If-Range", pr.etag)
		}
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
			resp.Body.Close()
			if s.done.Load() >= s.end-s.start+1 {
				return nil
			}
			lastErr = fmt.Errorf("dl: 416 for range %d-%d (%d done)", s.start, s.end, s.done.Load())
			continue
		}
		if resp.StatusCode != http.StatusPartialContent {
			io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			resp.Body.Close()
			lastErr = fmt.Errorf("dl: range request answered %d", resp.StatusCode)
			continue
		}
		if cr := resp.Header.Get("Content-Range"); cr != "" {
			if start, ok := contentRangeStart(cr); ok && start != off {
				io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
				resp.Body.Close()
				lastErr = fmt.Errorf("dl: %s returned offset %d, want %d", hostLabel(url), start, off)
				continue
			}
		}
		lastErr = s.stream(ctx, &bodyWatchdog{rc: resp.Body, idle: 30 * time.Second}, f, off, rep)
		resp.Body.Close()
		if lastErr == nil && s.done.Load() >= s.end-s.start+1 {
			return nil
		}
		if lastErr == nil {
			lastErr = fmt.Errorf("dl: short response for range %d-%d", s.start, s.end)
		}
	}
	return lastErr
}

// stream copies the response body into f at off until EOF.
func (s *segment) stream(ctx context.Context, r io.Reader, f *os.File, off int64, rep *reporter) error {
	buf := make([]byte, 256<<10)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			wn, werr := f.WriteAt(buf[:n], off)
			if werr != nil {
				return werr
			}
			off += int64(wn)
			s.done.Add(int64(wn))
			rep.add(int64(wn))
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
}

// bodyWatchdog aborts a stalled transfer: if no bytes arrive within idle,
// the body is closed, which unblocks a pending Read with an error so the
// retry/rebalance logic can kick in. Without it a hung connection would
// silently stall the whole download forever.
type bodyWatchdog struct {
	rc   io.ReadCloser
	idle time.Duration
	t    *time.Timer
}

func (b *bodyWatchdog) Read(p []byte) (int, error) {
	if b.t == nil {
		b.t = time.AfterFunc(b.idle, func() { b.rc.Close() })
	} else {
		b.t.Reset(b.idle)
	}
	n, err := b.rc.Read(p)
	if n > 0 {
		b.t.Reset(b.idle)
	}
	return n, err
}

func (b *bodyWatchdog) stop() {
	if b.t != nil {
		b.t.Stop()
	}
}

// downloadSingle streams the file over one connection, resuming from a
// previous .part when the server supports ranges.
func downloadSingle(ctx context.Context, client *http.Client, pr *probeResult, out string, opt Options, rep *reporter) (*Result, error) {
	part := out + ".part"

	// A leftover segmented state means the part file is sparse (has holes),
	// so its length is not a valid resume offset: start over.
	if _, err := os.Stat(out + metaSuffix); err == nil {
		os.Remove(out + metaSuffix)
		_ = os.Remove(part)
	}

	rep.setConns(1)

	offset := int64(0)
	if st, err := os.Stat(part); err == nil {
		offset = st.Size()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, pr.finalURL, nil)
	if err != nil {
		return nil, err
	}
	applyHeaders(req, opt)
	appendMode := false
	if offset > 0 && pr.acceptRanges {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
		appendMode = true
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusPartialContent && appendMode:
		// resuming from offset
	case resp.StatusCode == http.StatusRequestedRangeNotSatisfiable && appendMode && pr.size >= 0 && offset == pr.size:
		// everything was already downloaded, just never renamed
		return finishSingle(out, pr.size, 0, true)
	case resp.StatusCode == http.StatusOK:
		if appendMode { // server ignored the range: restart from scratch
			offset = 0
			appendMode = false
		}
	default:
		return nil, fmt.Errorf("dl: unexpected status %d for %s", resp.StatusCode, pr.finalURL)
	}

	flags := os.O_WRONLY | os.O_CREATE
	if appendMode && offset > 0 {
		flags |= os.O_APPEND
	} else {
		flags |= os.O_TRUNC
	}
	f, err := os.OpenFile(part, flags, 0o644)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	rep.setBase(offset)

	buf := make([]byte, 256<<10)
	bw := &bodyWatchdog{rc: resp.Body, idle: 30 * time.Second}
	defer bw.stop()
	var written int64
	var rerr error
	for {
		var n int
		n, rerr = bw.Read(buf)
		if n > 0 {
			if _, werr := f.Write(buf[:n]); werr != nil {
				return nil, werr
			}
			written += int64(n)
			rep.add(int64(n))
		}
		if rerr != nil {
			if rerr == io.EOF {
				rerr = nil
			}
			break
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	if rerr != nil {
		return nil, rerr
	}

	size := offset + written
	if pr.size >= 0 && size != pr.size {
		return nil, fmt.Errorf("dl: got %d bytes, want %d", size, pr.size)
	}
	return finishSingle(out, size, written, appendMode && offset > 0)
}

func finishSingle(out string, size int64, transferred int64, resumed bool) (*Result, error) {
	if err := os.Rename(out+".part", out); err != nil {
		return nil, err
	}
	return &Result{Size: size, Transferred: transferred, Connections: 1, Resumed: resumed}, nil
}

// segState is the JSON shape of one segment in the resume sidecar.
type segState struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"` // inclusive
	Done  int64 `json:"done"`
}

// fileState is the resume sidecar persisted next to the .part file.
type fileState struct {
	URL          string     `json:"url"`
	Size         int64      `json:"size"`
	ETag         string     `json:"etag,omitempty"`
	LastModified string     `json:"last_modified,omitempty"`
	Segments     []segState `json:"segments"`
	Updated      time.Time  `json:"updated"`
}

func (st *fileState) segments() []segment {
	out := make([]segment, len(st.Segments))
	for i, s := range st.Segments {
		done := s.Done
		max := s.End - s.Start + 1
		if done < 0 {
			done = 0
		}
		if done > max {
			done = max
		}
		out[i] = segment{start: s.Start, end: s.End}
		out[i].done.Store(done)
	}
	return out
}

// matches reports whether the persisted state describes the same remote
// content as the fresh probe.
func (st *fileState) matches(pr *probeResult) bool {
	if st.Size != pr.size || len(st.Segments) == 0 {
		return false
	}
	if pr.etag != "" && st.ETag != "" {
		return st.ETag == pr.etag
	}
	if pr.lastModified != "" && st.LastModified != "" {
		return st.LastModified == pr.lastModified
	}
	return true // same size, nothing stronger to compare
}

func loadState(path string) (*fileState, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var st fileState
	if json.Unmarshal(b, &st) != nil {
		return nil, false
	}
	return &st, true
}

func writeState(path string, st *fileState) {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return
	}
	tmp := path + ".tmp"
	if os.WriteFile(tmp, b, 0o644) == nil {
		os.Rename(tmp, path)
	}
}

// optimalChunkCount picks a range granularity of ~4 ranges per connection.
// Fine-grained ranges let workers rebalance around slow connections and
// converge on the tail; the 1 MiB floor and 256-range cap keep request
// overhead negligible.
func optimalChunkCount(size int64, workers int) int {
	if workers < 1 {
		workers = 1
	}
	n := int64(workers) * 4
	if max := size / minChunk; n > max {
		n = max
	}
	if n > 256 {
		n = 256
	}
	if n < 1 {
		n = 1
	}
	return int(n)
}

func newSegments(size int64, n int) []segment {
	if n < 1 {
		n = 1
	}
	if size/minChunk < int64(n) {
		n = int(size / minChunk)
		if n < 1 {
			n = 1
		}
	}
	chunk := size / int64(n)
	segs := make([]segment, 0, n)
	var start int64
	for i := 0; i < n; i++ {
		end := start + chunk - 1
		if i == n-1 {
			end = size - 1
		}
		segs = append(segs, segment{start: start, end: end})
		start = end + 1
	}
	return segs
}

// probeAll probes the primary URL and all mirrors concurrently, keeps the
// first reachable source as primary and appends compatible mirrors (same
// size, range support) as extra hosts for chunk round-robin.
func probeAll(ctx context.Context, client *http.Client, opt Options) (*probeResult, error) {
	urls := append([]string{opt.URL}, opt.Mirrors...)
	probes := make([]*probeResult, len(urls))
	var wg sync.WaitGroup
	for i, u := range urls {
		wg.Add(1)
		go func(i int, u string) {
			defer wg.Done()
			p, err := probe(ctx, client, Options{URL: u, UserAgent: opt.UserAgent, Header: opt.Header})
			if err == nil {
				probes[i] = p
			}
		}(i, u)
	}
	wg.Wait()

	var primary *probeResult
	for _, p := range probes {
		if p == nil {
			continue
		}
		if primary == nil {
			primary = p
			continue
		}
		if p.acceptRanges && primary.acceptRanges && p.size == primary.size {
			primary.hosts = append(primary.hosts, p.finalURL)
		}
	}
	if primary == nil {
		return nil, fmt.Errorf("dl: no reachable source among %d URLs", len(urls))
	}
	primary.hosts = append([]string{primary.finalURL}, primary.hosts...)
	return primary, nil
}

// verifySHA256 checks the finished file against a user-supplied digest.
// On mismatch the file is deleted and an error returned.
func verifySHA256(path, want string) error {
	want = strings.ToLower(strings.TrimSpace(want))
	if want == "" {
		return nil
	}
	if len(want) != 64 {
		return fmt.Errorf("dl: --sha256 wants 64 hex chars, got %d", len(want))
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		os.Remove(path)
		return fmt.Errorf("dl: checksum mismatch: got %s want %s", got, want)
	}
	return nil
}

func hostLabel(link string) string {
	if u, err := url.Parse(link); err == nil {
		return u.Host
	}
	return "host"
}

// probe issues a ranged GET for the first byte to discover size, range
// support and validators, following redirects to the final URL.
func probe(ctx context.Context, client *http.Client, opt Options) (*probeResult, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, opt.URL, nil)
	if err != nil {
		return nil, err
	}
	applyHeaders(req, opt)
	req.Header.Set("Range", "bytes=0-0")
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))

	pr := &probeResult{
		finalURL:     resp.Request.URL.String(),
		size:         -1,
		etag:         resp.Header.Get("ETag"),
		lastModified: resp.Header.Get("Last-Modified"),
	}
	switch resp.StatusCode {
	case http.StatusPartialContent:
		pr.acceptRanges = true
		if total, ok := contentRangeTotal(resp.Header.Get("Content-Range")); ok {
			pr.size = total
		}
	case http.StatusOK:
		if resp.ContentLength > 0 {
			pr.size = resp.ContentLength
		}
	default:
		return nil, fmt.Errorf("dl: unexpected status %d for %s", resp.StatusCode, opt.URL)
	}
	return pr, nil
}

func contentRangeTotal(v string) (int64, bool) {
	_, total, ok := strings.Cut(v, "/")
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(total), 10, 64)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

func contentRangeStart(v string) (int64, bool) {
	v = strings.TrimPrefix(v, "bytes ")
	first, _, ok := strings.Cut(v, "-")
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(first), 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func applyHeaders(req *http.Request, opt Options) {
	req.Header.Set("User-Agent", opt.UserAgent)
	for k, vs := range opt.Header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
}
