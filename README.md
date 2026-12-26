<div align="center">

# ⚡ turbo

**Download accelerator for the terminal**

Multi-connection, mirror-racing, never-hangs downloads for humans *and* agents —
one line to install, nothing to configure.

[![release](https://img.shields.io/github/v/release/Nth-std/turbo)](https://github.com/Nth-std/turbo/releases)
[![license](https://img.shields.io/github/license/Nth-std/turbo)](LICENSE)
[![platforms](https://img.shields.io/badge/platform-macOS%20%7C%20Linux%20%7C%20Windows-blue)](#install)
[![go](https://img.shields.io/badge/Go-1.22%2B-00ADD8?logo=go&logoColor=white)](https://go.dev)

**English** · [Русский](README.ru.md)

```text
$ turbo get https://mirror.example.com/ubuntu-24.04.iso
ubuntu-24.04.iso  45.2% |███████████░░░░░░░░░| 1.6 GB/3.5 GB @ 84.2 MB/s eta 00:23  conn:8
saved ubuntu-24.04.iso (3.5 GB, 41s, 86.3 MB/s, 8 conn)
```

**Single stream throttled to 5 MB/s? turbo opens 8 and races them.**
**Connection stalls mid-transfer? turbo notices and re-routes in seconds — it doesn't hang.**
**Downloading the same file twice? Second copy comes from the local cache instantly.**
**Flags work curl-style, in any position** — `turbo get <url> -o file`, `turbo get -o file <url>`, even between URLs.

</div>

---

## Highlights

| | |
|---|---|
| ⚡ **Adaptive multi-connection engine** | The file is split into fine ranges; every free worker grabs the largest unfinished one. Slow or stalled connections automatically get less work — no idle workers watching one connection crawl to the finish. **16 connections by default.** |
| 🔁 **Mirrors** | `-m url2 -m url3` — ranges round-robin across several sources of the same file, verified by size. Bypasses per-host bandwidth caps, dodges a dying CDN node mid-download. |
| ⏸️ **Resume that works** | Ctrl-C, crash, Wi-Fi drop — rerun the same command and it continues from where it stopped. Sidecar state validated by ETag/size. |
| 🛟 **Retries that keep speed** | Failed ranges are retried fast and requeued to another worker/host — a few dead connections don't collapse the download into single-stream mode. Stalled transfers are cut by a 30 s watchdog and retried. |
| 📦 **Batch mode** | `turbo get url1 url2 url3` — several files in parallel. |
| 🔒 **Checksums** | `-sha256 <hex>` — verified after download; mismatch deletes the file and fails loudly. |
| 🗄️ **Instant cache repeats** | The always-on daemon keeps a URL-keyed cache: repeated downloads (agents love these) are served from disk instantly; stale entries are revalidated with `If-None-Match`. |
| 🍺 **Homebrew prefetch** | `turbo brew install wget jq ripgrep` — bottles are fetched in parallel into brew's cache, then poured locally. |
| 🧩 **curl/wget shims** | Simple GET downloads routed through turbo automatically — for you *and* your coding agents. Everything else passes through untouched. |
| 🖥️ **SFTP** | The same multi-connection engine over separate SSH sessions (agent/keys, known_hosts verification). |

## Install

macOS / Linux (binary → `/usr/local/bin`, or `~/.local/bin` without sudo):

```sh
curl -fsSL https://raw.githubusercontent.com/Nth-std/turbo/main/install.sh | sh
```

Windows (PowerShell; installs to `%LOCALAPPDATA%\Programs\turbo`, adds itself to user PATH):

```powershell
irm https://raw.githubusercontent.com/Nth-std/turbo/main/install.ps1 | iex
```

With Go:

```sh
go install github.com/Nth-std/turbo@latest
```

From source:

```sh
git clone https://github.com/Nth-std/turbo && cd turbo && make build
```

## Quick start

```sh
turbo get <url>                     # download (name from URL), live progress, resume
turbo get -q <url> -o f.bin         # agent-friendly: quiet, clean exit codes
turbo get url1 url2 url3            # batch: several files at once
turbo bench <url>                   # turbo N=1 vs turbo N=N vs curl — see your real numbers
```

More speed, more control:

```sh
turbo get -N 32 <url>                            # more connections (default 16, max 32)
turbo get -m https://mirror/f.iso <url>          # race a mirror
turbo get -sha256 <64-hex> <url>                 # verify checksum
turbo get -H 'Cookie: session=…' -U 'MyApp/1.0' <url>   # headers, custom UA
```

The always-on daemon (cache + queue; starts at login):

```sh
turbo service install               # launchd (macOS) / systemd --user (Linux)
turbo status                        # daemon + cache overview
```

Transparent acceleration for your shell and agents:

```sh
turbo install-shims
# add to ~/.zshrc:
export PATH="$HOME/.turbo/bin:$PATH"               # curl/wget GETs get accelerated
export HOMEBREW_CURL_PATH="$HOME/.turbo/bin/curl"  # even plain brew downloads
```

Shims accelerate only simple GET downloads (`curl -L -o file url`); everything else (POST, HEAD, stdout streams) passes through to the real curl/wget. Homebrew bottles go parallel automatically with `turbo brew install …`.

## Benchmarks

**Lab** — 128 MB file from a server with uneven per-connection speeds (1–4 MB/s), the classic slow-file-host profile. Same connection count for both engines; every run verified by SHA-256:

| engine | time | throughput |
|---|---|---|
| curl (1 stream) | ~2 min | ~1 MB/s |
| turbo v0.3 (fixed segments) | 16.3 s | 8.2 MB/s |
| **turbo v0.4 (adaptive queue), N=8** | **8.1 s** | **16.6 MB/s — 2× at the same N** |
| **turbo v0.4, N=16** | **4.0 s** | **33.4 MB/s — 4×** |

**Mirrors** — two hosts, each capping aggregate bandwidth at 8 MB/s:

| source | throughput |
|---|---|
| one capped host | 8.4 MB/s |
| host + mirror (`-m`) | **16.7 MB/s** |

**Real network, big CDNs** (Microsoft, GitHub, python.org, blender.org, kernel.org — 68–294 MB assets, repeated head-to-head runs): turbo ≈ curl — these networks cap sustained bandwidth per route (~2–4 MB/s during testing) and no downloader can beat the pipe. What turbo still adds there: it recovers from stalled connections automatically (curl can hang or fail mid-transfer), never measured slower than curl, and it shows live `conn:N` so you can see the parallel engine working.

The multi-connection wins come from hosts that throttle *per connection* — file hosts, slow mirrors, SFTP, high-RTT links. On those, turbo measured **2–4× at the same connection count**. `turbo bench <url>` tells you which case you're facing in 30 seconds — it downloads with turbo N=1, turbo N=8 and curl and prints the table.

## All commands

| Command | What it does |
|---|---|
| `turbo get <url>` | segmented download + resume (`-o`, `-N`, `-q`, `-H`, `-U`, `-timeout`, `-m`, `-sha256`) |
| `turbo get url1 url2 …` | batch mode: several files in parallel |
| `turbo bench <url>` | compare turbo N=1 / N=N / curl |
| `turbo serve` | daemon: proxy + cache + queue (`-addr`, `-cache-ttl`) |
| `turbo service install/uninstall` | daemon autostart (launchd / systemd) |
| `turbo add <url> [-o out]` · `turbo jobs` | daemon download queue |
| `turbo cache list/clear` | local download cache |
| `turbo brew <args…>` | brew with parallel bottle prefetch |
| `turbo curl/wget <args…>` | curl/wget-compatible shims |
| `turbo install-shims` · `turbo status` | install shims / daemon overview |

## How it works

```text
probe (Range: bytes=0-0) ─► 206? ─► split into ~4 ranges/connection
        │                                    │
        └─ no ranges / small file            workers pull largest unfinished range
           ─► single stream                  ►  WriteAt into sparse .part
                                             ►  fail? retry fast, requeue to another
                                             ►     worker/host, 30s stall watchdog
                                             ►  done? merge ranges, rename
```

- `internal/dl` — HTTP engine (probe → adaptive range queue → retry/rebalance → resume → single-stream fallback) and the SFTP engine (parallel SSH sessions).
- `internal/cache` — URL-keyed cache, TTL + ETag revalidation.
- `internal/daemon` — forward proxy (plain HTTP accelerated, CONNECT tunneled, no MITM), JSON queue API.
- `internal/brew` — parallel bottle prefetch (`brew fetch` × N via the turbo shim).
- `internal/service` — launchd / systemd --user units.
- `internal/shim` — curl/wget-compatible shims (`.cmd` on Windows).

## FAQ

**Will it make *every* download faster?**
No — and nothing can. Servers that already saturate your link (Fastly-style CDNs, per-IP caps) see no gain. Servers that throttle per connection see 2–8×. `turbo bench` tells you which kind you're facing in 30 seconds.

**Is it safe?**
No MITM anywhere: HTTPS is tunneled, not intercepted; nothing is added to system trust stores. Shims only intercept plain GET downloads and pass everything else through untouched. Checksums can be enforced with `-sha256`.

**Why does an agent want this?**
`-q` quiet mode with clean exit codes, resume after interrupts, instant cache repeats for repeated downloads, and transparent curl/wget shims — agents get faster downloads without changing how they call curl.

## Development

```sh
make build      # ./turbo
make test       # go vet
make dist       # release archives for all 6 platforms → dist/
```

Test doubles for the engine live in `.tmp-test/` (throttled HTTP server with Range/drop/vary modes, SFTP server).

## License

MIT — [LICENSE](LICENSE).
