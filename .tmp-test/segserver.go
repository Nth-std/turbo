// segserver is a test double: a throttled single-file HTTP server with full
// Range support, standing in for file hosts that cap per-connection speed.
package main

import (
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	lastMod   = "Mon, 02 Jan 2006 15:04:05 GMT"
	connMu    sync.Mutex
	connIdx   = map[string]int{} // remote port -> connection index
	reqN      atomic.Int64
	tbMu      sync.Mutex
	tbBytes   int64
	tbWindow  = time.Now()
	totalRate int64
)

// takeBudget grants bytes from a global per-second allowance (the -total
// cap), simulating hosts that limit aggregate bandwidth per IP.
func takeBudget(n int64) int64 {
	if totalRate <= 0 {
		return n
	}
	tbMu.Lock()
	defer tbMu.Unlock()
	now := time.Now()
	if now.Sub(tbWindow) >= time.Second {
		tbWindow = now
		tbBytes = 0
	}
	avail := totalRate - tbBytes
	if avail < 0 {
		avail = 0
	}
	grant := n
	if grant > avail {
		grant = avail
	}
	tbBytes += grant
	return grant
}

// rateFor assigns each TCP connection a stable speed tier: with -vary 1048576
// connections cycle through 1x..4x base, simulating hosts that throttle
// per-connection unevenly (slow connections get stuck with big fixed
// segments; fine-grained range queues route around them).
func rateFor(r *http.Request, base, vary int64) int64 {
	if vary <= 0 {
		return base
	}
	port := strings.SplitN(r.RemoteAddr, ":", 2)[1]
	connMu.Lock()
	idx, seen := connIdx[port]
	if !seen {
		idx = len(connIdx)
		connIdx[port] = idx
	}
	connMu.Unlock()
	return vary * int64(1+idx%4)
}
func main() {
	filePath := flag.String("f", "/tmp/seg.bin", "file to serve")
	addr := flag.String("addr", "127.0.0.1:8972", "listen address")
	rate := flag.Int64("rate", 0, "per-connection rate limit, bytes/sec")
	vary := flag.Int64("vary", 0, "per-connection base rate; each conn gets 1x..4x this rate")
	drop := flag.Int("drop", 0, "abort every Nth range request mid-transfer (0 = never)")
	total := flag.Int64("total", 0, "aggregate server-wide bandwidth cap, bytes/sec")
	flag.Parse()
	totalRate = *total

	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		fh, err := os.Open(*filePath)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		defer fh.Close()
		st, err := fh.Stat()
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		size := st.Size()
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("ETag", `"turbo-segserver"`)
		w.Header().Set("Last-Modified", lastMod)
		if inm := r.Header.Get("If-None-Match"); inm != "" {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		if r.Method == http.MethodHead {
			w.WriteHeader(200)
			return
		}
		start, end := int64(0), size-1
		full := true
		if rh := r.Header.Get("Range"); rh != "" {
			var ok bool
			start, end, ok = parseRange(rh, size)
			if !ok {
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			full = false
		}
		rate := rateFor(r, *rate, *vary)
		drop := *drop > 0 && reqN.Add(1)%int64(*drop) == 0
		if full {
			w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
			w.WriteHeader(200)
			copyThrottled(w, fh, 0, size-1, rate, drop)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, size))
		w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
		w.WriteHeader(206)
		copyThrottled(w, fh, start, end, rate, drop)
	})
	st, err := os.Stat(*filePath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Printf("serving %s (%d bytes) on %s at %d B/s per conn\n", *filePath, st.Size(), *addr, *rate)
	if err := http.ListenAndServe(*addr, nil); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// parseRange handles "bytes=a-b", "bytes=a-", "bytes=-suffix".
func parseRange(s string, size int64) (int64, int64, bool) {
	s = strings.TrimPrefix(s, "bytes=")
	if strings.Contains(s, ",") {
		return 0, 0, false // multi-range unsupported
	}
	a, b, ok := strings.Cut(s, "-")
	if !ok {
		return 0, 0, false
	}
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if a == "" { // suffix form: last N bytes
		n, err := strconv.ParseInt(b, 10, 64)
		if err != nil || n == 0 {
			return 0, 0, false
		}
		if n > size {
			n = size
		}
		return size - n, size - 1, true
	}
	start, err := strconv.ParseInt(a, 10, 64)
	if err != nil {
		return 0, 0, false
	}
	if b == "" {
		return start, size - 1, start < size
	}
	end, err := strconv.ParseInt(b, 10, 64)
	if err != nil {
		return 0, 0, false
	}
	if start > end || start >= size {
		return 0, 0, false
	}
	if end >= size {
		end = size - 1
	}
	return start, end, true
}

// copyThrottled streams [start,end] with simple pacing on a per-request
// file handle so concurrent connections never share a seek offset. When
// drop is set the transfer is cut after ~25% of the payload to exercise
// client-side retry and rebalancing.
func copyThrottled(w io.Writer, fh *os.File, start, end int64, rate int64, drop bool) {
	buf := make([]byte, 64<<10)
	if _, err := fh.Seek(start, 0); err != nil {
		return
	}
	remaining := end - start + 1
	var delay time.Duration
	if rate > 0 {
		delay = time.Duration(int64(len(buf)) * 1e9 / rate)
	}
	limit := remaining
	if drop {
		limit = remaining / 4
		if limit < 1 {
			limit = 1
		}
	}
	for remaining > 0 && limit > 0 {
		c := int64(len(buf))
		if c > remaining {
			c = remaining
		}
		if c > limit {
			c = limit
		}
		c = takeBudget(c)
		if c == 0 {
			tbMu.Lock()
			wait := time.Until(tbWindow.Add(time.Second))
			tbMu.Unlock()
			if wait > 0 {
				time.Sleep(wait)
			}
			continue
		}
		if _, err := io.CopyN(w, fh, c); err != nil {
			return
		}
		remaining -= c
		limit -= c
		if delay > 0 {
			time.Sleep(delay)
		}
	}
}
