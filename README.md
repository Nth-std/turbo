# turbo — terminal download accelerator

![release](https://img.shields.io/github/v/release/Nth-std/turbo) ![license](https://img.shields.io/github/license/Nth-std/turbo) ![platforms](https://img.shields.io/badge/platform-macOS%20%7C%20Linux%20%7C%20Windows-blue)

**English** | [Русский](README.ru.md)

Segmented parallel downloads for the terminal — for humans and agents. Works out of the box, installs with one line.

## Why it's faster

- **Segments over HTTP Range**: N independent TCP connections write different ranges of the file — up to ~N× on servers that throttle per connection (file hosts, high RTT links).
- **SFTP**: the same segments over separate SSH connections (ssh-agent/keys, host keys verified against known_hosts).
- **Daemon cache**: URL-keyed store — repeated downloads are served instantly; stale entries are revalidated with `If-None-Match` (304 → instant HIT, otherwise refreshed).
- **`turbo brew`**: Homebrew bottles are prefetched in parallel through the turbo shim, then `brew install` pours from the local cache.
- **Fallback**: no Range support on the server → single stream; integrity is always preserved.
- **Resume**: Ctrl-C or a dropped connection loses nothing (sidecar `<file>.turbo.json`, validated by ETag/size).

## Install

macOS / Linux (binary → `/usr/local/bin`, or `~/.local/bin` without sudo):

    curl -fsSL https://raw.githubusercontent.com/Nth-std/turbo/main/install.sh | sh

Windows (PowerShell, installs to `%LOCALAPPDATA%\Programs\turbo`, adds itself to user PATH):

    irm https://raw.githubusercontent.com/Nth-std/turbo/main/install.ps1 | iex

With Go:

    go install github.com/Nth-std/turbo@latest

## Quick start

    turbo get <url>                    # download (name from URL), progress, resume
    turbo get -q <url> -o f.bin        # agent-friendly: quiet, clean exit codes
    turbo bench <url> [-N 8]           # turbo N=1 vs turbo N=N vs curl

The "always on" daemon (starts at login):

    turbo service install              # launchd (macOS) or systemd --user (Linux)
    turbo status                       # daemon + cache overview
    turbo service uninstall            # remove

Parallel Homebrew bottles:

    turbo brew install wget jq ripgrep # bottles prefetched in parallel, brew pours from cache
    turbo brew fetch wget jq           # parallel bottle downloads only

SFTP:

    turbo get sftp://user@host/path/file.bin -N 8

## Transparent acceleration for agents and shells

    turbo install-shims
    # in ~/.zshrc:
    export PATH="$HOME/.turbo/bin:$PATH"               # curl/wget get accelerated automatically
    export HOMEBREW_CURL_PATH="$HOME/.turbo/bin/curl"  # even plain brew downloads via turbo

Shims accelerate only simple GET downloads (`curl -L -o file url`); everything else (POST, HEAD, stdout streams) passes through to the real curl/wget untouched.

The daemon's local proxy (plain HTTP): `MISS` = segmented download into cache, repeat = instant from cache.

    export http_proxy=http://127.0.0.1:8973

HTTPS is tunneled (CONNECT) without MITM — a deliberate choice; nothing is installed into system trust.

## All commands

| Command | What it does |
|---|---|
| `turbo get <url>` | segmented download + resume (`-o`, `-N`, `-q`, `-H`, `-U`, `-timeout`) |
| `turbo bench <url>` | compare turbo N=1 / N=N / curl |
| `turbo serve` | daemon: proxy + cache + queue (`-addr`, `-cache-ttl`) |
| `turbo service install/uninstall` | daemon autostart (launchd/systemd) |
| `turbo add <url> [-o out]` / `turbo jobs` | daemon download queue |
| `turbo cache list/clear` | local download cache |
| `turbo brew <args…>` | brew with parallel bottle prefetch |
| `turbo curl/wget <args…>` | compatible shims |
| `turbo install-shims` / `turbo status` | install shims / daemon overview |

## Architecture

- `internal/dl` — HTTP engine (probe → segmented `WriteAt` → retry → resume → single-stream fallback) and the SFTP engine (parallel SSH sessions).
- `internal/cache` — URL-keyed cache, TTL + ETag revalidation.
- `internal/daemon` — forward proxy (plain HTTP accelerated, CONNECT tunneled), JSON queue API.
- `internal/brew` — parallel bottle prefetch (`brew fetch` × N via the turbo shim).
- `internal/service` — launchd / systemd --user units.
- `internal/shim` — curl/wget-compatible shims (`.cmd` on Windows).

## Honest limitations

- CDNs that don't throttle per connection (Fastly and friends) already saturate your link — no win there; `turbo bench` will tell you.
- HTTPS through the daemon proxy is tunneled without acceleration (no MITM by design).
- SFTP requires SSH access (agent or `~/.ssh/id_*`).

## Test doubles

`.tmp-test/` — local test servers: `segserver.go` (throttled HTTP with Range), `sftpserver.go` (SFTP with password auth).

## License

MIT — [LICENSE](LICENSE).
