// Package dl implements a segmented parallel download engine with resume
// support and a single-stream fallback for servers without range support.
package dl

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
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
	DefaultConnections = 8
	// MaxConnections caps per-download concurrency.
	MaxConnections = 32
	// MinSegmentSize is the smallest range we are willing to split into.
	MinSegmentSize = 4 << 20 // 4 MiB
	// metaSuffix marks the resume-state sidecar of an output file.
	metaSuffix = ".turbo.json"
	// segRetries bounds per-segment attempts before the segmented path fails.
	segRetries = 4
)

// Options configures one download.
type Options struct {
	URL         string
	Output      string      // target path; empty derives from URL
	Connections int         // parallel segments (1 = single stream)
	Quiet       bool        // suppress progress rendering
	UserAgent   string
	Header      http.Header // extra request headers
	NoProxy     bool        // ignore http_proxy/https_proxy env (daemon paths use this to avoid loops)
}

// Result summarizes a finished download.
type Result struct {
	ETag        string      // server validator of the downloaded content
	Path        string
	Size        int64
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
		return sftpDo(ctx, opt)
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

	pr, err := probe(ctx, client, opt)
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
	if res.Duration > 0 {
		res.Speed = float64(res.Size) / res.Duration.Seconds()
	}
	res.ETag = pr.etag
	res.Path = out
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
		segs = newSegments(pr.size, opt.Connections)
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
	return &Result{Size: pr.size, Connections: len(segs), Resumed: resumed}, nil
}

// fetchSegments runs opt.Connections workers over the segment list and
// returns the first fatal error, if any.
func fetchSegments(ctx context.Context, client *http.Client, pr *probeResult, opt Options, f *os.File, segs []segment, rep *reporter) error {
	queue := make(chan *segment)
	go func() {
		defer close(queue)
		for i := range segs {
			queue <- &segs[i]
		}
	}()

	workers := opt.Connections
	if workers > len(segs) {
		workers = len(segs)
	}

	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
		failed   atomic.Bool
	)
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for s := range queue {
				if failed.Load() || ctx.Err() != nil {
					continue // drain the queue without fetching
				}
				if err := s.fetch(ctx, client, pr, opt, f, rep); err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					mu.Unlock()
					failed.Store(true)
				}
			}
		}()
	}
	wg.Wait()
	return firstErr
}

// segment is one [start,end] inclusive range; done counts bytes already
// written to disk.
type segment struct {
	start, end int64
	done       atomic.Int64
}

func (s *segment) state() segState {
	return segState{Start: s.start, End: s.end, Done: s.done.Load()}
}

// fetch downloads one range with retries, writing into the file at the
// right offset until the segment is complete.
func (s *segment) fetch(ctx context.Context, client *http.Client, pr *probeResult, opt Options, f *os.File, rep *reporter) error {
	var lastErr error
	for attempt := 0; attempt < segRetries; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(attempt) * 2 * time.Second):
			}
		}
		off := s.start + s.done.Load()
		if off > s.end {
			return nil
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, pr.finalURL, nil)
		if err != nil {
			return err
		}
		applyHeaders(req, opt)
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", off, s.end))
		if pr.etag != "" {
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
		lastErr = s.stream(ctx, resp.Body, f, off, rep)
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
		return finishSingle(out, pr.size, true)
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
	var written int64
	var rerr error
	for {
		var n int
		n, rerr = resp.Body.Read(buf)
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
	return finishSingle(out, size, appendMode && offset > 0)
}

func finishSingle(out string, size int64, resumed bool) (*Result, error) {
	if err := os.Rename(out+".part", out); err != nil {
		return nil, err
	}
	return &Result{Size: size, Connections: 1, Resumed: resumed}, nil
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

func newSegments(size int64, n int) []segment {
	if n < 1 {
		n = 1
	}
	if size/MinSegmentSize < int64(n) {
		n = int(size / MinSegmentSize)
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

func applyHeaders(req *http.Request, opt Options) {
	req.Header.Set("User-Agent", opt.UserAgent)
	for k, vs := range opt.Header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
}
