package dl

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync/atomic"
	"time"
)

// reporter renders a single-line progress meter on stderr.
type reporter struct {
	quiet  bool
	isTTY  bool
	w      io.Writer
	name   string
	total  atomic.Int64
	base   atomic.Int64
	loaded atomic.Int64
	conns  atomic.Int64 // active workers, shown in the meter
	start  time.Time
	stop   chan struct{}
	done   chan struct{}
}

func newReporter(quiet bool, name string, total int64) *reporter {
	r := &reporter{
		quiet: quiet,
		w:     os.Stderr,
		name:  name,
		start: time.Now(),
		stop:  make(chan struct{}),
		done:  make(chan struct{}),
	}
	r.total.Store(total)
	fi, err := os.Stderr.Stat()
	r.isTTY = err == nil && fi.Mode()&os.ModeCharDevice != 0
	if !quiet && r.isTTY {
		go r.loop()
	}
	return r
}

func (r *reporter) add(n int64)     { r.loaded.Add(n) }
func (r *reporter) setBase(n int64) { r.base.Store(n) }
func (r *reporter) setConns(n int)  { r.conns.Store(int64(n)) }

// loop repaints the meter at 10 Hz until stop.
func (r *reporter) loop() {
	defer close(r.done)
	t := time.NewTicker(100 * time.Millisecond)
	defer t.Stop()
	var (
		lastBytes = r.base.Load()
		lastAt    = time.Now()
		speed     float64
	)
	for {
		select {
		case <-r.stop:
			return
		case <-t.C:
			now := time.Now()
			b := r.base.Load() + r.loaded.Load()
			dt := now.Sub(lastAt).Seconds()
			if dt > 0 {
				inst := float64(b-lastBytes) / dt
				if inst > 0 || speed == 0 {
					speed = 0.7*speed + 0.3*inst
				}
			}
			lastBytes, lastAt = b, now
			fmt.Fprintf(r.w, "\r%s", r.line(float64(b), speed))
		}
	}
}

func (r *reporter) line(b, speed float64) string {
	name := r.name
	if len(name) > 28 {
		name = "…" + name[len(name)-27:]
	}
	total := r.total.Load()
	if total <= 0 {
		return fmt.Sprintf("%s  %s @ %s/s%s", name, FormatBytes(int64(b)), FormatBytes(int64(speed)), connsPart(int(r.conns.Load())))
	}
	pct := 100 * b / float64(total)
	eta := ""
	if speed > 0 && float64(total) > b {
		eta = " eta " + FormatDuration(time.Duration((float64(total)-b)/speed*float64(time.Second)))
	}
	return fmt.Sprintf("%s %5.1f%% |%s| %s/%s @ %s/s%s%s",
		name, pct, barString(pct, 20), FormatBytes(int64(b)), FormatBytes(total), FormatBytes(int64(speed)), eta, connsPart(int(r.conns.Load())))
}

// connsPart appends the active connection count once it is known.
func connsPart(n int) string {
	if n <= 1 {
		return ""
	}
	return fmt.Sprintf("  conn:%d", n)
}

func barString(pct float64, width int) string {
	full := int(pct / 100 * float64(width))
	if full > width {
		full = width
	}
	if full < 0 {
		full = 0
	}
	return strings.Repeat("█", full) + strings.Repeat("░", width-full)
}

// finish stops the loop and clears the meter line.
func (r *reporter) finish() {
	if r.isTTY && !r.quiet {
		close(r.stop)
		<-r.done
		fmt.Fprint(r.w, "\r"+strings.Repeat(" ", 120)+"\r")
	}
}
