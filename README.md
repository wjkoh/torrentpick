# torrentpick

[![CI](https://github.com/wjkoh/torrentpick/actions/workflows/ci.yml/badge.svg)](https://github.com/wjkoh/torrentpick/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/wjkoh/torrentpick.svg)](https://pkg.go.dev/github.com/wjkoh/torrentpick)
[![License: Apache-2.0](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](LICENSE)

`torrentpick` is a pure-Go multi-torrent indexer, unified borderless TUI, and background BitTorrent daemon built for selective downloads from terabyte-scale open archives.

It ships as a single static binary with zero runtime dependencies. You do not need `aria2c`, `fzf`, Python, or a web UI to pick three datasets out of ten multi-terabyte `.torrent` files.

## Screenshots

### Unified Live TUI

Running `torrentpick -o ./out ~/torrents/*.torrent` auto-starts a detached background daemon. Press `TAB` or `ENTER` on any file to begin downloading immediately and pin live progress above search results.

![torrentpick unified live TUI](docs/screenshots/tui-live.svg)

### Reattach to Transfers Anytime

Running `torrentpick` with no arguments reattaches to your running daemon, automatically restores your last `.torrent` catalog so you can keep searching and adding files, or shows a clean transfers-only view when no catalog was opened yet. Press `→` (or `Space`/`v` in transfers-only mode) to expand per-file progress on multi-file jobs.

![torrentpick transfers view](docs/screenshots/tui-watch.svg)

### Two-Step Detach Confirmation

Pressing `ESC`, `Ctrl+C`, or `q` opens a centered confirmation dialog so you never lose track of background transfers or forget how to stop the daemon.

![torrentpick quit confirmation modal](docs/screenshots/tui-quit-modal.svg)

## Why torrentpick

- **Pure Go static binary:** Powered by `github.com/anacrolix/torrent` and Bubble Tea with `CGO_ENABLED=0` and zero external tools.
- **Instant multi-torrent search:** Parses `.torrent` bencode metadata concurrently across all CPU cores with multi-word `AND` and `!exclude` filtering.
- **Unified live TUI and daemon:** Auto-starts a Unix-socket background daemon with persistent `bbolt` piece-level resume and automatic cache pruning after job completion.
- **Built for terabyte archives:** Raises `RLIMIT_NOFILE` on Unix systems and clears oversized BEP-9 `metadata_size` handshakes above 16 MiB so swarms with tens of thousands of files stay connected.
- **Agent-first CLI contract:** Structured `--json` and `--ndjson` output, stdin pipelines, `--dry-run` previews, deterministic exit codes, and `--max-files` / `--max-bytes-gb` safety caps.

## Installation

### Homebrew

```sh
brew install wjkoh/tap/torrentpick
```

### Nix Flakes

```sh
nix profile install github:wjkoh/torrentpick
# or run directly without installing
nix run github:wjkoh/torrentpick -- --help
```

### Go

```sh
go install github.com/wjkoh/torrentpick/cmd/torrentpick@latest
```

### From Source

```sh
git clone https://github.com/wjkoh/torrentpick.git
cd torrentpick
CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=dev" -o ./torrentpick ./cmd/torrentpick
```

## Quick Start

### Interactive Live TUI

```sh
torrentpick -o ~/downloads/open-archives ~/torrents/*.torrent
```

- **Search:** Type multiple space-separated keywords for `AND` matching, and prefix any term with `!` to exclude matches.
- **Download or pause:** Press `TAB` or `ENTER` on a file to start downloading immediately, pause an active transfer, or resume a paused job.
- **Manage transfers:** Press `→` to expand per-file progress on multi-file jobs, `Ctrl+D` to remove a job, `Ctrl+S` to cycle sort order, `Ctrl+U` to clear search, and `Ctrl+K` to clean completed transfers.
- **Detach safely:** Press `ESC`, `Ctrl+C`, or `q` twice to close the UI while transfers continue in the background, or press `k` in the modal to stop the daemon immediately. Run `torrentpick` with no arguments anytime to reattach.
- **Standalone foreground mode:** Add `--standalone` to run without a daemon while keeping persistent piece resume inside `<outDir>/.torrentpick-state/`.

### Daemon Management

```sh
# Reattach the unified TUI directly to the running daemon (alias: torrentpick watch)
torrentpick

# Inspect jobs, per-file progress, or raw peer/piece diagnostics
torrentpick status
torrentpick status -v
torrentpick status --debug
torrentpick status --json

# Control individual or completed jobs
torrentpick pause job-1
torrentpick resume job-1
torrentpick remove job-1
torrentpick remove --completed

# Stop the background daemon cleanly
torrentpick daemon --stop
```

## AI-Agent and Automation Interface

Every non-interactive subcommand supports clean machine-readable JSON on `stdout`, keeps human diagnostics on `stderr`, and returns predictable exit codes.

```sh
# 1. Index and search multiple .torrent files with sorting
torrentpick list --json --sort size-desc -q "climate 2026 !demo" ~/torrents/

# 2. Preview exact destination paths and total bytes without touching the network
torrentpick download --dry-run --json -o ./out --match "climate !demo" ~/torrents/

# 3. Pipe filtered NDJSON entries directly into download with safety caps
torrentpick list --ndjson -q "Sintel_meta" Sintel_archive.torrent \
  | torrentpick download --from-stdin --json --progress-ndjson \
      --max-files 5 --max-bytes-gb 0.1 -o ./out

# 4. Download exact IDs returned by list (<torrentIdx>:<fileIdx>)
torrentpick download --json --wait -o ./out --select "0:1,0:3-5,1:1" a.torrent b.torrent
```

### Subcommand Reference

| Command | Purpose |
| :--- | :--- |
| **`torrentpick <torrent\|dir>...`** | Open unified live TUI to search torrents and manage transfers (saves catalog session in daemon) |
| **`torrentpick`** | Reattach unified TUI to running daemon (restores last catalog, or transfers-only if none) |
| **`status`** | Print daemon health and transfer summaries with `-v`, `--json`, or `--debug` |
| **`pause` / `resume`** | Pause or resume a daemon transfer by job ID |
| **`remove`** | Remove a single job by ID, `--completed`, or `--all` |
| **`daemon`** | Run the Unix-socket background daemon or stop it via `--stop` |
| **`list`** | Instant bencode search with `-q`, `--regex`, `--sort`, `--limit`, `--json`, and `--ndjson` |
| **`download`** | Strictly headless selective download via `--select`, `--match`, `--match-regex`, or `--from-stdin` |
| **`version`** | Print build version in plain text or `--json` |

### Exit Codes

| Code | Meaning |
| :--- | :--- |
| **0** | Success or user cancelled interactive picker |
| **1** | Runtime, filesystem, daemon, or transfer error |
| **2** | Invalid flags, missing arguments, or malformed input |
| **3** | Safety guardrail exceeded on `--max-files` or `--max-bytes-gb` |

## Development and Testing

```sh
# Format, vet, and run unit, TUI, localhost-swarm, and E2E binary tests with race detector
go test -race -count=1 ./...

# Opt-in live WAN selective download test against Blender CC-BY Sintel on archive.org (~7 KiB)
TORRENTPICK_LIVE_TEST=1 CGO_ENABLED=0 go test -v -count=1 ./...

# Validate Nix flake and pinned vendorHash
nix flake check --no-build
nix build --no-link
```

## License

Apache License 2.0. See [LICENSE](LICENSE).
