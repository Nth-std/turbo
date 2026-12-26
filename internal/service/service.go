// Package service installs the turbo daemon as a login service: launchd on
// macOS (LaunchAgents plist) and systemd --user on Linux.
package service

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// label is the service identifier.
const label = "dev.nth-std.turbo"

// Install registers and starts the daemon at login.
func Install() error {
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err != nil {
		return err
	}
	switch runtime.GOOS {
	case "darwin":
		return installLaunchd(exe)
	case "linux":
		return installSystemd(exe)
	default:
		return fmt.Errorf("turbo service: not supported on %s; run `turbo serve` manually", runtime.GOOS)
	}
}

// Uninstall stops and removes the service.
func Uninstall() error {
	switch runtime.GOOS {
	case "darwin":
		home, _ := os.UserHomeDir()
		pl := filepath.Join(home, "Library", "LaunchAgents", label+".plist")
		exec.Command("launchctl", "bootout", "gui/"+uid()+"/"+label).Run()
		if err := os.Remove(pl); err != nil && !os.IsNotExist(err) {
			return err
		}
		fmt.Println("turbo service removed:", pl)
		return nil
	case "linux":
		home, _ := os.UserHomeDir()
		unit := filepath.Join(home, ".config", "systemd", "user", "turbo.service")
		exec.Command("systemctl", "--user", "disable", "--now", "turbo").Run()
		if err := os.Remove(unit); err != nil && !os.IsNotExist(err) {
			return err
		}
		exec.Command("systemctl", "--user", "daemon-reload").Run()
		fmt.Println("turbo service removed:", unit)
		return nil
	default:
		return fmt.Errorf("turbo service: not supported on %s", runtime.GOOS)
	}
}

// Installed reports whether the service unit file exists.
func Installed() bool {
	home, _ := os.UserHomeDir()
	switch runtime.GOOS {
	case "darwin":
		_, err := os.Stat(filepath.Join(home, "Library", "LaunchAgents", label+".plist"))
		return err == nil
	case "linux":
		_, err := os.Stat(filepath.Join(home, ".config", "systemd", "user", "turbo.service"))
		return err == nil
	}
	return false
}

func installLaunchd(exe string) error {
	home, _ := os.UserHomeDir()
	dir := filepath.Join(home, "Library", "LaunchAgents")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	log := filepath.Join(home, "Library", "Logs", "turbo.log")
	if err := os.MkdirAll(filepath.Dir(log), 0o755); err != nil {
		return err
	}
	pl := filepath.Join(dir, label+".plist")
	if err := os.WriteFile(pl, []byte(plistXML(exe, log)), 0o644); err != nil {
		return err
	}
	// Replace any previous registration, then bootstrap.
	exec.Command("launchctl", "bootout", "gui/"+uid()+"/"+label).Run()
	if out, err := exec.Command("launchctl", "bootstrap", "gui/"+uid(), pl).CombinedOutput(); err != nil {
		// Older macOS fallback.
		if err2 := exec.Command("launchctl", "load", "-w", pl).Run(); err2 != nil {
			return fmt.Errorf("launchctl: %v (%s)", err, strings.TrimSpace(string(out)))
		}
	}
	fmt.Printf("turbo service installed (%s) — daemon runs at login and restarts on crash\n  plist: %s\n  log:   %s\n", label, pl, log)
	return nil
}

func installSystemd(exe string) error {
	home, _ := os.UserHomeDir()
	dir := filepath.Join(home, ".config", "systemd", "user")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	unit := filepath.Join(dir, "turbo.service")
	content := fmt.Sprintf(`[Unit]
Description=turbo download accelerator daemon

[Service]
ExecStart=%s serve
Restart=on-failure

[Install]
WantedBy=default.target
`, exe)
	if err := os.WriteFile(unit, []byte(content), 0o644); err != nil {
		return err
	}
	for _, argv := range [][]string{
		{"--user", "daemon-reload"},
		{"--user", "enable", "--now", "turbo"},
	} {
		if out, err := exec.Command("systemctl", argv...).CombinedOutput(); err != nil {
			return fmt.Errorf("systemctl %v: %v (%s)", argv, err, strings.TrimSpace(string(out)))
		}
	}
	fmt.Printf("turbo service installed (systemd user unit) — daemon runs at login\n  unit: %s\n", unit)
	return nil
}

func plistXML(exe, log string) string {
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>%s</string>
    <key>ProgramArguments</key>
    <array>
        <string>%s</string>
        <string>serve</string>
    </array>
    <key>RunAtLoad</key>
    <true/>
    <key>KeepAlive</key>
    <true/>
    <key>StandardOutPath</key>
    <string>%s</string>
    <key>StandardErrorPath</key>
    <string>%s</string>
</dict>
</plist>
`, label, exe, log, log)
}

func uid() string {
	return fmt.Sprint(os.Getuid())
}
