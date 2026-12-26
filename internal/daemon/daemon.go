// Package daemon implements the always-on turbo service: an HTTP forward
// proxy that accelerates plain-HTTP GETs with segmented downloads and a
// URL cache, a CONNECT tunnel for HTTPS, and a small JSON API for queued
// downloads.
package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Nth-std/turbo/internal/cache"
	"github.com/Nth-std/turbo/internal/dl"
)

// Server is the turbo daemon.
type Server struct {
	store  *cache.Store
	api    http.Handler
	fwd    http.Client
	jobs   map[int64]*Job
	nextID int64
	sem    chan struct{}
	mu     sync.Mutex
	tmp    string
}

// Job is one queued download.
type Job struct {
	ID       int64      `json:"id"`
	URL      string     `json:"url"`
	Out      string     `json:"out"`
	Status   string     `json:"status"` // queued, running, done, error
	Error    string     `json:"error,omitempty"`
	Size     int64      `json:"size"`
	Speed    float64    `json:"speed"`
	Created  time.Time  `json:"created"`
	Finished *time.Time `json:"finished,omitempty"`
}

// New builds a daemon server; tmp is a scratch dir for in-flight downloads.
func New(store *cache.Store, tmp string) *Server {
	s := &Server{store: store, tmp: tmp, sem: make(chan struct{}, 2), jobs: map[int64]*Job{}}
	s.fwd = http.Client{Transport: &http.Transport{Proxy: nil}}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/add", s.handleAdd)
	mux.HandleFunc("/api/jobs", s.handleJobs)
	mux.HandleFunc("/api/status", s.handleStatus)
	s.api = mux
	return s
}

// ServeHTTP routes CONNECT to the tunnel, absolute-URI requests to the
// forward proxy, and everything else (local paths) to the JSON API.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		s.tunnel(w, r)
		return
	}
	u, err := url.Parse(r.URL.String())
	if err != nil || u.Host == "" {
		s.api.ServeHTTP(w, r)
		return
	}
	s.proxy(w, r, u)
}

func (s *Server) handleAdd(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	var in struct{ URL, Out string }
	if json.NewDecoder(r.Body).Decode(&in) != nil || in.URL == "" {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.nextID++
	j := &Job{ID: s.nextID, URL: in.URL, Out: in.Out, Status: "queued", Created: time.Now()}
	s.jobs[j.ID] = j
	s.mu.Unlock()
	go s.run(j)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(j)
}

// run executes a queued download, limited by the server's semaphore.
func (s *Server) run(j *Job) {
	s.sem <- struct{}{}
	defer func() { <-s.sem }()
	s.mu.Lock()
	j.Status = "running"
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Hour)
	defer cancel()
	res, err := dl.Do(ctx, dl.Options{URL: j.URL, Output: j.Out, Connections: 8, Quiet: true, NoProxy: true})
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	j.Finished = &now
	if err != nil {
		j.Status = "error"
		j.Error = err.Error()
		return
	}
	j.Status = "done"
	j.Size = res.Size
	j.Speed = res.Speed
	if j.Out == "" {
		j.Out = res.Path
	}
}

func (s *Server) handleJobs(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	list := make([]*Job, 0, len(s.jobs))
	for _, j := range s.jobs {
		list = append(list, j)
	}
	s.mu.Unlock()
	sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(list)
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	n := len(s.jobs)
	s.mu.Unlock()
	entries, _ := s.store.List()
	var total int64
	for _, e := range entries {
		total += e.Size
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"ok": true, "jobs": n, "cache_dir": s.store.Dir, "cache_entries": len(entries), "cache_bytes": total})
}

// proxyGET accelerates plain-HTTP GETs: cache hit is served instantly,
// a miss is downloaded segmented and adopted into the cache.
func (s *Server) proxy(w http.ResponseWriter, r *http.Request, u *url.URL) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.pass(w, r, u)
		return
	}
	key := u.String()
	if hit, _, ok := s.store.Get(key); ok {
		f, err := os.Open(hit)
		if err == nil {
			defer f.Close()
			w.Header().Set("X-Turbo-Cache", "HIT")
			http.ServeContent(w, r, filepath.Base(hit), time.Time{}, f)
			return
		}
	}
	// Stale entry: ask the server with If-None-Match whether it still
	// matches before paying for a full re-download.
	if hit, etag, ok := s.store.GetStale(key); ok && etag != "" && s.revalidate(r.Context(), key, etag) {
		s.store.Touch(key)
		if f, err := os.Open(hit); err == nil {
			defer f.Close()
			w.Header().Set("X-Turbo-Cache", "REVALIDATED")
			http.ServeContent(w, r, filepath.Base(hit), time.Time{}, f)
			return
		}
	}

	tmp := filepath.Join(s.tmp, fmt.Sprintf("dl-%d.bin", time.Now().UnixNano()))
	res, err := dl.Do(r.Context(), dl.Options{URL: key, Output: tmp, Connections: 8, Quiet: true, NoProxy: true})
	if err != nil {
		http.Error(w, "turbo upstream: "+err.Error(), http.StatusBadGateway)
		return
	}
	if err := s.store.Adopt(key, tmp, res.ETag); err != nil {
		os.Remove(tmp)
	}
	f, err := os.Open(s.store.PathFor(key))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer f.Close()
	w.Header().Set("X-Turbo-Cache", "MISS")
	w.Header().Set("X-Turbo-Speed", fmt.Sprintf("%.1f MB/s", res.Speed/1e6))
	http.ServeContent(w, r, filepath.Base(f.Name()), time.Time{}, f)
}

// revalidate probes the upstream with If-None-Match; true means the
// cached copy is still current (304).
func (s *Server) revalidate(ctx context.Context, key, etag string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, key, nil)
	if err != nil {
		return false
	}
	req.Header.Set("If-None-Match", etag)
	req.Header.Set("Range", "bytes=0-0")
	resp, err := s.fwd.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 16<<10))
	return resp.StatusCode == http.StatusNotModified
}

// pass streams non-accelerated methods (POST, PUT, ...) through unchanged.
func (s *Server) pass(w http.ResponseWriter, r *http.Request, u *url.URL) {
	req, err := http.NewRequest(r.Method, u.String(), r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	req.Header = r.Header.Clone()
	resp, err := s.fwd.Do(req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
}

// tunnel handles CONNECT: a raw TCP pipe for HTTPS traffic (no MITM).
func (s *Server) tunnel(w http.ResponseWriter, r *http.Request) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijack unsupported", http.StatusInternalServerError)
		return
	}
	client, buf, err := hj.Hijack()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer client.Close()
	host := r.Host
	if !strings.Contains(host, ":") {
		host += ":443"
	}
	up, err := net.DialTimeout("tcp", host, 15*time.Second)
	if err != nil {
		return
	}
	defer up.Close()
	client.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n"))
	done := make(chan struct{}, 2)
	go func() {
		io.Copy(up, buf.Reader) // drains buffered request bytes too
		done <- struct{}{}
	}()
	io.Copy(client, up)
	<-done
}
