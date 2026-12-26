# turbo — terminal download accelerator

![release](https://img.shields.io/github/v/release/Nth-std/turbo) ![license](https://img.shields.io/github/license/Nth-std/turbo) ![platforms](https://img.shields.io/badge/platform-macOS%20%7C%20Linux%20%7C%20Windows-blue)

**English** | [Русский](README.ru.md)

Segmented parallel downloads for the terminal — for humans and agents. Works out of the box, installs with one line.

## Why it's faster

- **Segments over HTTP Range**: N independent TCP connections write different ranges of the file — up to ~N× on servers that throttle per connection (file hosts, high RTT links).
- **Adaptive chunk queue**: the file is split into ~4 ranges per connection, and every free worker always grabs the largest unfinished one. Slow or stalled connections simply get fewer ranges — the tail is always downloaded by whoever is free (this alone is ~2× vs fixed splitting on uneven servers, same connection count).
- **Mirrors** (`-m`): ranges round-robin across several URLs of the same file, verified to match by size — bypasses per-host bandwidth caps and dodges a failing CDN node on the fly.
- **Retries that keep speed**: a dropped range is retried quickly (0.5s backoff) and, if it keeps failing, requeued to another worker/host — a few dead connections no longer collapse the download into single-stream mode.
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

Mirrors, checksums, several files at once:

    turbo get -N 16 -m https://mirror1/f.iso -m https://mirror2/f.iso https://main/f.iso
    turbo get -sha256 <64-hex-digest> <url>   # verify after download, delete on mismatch
    turbo get url1 url2 url3             # batch: files download in parallel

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
| `turbo get <url>` | segmented download + resume (`-o`, `-N`, `-q`, `-H`, `-U`, `-timeout`, `-m mirror`, `-sha256`) |
| `turbo get url1 url2 …` | batch mode: several files in parallel |
| `turbo bench <url>` | compare turbo N=1 / N=N / curl |
| `turbo serve` | daemon: proxy + cache + queue (`-addr`, `-cache-ttl`) |
| `turbo service install/uninstall` | daemon autostart (launchd/systemd) |
| `turbo add <url> [-o out]` / `turbo jobs` | daemon download queue |
| `turbo cache list/clear` | local download cache |
| `turbo brew <args…>` | brew with parallel bottle prefetch |
| `turbo curl/wget <args…>` | compatible shims |
| `turbo install-shims` / `turbo status` | install shims / daemon overview |

## Architecture

- `internal/dl` — HTTP engine (probe → adaptive range queue over `WriteAt` → retry/rebalance → resume → single-stream fallback) and the SFTP engine (parallel SSH sessions).
- `internal/cache` — URL-keyed cache, TTL + ETag revalidation.
- `internal/daemon` — forward proxy (plain HTTP accelerated, CONNECT tunneled), JSON queue API.
- `internal/brew` — parallel bottle prefetch (`brew fetch` × N via the turbo shim).
- `internal/service` — launchd / systemd --user units.
- `internal/shim` — curl/wget-compatible shims (`.cmd` on Windows).

## Benchmarks

Local lab (128 MB file, per-connection speeds intentionally uneven 1–4 MB/s — the classic slow-file-host profile; same N=8 for both engines):

| engine | time | throughput |
|---|---|---|
| curl (1 stream) | ~2 min | ~1 MB/s |
| turbo v0.3 (fixed segments) | 16.3 s | 8.2 MB/s |
| turbo v0.4 (adaptive queue) | **8.1 s** | **16.6 MB/s** |
| turbo v0.4, N=16 | **4.0 s** | **33.4 MB/s** |

Two hosts, each capping aggregate bandwidth at 8 MB/s (`-m` mirror):

| source | throughput |
|---|---|
| one capped host | 8.4 MB/s |
| host + mirror | **16.7 MB/s** |

Every run verified by SHA-256. Run your own: `turbo bench <url>`.

Real network, big CDNs (VSCode/Microsoft, GitHub assets): both sides ~2–3 MB/s — those CDNs cap bandwidth per client IP, and no downloader can beat that. What turbo still adds there: it recovers from stalled connections automatically (curl can hang or fail mid-transfer) and validates mirror sizes.

The multi-connection wins come from hosts that throttle **per connection** — file hosts, slow mirrors, SFTP, high-RTT links. `turbo bench <url>` shows which kind you're facing.

## Honest limitations

- CDNs that don't throttle per connection (Fastly and friends) already saturate your link — no win there; `turbo bench` will tell you.
- HTTPS through the daemon proxy is tunneled without acceleration (no MITM by design).
- SFTP requires SSH access (agent or `~/.ssh/id_*`).

## Test doubles

`.tmp-test/` — local test servers: `segserver.go` (throttled HTTP with Range), `sftpserver.go` (SFTP with password auth).

## License

MIT — [LICENSE](LICENSE).
