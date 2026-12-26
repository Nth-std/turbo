// Package brew wraps Homebrew: install/upgrade prefetch each formula's
// bottle in parallel (through the turbo curl shim, so bottles also benefit
// from segmented downloads and the daemon cache), then the real brew pours
// from its cache without re-downloading.
package brew

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/Nth-std/turbo/internal/shim"
)

// Run executes `turbo brew <args...>`. Returns the process exit code.
func Run(args []string) int {
	brewPath, err := exec.LookPath("brew")
	if err != nil {
		fmt.Fprintln(os.Stderr, "turbo brew: brew not found in PATH")
		return 127
	}
	if len(args) == 0 {
		return pass(brewPath, args)
	}
	switch args[0] {
	case "install", "upgrade":
		if simpleBottleInstall(args) {
			prefetch(brewPath, "fetch", "--deps", formulaNames(args))
		}
		return pass(brewPath, args)
	case "fetch":
		// `turbo brew fetch a b c` == fetch bottles, but in parallel.
		if names := formulaNames(args); len(names) > 1 {
			prefetch(brewPath, "fetch", "", names)
			return 0
		}
		return pass(brewPath, args)
	default:
		return pass(brewPath, args)
	}
}

// simpleBottleInstall reports whether the install args are plain bottle
// installs we can safely prefetch (casks and source builds are skipped).
func simpleBottleInstall(args []string) bool {
	for _, a := range args[1:] {
		switch a {
		case "--cask", "-c", "--build-from-source", "-s", "--fetch-only":
			return false
		}
	}
	return len(formulaNames(args)) > 0
}

// formulaNames extracts non-flag tokens (the formula names).
func formulaNames(args []string) []string {
	var out []string
	for _, a := range args[1:] {
		if strings.HasPrefix(a, "-") {
			continue
		}
		out = append(out, a)
	}
	return out
}

// prefetch runs `brew fetch` for each formula concurrently, silently; the
// bottles land in the shared Homebrew cache for the following install.
func prefetch(brewPath, sub, extra string, formulas []string) {
	dir, err := shim.Ensure()
	if err != nil {
		return // no shims: let brew do its serial thing
	}
	shimPath := filepath.Join(dir, "curl")
	var (
		wg     sync.WaitGroup
		sem    = make(chan struct{}, 4)
		mu     sync.Mutex
		failed []string
	)
	for _, f := range formulas {
		wg.Add(1)
		sem <- struct{}{}
		go func(name string) {
			defer wg.Done()
			defer func() { <-sem }()
			argv := []string{"fetch"}
			if extra != "" {
				argv = append(argv, extra)
			}
			argv = append(argv, name)
			cmd := exec.Command(brewPath, argv...)
			cmd.Env = append(os.Environ(), "HOMEBREW_CURL_PATH="+shimPath)
			if out, err := cmd.CombinedOutput(); err != nil {
				mu.Lock()
				failed = append(failed, fmt.Sprintf("%s: %s (%v)", name, tail(string(out)), err))
				mu.Unlock()
			}
		}(f)
	}
	wg.Wait()
	for _, msg := range failed {
		fmt.Fprintln(os.Stderr, "turbo brew: prefetch failed:", msg)
	}
}

func tail(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 400 {
		s = s[len(s)-400:]
	}
	return s
}

// pass execs real brew unchanged.
func pass(brewPath string, args []string) int {
	cmd := exec.Command(brewPath, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode()
		}
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}
