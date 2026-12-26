package dl

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
	"net/url"
)

// sftpDo downloads opt.URL (sftp://user@host:port/abs/path) using parallel
// SSH connections, each reading its own range — mirrors the HTTP engine.
func sftpDo(ctx context.Context, opt Options) (*Result, error) {
	t, err := parseSFTP(opt.URL)
	if err != nil {
		return nil, err
	}
	probeConn, err := sftpDial(t)
	if err != nil {
		return nil, err
	}
	st, err := probeConn.Stat(t.remote)
	if err != nil {
		probeConn.Close()
		return nil, fmt.Errorf("dl: sftp stat %s: %v", t.remote, err)
	}
	size := st.Size()
	probeConn.Close()

	out := opt.Output
	if out == "" {
		out = FileNameFromURL(opt.URL)
	}
	if dir := filepath.Dir(out); dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}

	start := time.Now()
	rep := newReporter(opt.Quiet, out, size)
	defer rep.finish()

	part := out + ".part"
	meta := out + metaSuffix

	// SFTP ranges always "supported": resume state matches on size alone.
	pr := &probeResult{finalURL: opt.URL, size: size}
	var segs []segment
	resumed := false
	if s, ok := loadState(meta); ok && s.matches(pr) {
		segs = s.segments()
		resumed = true
	} else {
		os.Remove(meta)
	}
	if len(segs) == 0 {
		segs = newSegments(size, opt.Connections)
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
	if err := f.Truncate(size); err != nil {
		return nil, err
	}

	save := func() {
		s := fileState{URL: opt.URL, Size: size, Updated: time.Now()}
		for i := range segs {
			s.Segments = append(s.Segments, segs[i].state())
		}
		writeState(meta, &s)
	}
	if resumed {
		save()
	}

	// Each worker owns an SSH connection so per-connection throttling is
	// bypassed exactly like with parallel HTTP range requests.
	err = sftpFetch(ctx, t, opt, f, segs, rep, save)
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
	res := &Result{Size: size, Connections: len(segs), Resumed: resumed}
	res.Duration = time.Since(start)
	if res.Duration > 0 {
		res.Speed = float64(size) / res.Duration.Seconds()
	}
	res.Path = out
	return res, nil
}

// sftpFetch runs opt.Connections workers over the segments; each worker
// keeps one SSH session for every segment it picks up.
func sftpFetch(ctx context.Context, t *sftpTarget, opt Options, f *os.File, segs []segment, rep *reporter, save func()) error {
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

	stop := make(chan struct{})
	saved := make(chan struct{})
	go func() {
		defer close(saved)
		tk := time.NewTicker(2 * time.Second)
		defer tk.Stop()
		for {
			select {
			case <-stop:
				save()
				return
			case <-tk.C:
				save()
			case <-ctx.Done():
				save()
				return
			}
		}
	}()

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
			var conn *sftp.Client // reused across segments in this worker
			defer func() {
				if conn != nil {
					conn.Close()
				}
			}()
			for s := range queue {
				if failed.Load() || ctx.Err() != nil {
					continue // drain without fetching
				}
				if conn == nil {
					c, err := sftpDial(t)
					if err != nil {
						mu.Lock()
						if firstErr == nil {
							firstErr = err
						}
						mu.Unlock()
						failed.Store(true)
						continue
					}
					conn = c
				}
				if err := sftpFetchOne(ctx, conn, t.remote, s, f, rep); err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					mu.Unlock()
					failed.Store(true)
					conn.Close() // a poisoned connection must not be reused
					conn = nil
				}
			}
		}()
	}
	wg.Wait()
	close(stop)
	<-saved
	return firstErr
}

// sftpFetchOne reads [start,end] of the remote file via ReadAt with retries.
func sftpFetchOne(ctx context.Context, conn *sftp.Client, remote string, s *segment, f *os.File, rep *reporter) error {
	var lastErr error
	for attempt := 0; attempt < segRetries; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(attempt) * 2 * time.Second):
			}
		}
		rf, err := conn.Open(remote)
		if err != nil {
			lastErr = err
			continue
		}
		buf := make([]byte, 128<<10)
		off := s.start + s.done.Load()
		remaining := s.end - off + 1
		var rerr error
		for remaining > 0 {
			if ctx.Err() != nil {
				rf.Close()
				return ctx.Err()
			}
			chunk := remaining
			if chunk > int64(len(buf)) {
				chunk = int64(len(buf))
			}
			n, err := rf.ReadAt(buf[:chunk], off)
			if n > 0 {
				if _, werr := f.WriteAt(buf[:n], off); werr != nil {
					rf.Close()
					return werr
				}
				off += int64(n)
				s.done.Add(int64(n))
				remaining -= int64(n)
				rep.add(int64(n))
			}
			if err != nil {
				if err != io.EOF {
					rerr = err
				}
				break
			}
		}
		rf.Close()
		if rerr == nil && remaining <= 0 {
			return nil
		}
		if rerr != nil {
			lastErr = rerr
		} else {
			lastErr = fmt.Errorf("dl: short sftp read for range %d-%d", s.start, s.end)
		}
	}
	return lastErr
}

// sftpTarget is a parsed sftp:// URL.
type sftpTarget struct {
	host, port, user, remote string
}

func parseSFTP(raw string) (*sftpTarget, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	host := u.Hostname()
	if host == "" {
		return nil, fmt.Errorf("dl: sftp URL missing host: %s", raw)
	}
	port := u.Port()
	if port == "" {
		port = "22"
	}
	user := ""
	if u.User != nil {
		user = u.User.Username()
	}
	if user == "" {
		user = os.Getenv("USER")
	}
	remote := u.Path
	if remote == "" {
		return nil, fmt.Errorf("dl: sftp URL missing path: %s", raw)
	}
	return &sftpTarget{host: host, port: port, user: user, remote: remote}, nil
}

// sftpDial opens an SSH connection and an SFTP client over it. Auth tries
// the SSH agent first, then default keys; host keys are verified against
// known_hosts when a entry exists for the host.
func sftpDial(t *sftpTarget) (*sftp.Client, error) {
	cfg := &ssh.ClientConfig{
		User:            t.user,
		Auth:            sftpAuthMethods(),
		Timeout:         15 * time.Second,
		HostKeyCallback: sftpHostKeyCallback(),
	}
	c, err := ssh.Dial("tcp", net.JoinHostPort(t.host, t.port), cfg)
	if err != nil {
		return nil, fmt.Errorf("dl: ssh %s@%s: %v", t.user, t.host, err)
	}
	sc, err := sftp.NewClient(c)
	if err != nil {
		c.Close()
		return nil, fmt.Errorf("dl: sftp client: %v", err)
	}
	return sc, nil
}

func sftpAuthMethods() []ssh.AuthMethod {
	var methods []ssh.AuthMethod
	if sock := os.Getenv("SSH_AUTH_SOCK"); sock != "" {
		if a, err := net.Dial("unix", sock); err == nil {
			methods = append(methods, ssh.PublicKeysCallback(agent.NewClient(a).Signers))
		}
	}
	home, _ := os.UserHomeDir()
	for _, name := range []string{"id_ed25519", "id_ecdsa", "id_rsa"} {
		key, err := os.ReadFile(filepath.Join(home, ".ssh", name))
		if err != nil {
			continue
		}
		if signer, err := ssh.ParsePrivateKey(key); err == nil {
			methods = append(methods, ssh.PublicKeys(signer))
		}
	}
	return methods
}

// sftpHostKeyCallback verifies against known_hosts when the file exists,
// accepting-and-warn otherwise (single-user local tool tradeoff). The
// warning prints once per run.
func sftpHostKeyCallback() ssh.HostKeyCallback {
	home, _ := os.UserHomeDir()
	kh := filepath.Join(home, ".ssh", "known_hosts")
	if cb, err := knownhosts.New(kh); err == nil {
		return cb
	}
	sftpWarnOnce.Do(func() {
		fmt.Fprintln(os.Stderr, "turbo: warning: sftp host key not verified (no known_hosts entry)")
	})
	return ssh.InsecureIgnoreHostKey()
}

var sftpWarnOnce sync.Once

// isSFTP reports whether the URL scheme is sftp://.
func isSFTP(raw string) bool {
	return strings.HasPrefix(raw, "sftp://")
}
