// Package shim adapts curl/wget invocations: plain GET downloads route
// through the turbo engine, everything else passes to the real tool.
package shim

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/Nth-std/turbo/internal/dl"
)

// valueFlags are curl flags followed by an argument we must skip.
var valueFlags = map[string]bool{
	"-H": true, "--header": true, "-A": true, "--user-agent": true,
	"-e": true, "--referer": true, "-b": true, "--cookie": true,
	"-u": true, "--user": true, "-x": true, "--proxy": true,
	"--cacert": true, "--capath": true, "--cert": true, "--key": true,
	"-m": true, "--max-time": true, "--connect-timeout": true,
	"--retry": true, "--resolve": true, "--output-dir": true,
}

func isURL(s string) bool {
	return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "ftp://")
}

// Curl inspects curl-style args; when the invocation is a plain GET
// download (-o/-O, single URL, no method/body overrides) it routes through
// the turbo engine, otherwise it execs the real curl. Returns exit code.
func Curl(args []string) int {
	var (
		out    string
		hasOut bool
		urls   []string
	)
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch a {
		case "-o", "--output":
			if i+1 < len(args) {
				out, hasOut = args[i+1], true
			}
			i++
		case "-O", "--remote-name":
			hasOut = true
		case "-X", "--request", "-d", "--data", "--data-raw", "--data-binary", "--data-urlencode",
			"-T", "--upload-file", "-F", "--form", "-I", "--head", "-K", "--config", "--url":
			return pass("curl", args) // not a plain download
		default:
			if strings.HasPrefix(a, "-") && a != "-" {
				if valueFlags[a] {
					i++
				}
				continue
			}
			urls = append(urls, a)
		}
	}
	if len(urls) != 1 || !hasOut || !isURL(urls[0]) {
		return pass("curl", args)
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	if _, err := dl.Do(ctx, dl.Options{URL: urls[0], Output: out, Connections: 8}); err != nil {
		fmt.Fprintln(os.Stderr, "turbo:", err)
		return 1
	}
	return 0
}

// Wget inspects wget-style args with the same conservative rules.
func Wget(args []string) int {
	var (
		out    string
		hasOut bool
		urls   []string
	)
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch a {
		case "-O":
			if i+1 < len(args) {
				out, hasOut = args[i+1], true
			}
			i++
		case "--output-document":
			if i+1 < len(args) {
				out, hasOut = args[i+1], true
			}
			i++
		case "-O-", "--post-data", "--post-file", "--method":
			return pass("wget", args)
		default:
			if strings.HasPrefix(a, "-") && a != "-" {
				continue
			}
			urls = append(urls, a)
		}
	}
	if len(urls) != 1 || !hasOut || !isURL(urls[0]) {
		return pass("wget", args)
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	if _, err := dl.Do(ctx, dl.Options{URL: urls[0], Output: out, Connections: 8}); err != nil {
		fmt.Fprintln(os.Stderr, "turbo:", err)
		return 1
	}
	return 0
}

// pass execs the real tool, skipping our own shim directory in PATH so the
// shim never calls itself.
func pass(tool string, args []string) int {
	bin := realTool(tool)
	if bin == "" {
		fmt.Fprintf(os.Stderr, "turbo: real %s not found in PATH (shims excluded)\n", tool)
		return 127
	}
	cmd := exec.Command(bin, args...)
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

// realTool finds the first PATH entry for name outside the turbo shim dir.
// realTool finds the first PATH entry for name outside the turbo shim dir
// and the turbo binary dir, so the shim can never call itself.
// realTool finds the first PATH entry for name outside the turbo shim dir
// and the turbo binary dir, so the shim can never call itself.
func realTool(name string) string {
	excluded := map[string]bool{}
	if me, err := os.Executable(); err == nil {
		excluded[filepath.Dir(me)] = true
	}
	if home, err := os.UserHomeDir(); err == nil {
		excluded[filepath.Join(home, ".turbo", "bin")] = true
	}
	candidates := []string{name}
	if runtime.GOOS == "windows" {
		candidates = []string{name + ".exe", name + ".cmd", name}
	}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if excluded[dir] {
			continue
		}
		for _, c := range candidates {
			p := filepath.Join(dir, c)
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				return p
			}
		}
	}
	return ""
}

// Install writes curl/wget wrapper scripts into ~/.turbo/bin and prints
// the PATH lines to activate them.
// Install writes curl/wget wrappers into ~/.turbo/bin and prints the
// activation lines for the current platform.
// Ensure writes the curl/wget shims (idempotent) and returns the shim dir.
func Ensure() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return "", err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(home, ".turbo", "bin")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	if runtime.GOOS == "windows" {
		for _, t := range []string{"curl", "wget"} {
			script := fmt.Sprintf("@echo off\r\n%q %s %%*\r\n", exe, t)
			if err := os.WriteFile(filepath.Join(dir, t+".cmd"), []byte(script), 0o644); err != nil {
				return "", err
			}
		}
		return dir, nil
	}
	for _, t := range []string{"curl", "wget"} {
		script := fmt.Sprintf("#!/bin/sh\nexec %q %s \"$@\"\n", exe, t)
		if err := os.WriteFile(filepath.Join(dir, t), []byte(script), 0o755); err != nil {
			return "", err
		}
	}
	return dir, nil
}

// Install writes the shims and prints the activation lines.
func Install() error {
	dir, err := Ensure()
	if err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		fmt.Printf(`shims installed in %s

Add %s to your user PATH (reopen the terminal afterwards), e.g. in PowerShell:
  [Environment]::SetEnvironmentVariable("Path", [Environment]::GetEnvironmentVariable("Path","User") + ";%s", "User")
`, dir, dir, dir)
		return nil
	}
	fmt.Printf(`shims installed in %s

Add to your ~/.zshrc (or ~/.bashrc):
  export PATH="%s:$PATH"                 # agents and shells accelerate downloads
  export HOMEBREW_CURL_PATH="%s/curl"    # brew bottles via turbo (experimental)
`, dir, dir, dir)
	return nil
}
