// Command turbo is a terminal download accelerator: segmented parallel
// downloads with resume support, built for humans and shell agents.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Nth-std/turbo/internal/brew"
	"github.com/Nth-std/turbo/internal/cache"
	"github.com/Nth-std/turbo/internal/daemon"
	"github.com/Nth-std/turbo/internal/dl"
	"github.com/Nth-std/turbo/internal/service"
	"github.com/Nth-std/turbo/internal/shim"
)

// version is overridden at build time via -ldflags "-X main.version=...".
var version = "0.4.3"

func usage() {
	fmt.Print(`turbo ` + version + ` — terminal download accelerator

usage:
  turbo get <url> [-m mirror,...] [options]
                                 download a file with parallel segments
  turbo get <url1> <url2> ...     batch: download several files in parallel
  turbo bench <url> [-N 8]       compare turbo N=1 / turbo N=N / curl
  turbo serve [-addr a]          daemon: local proxy + cache + job queue
  turbo add <url> [-o out]       queue a download on the daemon
  turbo jobs                     list daemon jobs
  turbo cache list|clear         inspect/clear the local download cache
  turbo curl <args...>           curl shim: accelerates plain GET downloads
  turbo wget <args...>           wget shim: same rules
  turbo install-shims            install curl/wget shims into ~/.turbo/bin
  turbo brew <args...>          brew wrapper: parallel bottle prefetch via turbo
  turbo service install|uninstall   daemon at login (launchd / systemd)
  turbo status                  daemon and cache overview
  turbo help                     show this help

get options:
  -o path       output file (default: derived from URL)
  -N n          parallel connections (default 16, max 32)
  -m url        mirror URL for the same file (repeatable/comma-separated);
                ranges round-robin across all sources for extra speed
  -q            quiet: no progress output (agent-friendly)
  -H 'K: V'     extra request header (repeatable)
  -U agent      user agent
  -timeout d    overall timeout (0 = none)
  -sha256 hex   verify the file against a sha256 digest after download

Environment: TURBO_ADDR overrides the daemon address (default http://127.0.0.1:8973).
Plain-HTTP downloads honor http_proxy/https_proxy; the daemon itself ignores them.
Ctrl-C keeps partial state; rerun the same command to resume.
`)
}

func cmdServe(args []string) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := fs.String("addr", "127.0.0.1:8973", "listen address")
	ttl := fs.Duration("cache-ttl", 24*time.Hour, "cache freshness window")
	fs.Parse(args)
	dir, err := cache.DefaultDir()
	if err != nil {
		fail(err)
	}
	tmp := filepath.Join(dir, "tmp")
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		fail(err)
	}
	store := &cache.Store{Dir: dir, TTL: *ttl}
	ctx, stop := contextWithSignal()
	defer stop()
	srv := &http.Server{
		Addr:        *addr,
		Handler:     daemon.New(store, tmp),
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	fmt.Printf("turbo serve on http://%s (cache %s, ttl %s)\n", *addr, dir, *ttl)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		fail(err)
	}
}

func daemonAddr() string {
	if a := os.Getenv("TURBO_ADDR"); a != "" {
		return a
	}
	return "http://127.0.0.1:8973"
}

func daemonUnreachable(addr string, err error) error {
	return fmt.Errorf("daemon not reachable at %s (start it: turbo serve): %v", addr, err)
}

func cmdAdd(args []string) {
	fs := flag.NewFlagSet("add", flag.ExitOnError)
	out := fs.String("o", "", "output file (default: derived from URL)")
	fs.Parse(args)
	if fs.NArg() < 1 {
		usage()
		os.Exit(2)
	}
	body, _ := json.Marshal(map[string]string{"url": fs.Arg(0), "out": *out})
	resp, err := http.Post(daemonAddr()+"/api/add", "application/json", bytes.NewReader(body))
	if err != nil {
		fail(daemonUnreachable(daemonAddr(), err))
	}
	defer resp.Body.Close()
	var j daemon.Job
	if json.NewDecoder(resp.Body).Decode(&j) != nil {
		fail(fmt.Errorf("bad daemon response"))
	}
	fmt.Printf("job %d queued: %s\n", j.ID, j.URL)
}

func cmdJobs(args []string) {
	resp, err := http.Get(daemonAddr() + "/api/jobs")
	if err != nil {
		fail(daemonUnreachable(daemonAddr(), err))
	}
	defer resp.Body.Close()
	var jobs []daemon.Job
	if json.NewDecoder(resp.Body).Decode(&jobs) != nil {
		fail(fmt.Errorf("bad daemon response"))
	}
	if len(jobs) == 0 {
		fmt.Println("no jobs")
		return
	}
	for _, j := range jobs {
		line := fmt.Sprintf("#%d %-8s %9s %8.1f MB/s  %s", j.ID, j.Status, dl.FormatBytes(j.Size), j.Speed/1e6, j.URL)
		if j.Error != "" {
			line += "  (" + j.Error + ")"
		}
		fmt.Println(line)
	}
}

func cmdCache(args []string) {
	if len(args) == 0 {
		args = []string{"list"}
	}
	dir, err := cache.DefaultDir()
	if err != nil {
		fail(err)
	}
	store := &cache.Store{Dir: dir, TTL: 24 * time.Hour}
	switch args[0] {
	case "list":
		entries, err := store.List()
		if err != nil {
			fail(err)
		}
		if len(entries) == 0 {
			fmt.Println("cache is empty:", dir)
			return
		}
		var total int64
		for _, e := range entries {
			fmt.Printf("%9s  %s  %s\n", dl.FormatBytes(e.Size), e.SavedAt.Format("2006-01-02 15:04"), e.URL)
			total += e.Size
		}
		fmt.Printf("%d entries, %s total\n", len(entries), dl.FormatBytes(total))
	case "clear":
		if err := store.Clear(); err != nil {
			fail(err)
		}
	default:
		fmt.Fprintln(os.Stderr, "usage: turbo cache list|clear")
		os.Exit(2)
	}
}

type headerList []string

func cmdService(args []string) {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: turbo service install|uninstall")
		os.Exit(2)
	}
	switch args[0] {
	case "install":
		if err := service.Install(); err != nil {
			fail(err)
		}
	case "uninstall":
		if err := service.Uninstall(); err != nil {
			fail(err)
		}
	default:
		fmt.Fprintln(os.Stderr, "usage: turbo service install|uninstall")
		os.Exit(2)
	}
}

func cmdStatus(args []string) {
	if service.Installed() {
		fmt.Println("service:  installed (daemon starts at login; remove: turbo service uninstall)")
	} else {
		fmt.Println("service:  not installed (turbo service install — daemon at login)")
	}
	resp, err := http.Get(daemonAddr() + "/api/status")
	if err != nil {
		fmt.Printf("daemon:   not reachable at %s\n", daemonAddr())
		return
	}
	defer resp.Body.Close()
	var st struct {
		OK         bool   `json:"ok"`
		Jobs       int    `json:"jobs"`
		CacheDir   string `json:"cache_dir"`
		CacheN     int    `json:"cache_entries"`
		CacheBytes int64  `json:"cache_bytes"`
	}
	if json.NewDecoder(resp.Body).Decode(&st) != nil {
		fmt.Println("daemon:   bad response")
		return
	}
	fmt.Printf("daemon:   up at %s\n", daemonAddr())
	fmt.Printf("cache:    %d entries, %s total (%s)\n", st.CacheN, dl.FormatBytes(st.CacheBytes), st.CacheDir)
}
func (h *headerList) String() string { return strings.Join(*h, ", ") }

func (h *headerList) Set(v string) error {
	*h = append(*h, v)
	return nil
}

func buildHeaders(list headerList) (http.Header, error) {
	h := http.Header{}
	for _, s := range list {
		k, v, ok := strings.Cut(s, ":")
		if !ok {
			return nil, fmt.Errorf("bad -H %q: want 'Key: value'", s)
		}
		h.Add(strings.TrimSpace(k), strings.TrimSpace(v))
	}
	return h, nil
}

func contextWithSignal() (context.Context, func()) {
	return signal.NotifyContext(context.Background(), os.Interrupt)
}

type urlList []string

func (l *urlList) String() string { return strings.Join(*l, ",") }

func (l *urlList) Set(v string) error {
	for _, u := range strings.Split(v, ",") {
		if u = strings.TrimSpace(u); u != "" {
			*l = append(*l, u)
		}
	}
	return nil
}

func cmdGet(args []string) {
	fs := flag.NewFlagSet("get", flag.ExitOnError)
	out := fs.String("o", "", "output file (default: derived from URL)")
	conns := fs.Int("N", dl.DefaultConnections, "parallel connections")
	quiet := fs.Bool("q", false, "quiet output")
	agent := fs.String("U", "", "user agent")
	tmo := fs.Duration("timeout", 0, "overall timeout (0 = none)")
	sha := fs.String("sha256", "", "verify against sha256 digest after download")
	var mirrors urlList
	fs.Var(&mirrors, "m", "mirror URL for the same file, repeatable or comma-separated")
	var headers headerList
	fs.Var(&headers, "H", "extra header 'Key: value' (repeatable)")
	fs.Parse(args)
	urls, err := parseLoose(fs, args)
	if err != nil {
		fmt.Fprintln(os.Stderr, "turbo:", err)
		os.Exit(2)
	}
	if len(urls) < 1 {
		usage()
		os.Exit(2)
	}
	if len(urls) > 1 && *out != "" {
		fmt.Fprintln(os.Stderr, "turbo: -o applies to a single URL; batch mode derives names from URLs")
		os.Exit(2)
	}
	hdr, err := buildHeaders(headers)
	if err != nil {
		fmt.Fprintln(os.Stderr, "turbo:", err)
		os.Exit(2)
	}
	ctx, stop := contextWithSignal()
	defer stop()
	if *tmo > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, *tmo)
		defer cancel()
	}

	download := func(u string) (*dl.Result, error) {
		return dl.Do(ctx, dl.Options{
			URL:         u,
			Output:      *out,
			Connections: *conns,
			Quiet:       *quiet || len(urls) > 1,
			UserAgent:   *agent,
			Header:      hdr,
			Mirrors:     mirrors,
			SHA256:      *sha,
		})
	}

	if len(urls) == 1 {
		res, err := download(urls[0])
		if err != nil {
			fmt.Fprintln(os.Stderr, "turbo: error:", err)
			os.Exit(1)
		}
		fmt.Printf("saved %s (%s, %s, %.1f MB/s, %d conn)\n",
			res.Path, dl.FormatBytes(res.Size), res.Duration.Round(time.Millisecond), res.Speed/1e6, res.Connections)
		return
	}

	// Batch mode: files in parallel (4 at a time), progress meters off,
	// one summary line per finished file.
	sem := make(chan struct{}, 4)
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		failed int
	)
	for _, u := range urls {
		wg.Add(1)
		sem <- struct{}{}
		go func(u string) {
			defer wg.Done()
			defer func() { <-sem }()
			res, err := download(u)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				fmt.Fprintln(os.Stderr, "turbo:", u, "error:", err)
				failed++
				return
			}
			fmt.Printf("saved %s (%s, %s, %.1f MB/s, %d conn)\n",
				res.Path, dl.FormatBytes(res.Size), res.Duration.Round(time.Millisecond), res.Speed/1e6, res.Connections)
		}(u)
	}
	wg.Wait()
	if failed > 0 {
		os.Exit(1)
	}
}

// parseLoose parses flags and positionals in any order (curl-style):
// `turbo get url -o f` behaves like `turbo get -o f url`. Go's flag package
// stops at the first non-flag argument, so parsing is repeated with each
// positional stashed away until only positionals remain.
func parseLoose(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	rest := args
	for {
		if err := fs.Parse(rest); err != nil {
			return nil, err
		}
		rest = fs.Args()
		if len(rest) == 0 {
			return pos, nil
		}
		pos = append(pos, rest[0])
		rest = rest[1:]
	}
}

func cmdBench(args []string) {
	fs := flag.NewFlagSet("bench", flag.ExitOnError)
	conns := fs.Int("N", dl.DefaultConnections, "connections for the segmented run")
	urls, err := parseLoose(fs, args)
	if err != nil {
		fmt.Fprintln(os.Stderr, "turbo:", err)
		os.Exit(2)
	}
	if len(urls) < 1 {
		usage()
		os.Exit(2)
	}
	u := urls[0]
	ctx, stop := contextWithSignal()
	defer stop()

	dir, err := os.MkdirTemp("", "turbo-bench-*")
	if err != nil {
		fail(err)
	}
	defer os.RemoveAll(dir)
	target := filepath.Join(dir, "bench.bin")

	type row struct {
		name  string
		speed float64
	}
	var rows []row

	fmt.Println("== turbo N=1 (single stream) ==")
	res, err := dl.Do(ctx, dl.Options{URL: u, Output: target, Connections: 1, Quiet: true})
	if err != nil {
		fail(err)
	}
	rows = append(rows, row{"turbo (N=1)", res.Speed})

	fmt.Printf("== turbo N=%d (segmented) ==\n", *conns)
	res, err = dl.Do(ctx, dl.Options{URL: u, Output: target, Connections: *conns, Quiet: true})
	if err != nil {
		fail(err)
	}
	rows = append(rows, row{fmt.Sprintf("turbo (N=%d)", *conns), res.Speed})

	fmt.Println("== curl ==")
	curl, err := exec.LookPath("curl")
	if err != nil {
		curl = "/usr/bin/curl"
	}
	start := time.Now()
	cmd := exec.Command(curl, "-sSfL", "-o", target, u)
	if err := cmd.Run(); err != nil {
		fail(fmt.Errorf("curl: %w", err))
	}
	st, err := os.Stat(target)
	if err != nil {
		fail(err)
	}
	rows = append(rows, row{"curl", float64(st.Size()) / time.Since(start).Seconds()})

	base := rows[0].speed
	fmt.Println("\nbenchmark results for", u)
	for _, r := range rows {
		x := ""
		if r.name != rows[0].name && base > 0 {
			x = fmt.Sprintf("  (%.1fx vs N=1)", r.speed/base)
		}
		fmt.Printf("  %-14s %8.1f MB/s%s\n", r.name, r.speed/1e6, x)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "turbo: error:", err)
	os.Exit(1)
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "get":
		cmdGet(os.Args[2:])
	case "bench":
		cmdBench(os.Args[2:])
	case "help", "-h", "--help":
		usage()
	case "serve":
		cmdServe(os.Args[2:])
	case "add":
		cmdAdd(os.Args[2:])
	case "jobs":
		cmdJobs(os.Args[2:])
	case "cache":
		cmdCache(os.Args[2:])
	case "curl":
		os.Exit(shim.Curl(os.Args[2:]))
	case "wget":
		os.Exit(shim.Wget(os.Args[2:]))
	case "install-shims":
		if err := shim.Install(); err != nil {
			fail(err)
		}
	case "brew":
		os.Exit(brew.Run(os.Args[2:]))
	case "service":
		cmdService(os.Args[2:])
	case "status":
		cmdStatus(os.Args[2:])
	case "version", "-v", "--version":
		fmt.Println("turbo", version)
	default:
		cmdGet(os.Args[1:])
	}
}
