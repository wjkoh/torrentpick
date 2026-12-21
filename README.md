# torrentpick

[![CI](https://github.com/wjkoh/torrentpick/actions/workflows/ci.yml/badge.svg)](https://github.com/wjkoh/torrentpick/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/wjkoh/torrentpick.svg)](https://pkg.go.dev/github.com/wjkoh/torrentpick)
[![License: Apache-2.0](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](LICENSE)

Search terabyte torrents and download only the files you need. One static Go binary with a live terminal UI, background seeding daemon, and JSON CLI for AI agents.

Pass `.torrent` files to search and start selective transfers; run bare `torrentpick` with no arguments to view and manage live daemon transfers. Zero runtime dependencies (`CGO_ENABLED=0`). Read the design write-up at [wjkoh.com/posts/torrentpick](https://wjkoh.com/posts/torrentpick/).

## Screenshots

### Search and Transfer (`torrentpick -o ./out ~/torrents/*.torrent`)

Starts a detached background daemon automatically. Press `TAB` or `ENTER` on any file to download immediately and pin live progress above search results.

![torrentpick live search and transfers](docs/screenshots/tui-live.svg)

### Live Transfers Only (`torrentpick`)

Running `torrentpick` with no arguments opens the exact same interface directly on your active, paused, and completed daemon transfers. Press `Space` or `→` to expand multi-file jobs inline.

![torrentpick live transfers view](docs/screenshots/tui-transfers.svg)

### Safe Detach Confirmation

Pressing `ESC`, `Ctrl+C`, or `q` prompts once so background downloads continue uninterrupted when you close the terminal, or lets you stop the daemon immediately with `k`.

![torrentpick detach confirmation](docs/screenshots/tui-quit-modal.svg)

## Why torrentpick

- **Zero external dependencies:** Pure Go powered by `github.com/anacrolix/torrent` and Bubble Tea. No `aria2c`, `fzf`, Python, or web UI.
- **Instant multi-torrent search:** Parses `.torrent` bencode metadata concurrently across all CPU cores with multi-word `AND` and `!exclude` filtering.
- **Good-citizen seeding by default:** Extracts verified files to `-o` immediately, then seeds in the background daemon until `2.0x` upload ratio or `72 hours` (whichever comes first) before pruning temporary cache automatically. Pass `--seed-ratio 0` to disable, and `--standalone` stays at `0` so scripts exit immediately.
- **Built for terabyte archives:** Raises `RLIMIT_NOFILE` on Unix systems and clears oversized BEP-9 `metadata_size` handshakes above 16 MiB so massive swarms stay connected.
- **Agent-first CLI contract:** Structured `--json` and `--ndjson` streams, stdin pipelines, `--dry-run` previews, deterministic exit codes, and `--max-files` / `--max-bytes-gb` safety caps.

## Install

```sh
# Homebrew
brew install wjkoh/tap/torrentpick

# Nix Flakes
nix profile install github:wjkoh/torrentpick
# or run without installing
nix run github:wjkoh/torrentpick -- --help

# Go
go install github.com/wjkoh/torrentpick/cmd/torrentpick@latest
```

## Commands at a Glance

### Interactive TUI

```sh
# Search torrents and start or manage transfers (auto-starts daemon)
torrentpick -o ./downloads ~/torrents/*.torrent

# View and manage live transfers in the running daemon
torrentpick

# Run in foreground without the background daemon (resumes via <out>/.torrentpick-state/)
torrentpick --standalone -o ./downloads ~/torrents/*.torrent
```

| Key | Search + Transfers Mode | Transfers-Only Mode (`torrentpick`) |
| :--- | :--- | :--- |
| **`↑` / `↓`** | Move across pinned transfers and files | Move across transfers (`j` / `k` also supported) |
| **`TAB` / `ENTER`** | Start file download, or pause/resume transfer | Pause or resume transfer (`p` / `r` also supported) |
| **`→` / `←`** | Expand or collapse per-file progress | Expand or collapse per-file progress (`Space` / `v` also supported) |
| **`Ctrl+D`** | Cancel and remove highlighted transfer | Cancel and remove transfer (`d` / `x` also supported) |
| **`Ctrl+K`** | Clean completed transfers | Clean completed transfers (`c` also supported) |
| **`Ctrl+S` / `Ctrl+U`** | Cycle sort order / clear search query | n/a |
| **`ESC` / `Ctrl+C` / `q`** | Open detach modal (`q` when search is empty) | Open detach modal |

### Transfers and Daemon

```sh
torrentpick status              # Summary table of daemon and transfers
torrentpick status -v           # Per-torrent and per-file breakdown
torrentpick status --json       # Structured JSON for scripts and agents
torrentpick status --debug      # Raw peer and wire telemetry
torrentpick pause job-1         # Pause one transfer
torrentpick resume job-1        # Resume a paused transfer
torrentpick remove job-1        # Cancel and remove one transfer
torrentpick remove --completed  # Clear all finished transfers
torrentpick daemon --stop       # Stop the background daemon cleanly
```

### Headless and AI-Agent Automation

```sh
# 1. Search multiple torrents with multi-word AND + !exclude and sort by size
torrentpick list --json --sort size-desc -q "climate 2026 !demo" ~/torrents/

# 2. Preview exact destinations and byte totals without touching the network
torrentpick download --dry-run --json -o ./out --match "climate !demo" ~/torrents/

# 3. Pipe filtered NDJSON entries directly into download with safety caps
torrentpick list --ndjson -q "Sintel_meta" Sintel_archive.torrent \
  | torrentpick download --from-stdin --json --progress-ndjson \
      --max-files 5 --max-bytes-gb 0.1 -o ./out

# 4. Download exact IDs returned by list (<torrentIdx>:<fileIdx>)
torrentpick download --json --wait -o ./out --select "0:1,0:3-5,1:1" a.torrent b.torrent
```

### Common Flags

| Flag | Default | Description |
| :--- | :--- | :--- |
| **`-o`, `--out`** | `./downloads` | Destination directory for downloaded files |
| **`-q`, `--query`** | `""` | Search filter using multi-word `AND` and `!exclude` |
| **`--flatten`** | `false` | Write files directly in `-o` using basenames |
| **`--seed-ratio`** | `2.0` (`0` in `--standalone`) | Target upload ratio in daemon mode (`0` disables seeding) |
| **`--seed-time`** | `4320` (`72h`) | Max minutes to seed after completion (`0` disables unless `--seed-ratio` is set) |
| **`--skip-existing`** | `true` | Skip files already on disk with exact expected size |
| **`--standalone`** | `false` | Force foreground transfer without the daemon |
| **`--dry-run`** | `false` | Emit planned targets without downloading |
| **`--max-files`** | `50` | Safety cap on matched files in headless mode (`0` disables) |
| **`--max-bytes-gb`** | `0` | Safety cap on total download size in GiB (`0` disables) |
| **`--json` / `--ndjson`** | `false` | Machine-readable output on `stdout` |

### Exit Codes

| Code | Meaning |
| :--- | :--- |
| **0** | Success or user cancelled interactive picker |
| **1** | Runtime, filesystem, daemon, or transfer error |
| **2** | Invalid flags, missing arguments, or malformed input |
| **3** | Safety guardrail exceeded (`--max-files` or `--max-bytes-gb`) |

## Development and Testing

```sh
# Run unit, TUI, daemon, localhost-swarm, and E2E binary tests with race detector
go test -race -count=1 ./...

# Opt-in live WAN selective download test against Blender CC-BY Sintel on archive.org (~7 KiB)
TORRENTPICK_LIVE_TEST=1 CGO_ENABLED=0 go test -v -count=1 ./...

# Validate Nix flake and pinned vendorHash
nix flake check --no-build
nix build --no-link
```

## License

Apache License 2.0. See [LICENSE](LICENSE).
