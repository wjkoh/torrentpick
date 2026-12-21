// Package cli implements the torrentpick command-line interface and AI-agent
// JSON/NDJSON contract.
package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/mattn/go-isatty"

	"github.com/wjkoh/torrentpick/internal/daemon"
	"github.com/wjkoh/torrentpick/internal/engine"
	"github.com/wjkoh/torrentpick/internal/index"
	"github.com/wjkoh/torrentpick/internal/tui"
)

const (
	ExitOK      = 0
	ExitRuntime = 1
	ExitUsage   = 2
	ExitGuard   = 3
)

type downloadFlags struct {
	OutDir       string
	Query        string
	Match        string
	MatchRegex   string
	SelectIDs    string
	FromStdin    bool
	Flatten      bool
	SeedTime     int
	SeedRatio    float64
	DryRun       bool
	NoTUI        bool
	JSONOutput   bool
	ProgressJSON bool
	MaxFiles     int
	MaxBytesGB   float64
	MaxConns     int
	ListenPort   int
	NoUpload     bool
	SkipExisting bool
	StateDir     string
	Standalone   bool
	Wait         bool
}

// Run executes torrentpick with the given arguments and returns a process exit code.
func Run(args []string, version string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		// When run interactively with no arguments and a daemon is running,
		// open the unified TUI directly in live transfers view.
		stateDir := daemon.DefaultStateDir()
		if isTerminalReader(stdin) {
			if health, err := daemon.Probe(stateDir); err == nil {
				ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
				defer stop()
				if err := tui.RunTransfers(ctx, daemon.NewClient(stateDir), health, stdin, stderr); err != nil {
					return emitErr(stdout, stderr, false, ExitRuntime, err.Error())
				}
				return ExitOK
			}
		}
		fmt.Fprintf(stderr, "No daemon running yet. Pass .torrent files or a folder to search (e.g. 'torrentpick -o ./out ~/Downloads/*.torrent'; defaults to ./downloads if -o is omitted).\n\n")
		printRootUsage(stderr, version)
		return ExitUsage
	}

	switch args[0] {
	case "-h", "--help", "help":
		printRootUsage(stdout, version)
		return ExitOK
	case "-V", "--version", "version":
		return runVersion(args[1:], version, stdout, stderr)
	case "list":
		return runList(args[1:], stdout, stderr)
	case "download":
		return runDownload(args[1:], stdin, stdout, stderr, false)
	case "pick":
		return runDownload(args[1:], stdin, stdout, stderr, true)
	case "daemon":
		return runDaemon(args[1:], stdout, stderr)
	case "status":
		return runStatus(args[1:], stdout, stderr)
	case "watch":
		return runWatch(args[1:], stdin, stdout, stderr)
	case "pause", "resume", "remove", "cancel":
		return runJobAction(args[0], args[1:], stdout, stderr)
	default:
		return runDownload(args, stdin, stdout, stderr, true)
	}
}

func printRootUsage(w io.Writer, version string) {
	fmt.Fprintf(w, `torrentpick %s - selective multi-torrent downloader (TUI + daemon + agent CLI)

Interactive TUI:
  torrentpick [flags] <torrent|dir> ...   Search torrents and manage live transfers (auto-starts daemon)
  torrentpick                             View and manage live transfers (when daemon is running)

Transfers & Daemon:
  torrentpick status [-v | --json | --debug]          Show daemon and transfer status
  torrentpick pause [flags] <job-id>                  Pause a transfer
  torrentpick resume [flags] <job-id>                 Resume a paused transfer
  torrentpick remove [flags] <job-id|--completed|--all> Remove transfer(s)
  torrentpick daemon [--stop]                         Run or stop the background daemon

Headless / AI-Agent Automation:
  torrentpick list [flags] <torrent|dir> ...          Search files (--json / --ndjson / --sort)
  torrentpick download [flags] <torrent|dir> ...      Non-interactive download (--select / --match / --from-stdin)

Common Flags (place flags before positional arguments):
  -o, --out <dir>          Destination directory (default "./downloads")
  -q, --query <text>       Search filter (multi-word AND, !exclude)
      --flatten            Save files directly in -o without nested folders
      --seed-ratio <x>     Upload ratio target in daemon mode (default 2.0; 0 disables)
      --seed-time <m>      Max seeding minutes in daemon mode (default 4320 = 72h)
      --standalone         Foreground download without daemon (defaults to no seeding)
  -V, --version            Print version

Environment:
  TORRENTPICK_STATE_DIR    Override daemon state dir (default $XDG_STATE_HOME/torrentpick or ~/.local/state/torrentpick)

Exit Codes:  0 ok  ·  1 runtime error  ·  2 usage error  ·  3 safety cap exceeded
Run 'torrentpick <command> --help' for subcommand flags, examples, and JSON schemas.
`, version)
}

func runVersion(args []string, version string, stdout, stderr io.Writer) int {
	var jsonOut bool
	fs := flag.NewFlagSet("torrentpick version", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.BoolVar(&jsonOut, "json", false, "Emit structured JSON version object")
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: torrentpick version [flags]\n\nFlags:\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if jsonOut {
		return emitJSON(stdout, map[string]string{
			"name":    "torrentpick",
			"version": version,
		})
	}
	fmt.Fprintf(stdout, "torrentpick %s\n", version)
	return ExitOK
}

func runList(args []string, stdout, stderr io.Writer) int {
	var (
		query     string
		regexStr  string
		sortStr   string
		jsonOut   bool
		ndjsonOut bool
		limit     int
	)

	fs := flag.NewFlagSet("torrentpick list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&query, "q", "", "Multi-word AND / !exclude filter on torrent name and file path")
	fs.StringVar(&query, "query", "", "Multi-word AND / !exclude filter on torrent name and file path")
	fs.StringVar(&regexStr, "regex", "", "Regular expression filter on file path (Go RE2 syntax)")
	fs.StringVar(&sortStr, "sort", "default", "Sort order: default, name, size-desc, or size-asc")
	fs.BoolVar(&jsonOut, "json", false, "Emit structured JSON object on stdout")
	fs.BoolVar(&ndjsonOut, "ndjson", false, "Emit one JSON object per line (NDJSON) on stdout")
	fs.IntVar(&limit, "limit", 0, "Maximum entries to return (0 = unlimited)")
	fs.Usage = func() {
		fmt.Fprintf(stderr, `Usage: torrentpick list [flags] <file.torrent|dir> [...]

Indexes one or more .torrent files or directories concurrently and filters entries.
Note: Place all flags before <file.torrent|dir> arguments.

Flags:
`)
		fs.PrintDefaults()
		fmt.Fprintf(stderr, `
JSON Output:
  --json    {"total_indexed", "matched", "returned", "total_bytes", "entries": [Entry]}
  --ndjson  One Entry JSON object per line (pipe directly into 'torrentpick download --from-stdin')
  Entry     {"id", "torrent_path", "torrent_name", "index", "path", "size_bytes", "size_label"}

Examples:
  torrentpick list --json --sort size-desc -q "climate 2026 !demo" ~/torrents/
  torrentpick list --ndjson -q "Sintel_meta" Sintel.torrent | torrentpick download --from-stdin --dry-run --json
`)
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if fs.NArg() == 0 {
		return emitErr(stdout, stderr, jsonOut, ExitUsage, "at least one .torrent file or directory is required")
	}
	if limit < 0 {
		return emitErr(stdout, stderr, jsonOut, ExitUsage, "--limit must be >= 0")
	}

	sortOrder, err := index.ParseSortOrder(sortStr)
	if err != nil {
		return emitErr(stdout, stderr, jsonOut, ExitUsage, err.Error())
	}

	torrents, err := index.CollectTorrents(fs.Args())
	if err != nil {
		return emitErr(stdout, stderr, jsonOut, ExitRuntime, err.Error())
	}
	if len(torrents) == 0 {
		return emitErr(stdout, stderr, jsonOut, ExitUsage, "no .torrent files found in arguments")
	}

	entries, err := index.IndexTorrents(torrents)
	if err != nil {
		return emitErr(stdout, stderr, jsonOut, ExitRuntime, err.Error())
	}

	filtered, err := index.FilterEntries(entries, query, regexStr)
	if err != nil {
		return emitErr(stdout, stderr, jsonOut, ExitUsage, err.Error())
	}
	filtered = index.SortEntries(filtered, sortOrder)

	matched := len(filtered)
	if limit > 0 && len(filtered) > limit {
		filtered = filtered[:limit]
	}

	var totalBytes int64
	for _, e := range filtered {
		totalBytes += e.SizeBytes
	}

	switch {
	case ndjsonOut:
		enc := json.NewEncoder(stdout)
		for _, e := range filtered {
			if err := enc.Encode(e); err != nil {
				return emitErr(stdout, stderr, false, ExitRuntime, err.Error())
			}
		}
	case jsonOut:
		res := index.ListResult{
			TotalIndexed: len(entries),
			Matched:      matched,
			Returned:     len(filtered),
			TotalBytes:   totalBytes,
			Entries:      filtered,
		}
		if res.Entries == nil {
			res.Entries = []index.Entry{}
		}
		return emitJSON(stdout, res)
	default:
		for _, e := range filtered {
			fmt.Fprintf(stdout, "%s\t%9s\t[%s]\t%s\n", e.ID, e.SizeLabel, e.TorrentName, e.Path)
		}
		fmt.Fprintf(stderr, "Shown %d of %d matched (%d total indexed, %s).\n",
			len(filtered), matched, len(entries), index.FormatBytes(totalBytes))
	}
	return ExitOK
}

func runDownload(args []string, stdin io.Reader, stdout, stderr io.Writer, interactive bool) int {
	var cfg downloadFlags
	name := "torrentpick download"
	if interactive {
		name = "torrentpick pick"
	}

	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&cfg.OutDir, "o", "./downloads", "Target local directory for downloaded files")
	fs.StringVar(&cfg.OutDir, "out", "./downloads", "Target local directory for downloaded files")
	if interactive {
		fs.StringVar(&cfg.Query, "q", "", "Initial search query for interactive picker")
		fs.StringVar(&cfg.Query, "query", "", "Initial search query for interactive picker")
	}
	fs.StringVar(&cfg.Match, "match", "", "Non-interactive multi-word AND / !exclude filter")
	fs.StringVar(&cfg.MatchRegex, "match-regex", "", "Non-interactive RE2 regex filter on file path")
	fs.StringVar(&cfg.SelectIDs, "select", "", "Non-interactive comma-separated IDs from 'list' (e.g. 0:42,1:7-9)")
	fs.BoolVar(&cfg.FromStdin, "from-stdin", false, "Read JSON/NDJSON entries from stdin (no torrent args needed)")
	fs.BoolVar(&cfg.Flatten, "flatten", false, "Save downloaded files directly in -o using basenames")
	fs.Float64Var(&cfg.SeedRatio, "seed-ratio", daemon.DefaultSeedRatio, "Target upload ratio in daemon mode (default 2.0; 0 disables; 0 in foreground unless set)")
	fs.IntVar(&cfg.SeedTime, "seed-time", daemon.DefaultSeedTime, "Max minutes to seed in daemon mode (default 4320 = 72h; 0 in foreground unless set)")
	fs.BoolVar(&cfg.DryRun, "dry-run", false, "Plan selection and emit targets without downloading")
	if interactive {
		fs.BoolVar(&cfg.NoTUI, "no-tui", false, "Use simple line-based terminal picker instead of interactive TUI")
	}
	fs.BoolVar(&cfg.JSONOutput, "json", false, "Emit structured JSON summary on stdout")
	fs.BoolVar(&cfg.ProgressJSON, "progress-ndjson", false, "Emit periodic NDJSON progress events to stderr")
	fs.IntVar(&cfg.MaxFiles, "max-files", 50, "Safety cap on matched files in non-interactive mode (0 disables)")
	fs.Float64Var(&cfg.MaxBytesGB, "max-bytes-gb", 0, "Safety cap on total download size in GiB (0 disables)")
	fs.IntVar(&cfg.MaxConns, "max-conns", 80, "Max established peer connections per torrent")
	fs.IntVar(&cfg.ListenPort, "port", 0, "BitTorrent listen port (0 = random available port)")
	fs.BoolVar(&cfg.NoUpload, "no-upload", false, "Disable uploading pieces while downloading")
	fs.BoolVar(&cfg.SkipExisting, "skip-existing", true, "Skip file if destination already exists with exact expected size")
	fs.StringVar(&cfg.StateDir, "state-dir", daemon.DefaultStateDir(), "Daemon state directory for auto-handoff (env: TORRENTPICK_STATE_DIR)")
	fs.BoolVar(&cfg.Standalone, "standalone", false, "Force direct foreground download without daemon")
	fs.BoolVar(&cfg.Wait, "wait", false, "Wait for files to finish saving when handing off to a running daemon")
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: %s [flags] <file.torrent|dir> [...]\n\n", name)
		if interactive {
			fmt.Fprintf(stderr, "Launches the unified interactive TUI (auto-starting the background daemon unless --standalone is set).\n")
		} else {
			fmt.Fprintf(stderr, "Downloads selected files non-interactively.\n")
			fmt.Fprintf(stderr, "Daemon behavior: hands off asynchronously if a daemon is running at --state-dir (add --wait to block),\n")
			fmt.Fprintf(stderr, "otherwise runs in the foreground with zero seeding unless --seed-ratio or --seed-time is set.\n")
			fmt.Fprintf(stderr, "Never auto-starts a daemon (run 'torrentpick daemon' first for background seeding).\n")
		}
		fmt.Fprintf(stderr, "Note: Place all flags before <file.torrent|dir> arguments.\n\nFlags:\n")
		fs.PrintDefaults()
		fmt.Fprintf(stderr, `
JSON Output:
  Foreground / --dry-run: {"dry_run", "out_dir", "selected_count", "total_bytes", "elapsed_sec", "groups"}
  Daemon handoff:         {"id", "state", "out_dir", "percent", "completed_bytes", "total_bytes", "ratio", "torrents", "error"}
  On error:               {"error", "code"}  (exit 1 runtime · 2 usage · 3 safety cap exceeded)

Examples:
  torrentpick download --dry-run --json -o ./out --match "climate !demo" ~/torrents/
  torrentpick list --ndjson -q "Sintel_meta" Sintel.torrent | torrentpick download --from-stdin --json --max-files 5 --max-bytes-gb 0.1 -o ./out
  torrentpick download --json --wait -o ./out --select "0:1,0:3-5" a.torrent b.torrent
`)
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if err := validateDownloadFlags(cfg); err != nil {
		return emitErr(stdout, stderr, cfg.JSONOutput, ExitUsage, err.Error())
	}

	seedRatioSet := false
	seedTimeSet := false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "seed-ratio":
			seedRatioSet = true
		case "seed-time":
			seedTimeSet = true
		}
	})
	resolveSeedingFlags(&cfg, seedRatioSet, seedTimeSet)

	nonInteractive := !interactive || cfg.FromStdin || cfg.SelectIDs != "" || cfg.Match != "" || cfg.MatchRegex != ""

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var selected []index.Entry

	if cfg.FromStdin {
		entries, err := index.ReadEntriesFromStdin(stdin)
		if err != nil {
			return emitErr(stdout, stderr, cfg.JSONOutput, ExitUsage, fmt.Sprintf("reading stdin entries: %v", err))
		}
		selected = entries
	} else {
		if fs.NArg() == 0 {
			return emitErr(stdout, stderr, cfg.JSONOutput, ExitUsage, "at least one .torrent file or directory is required (or pass --from-stdin)")
		}
		torrents, err := index.CollectTorrents(fs.Args())
		if err != nil {
			return emitErr(stdout, stderr, cfg.JSONOutput, ExitRuntime, err.Error())
		}
		if len(torrents) == 0 {
			return emitErr(stdout, stderr, cfg.JSONOutput, ExitUsage, "no .torrent files found in arguments")
		}

		entries, err := index.IndexTorrents(torrents)
		if err != nil {
			return emitErr(stdout, stderr, cfg.JSONOutput, ExitRuntime, err.Error())
		}
		if len(entries) == 0 {
			return emitErr(stdout, stderr, cfg.JSONOutput, ExitRuntime, "no files found inside provided torrents")
		}

		if nonInteractive {
			if cfg.SelectIDs == "" && cfg.Match == "" && cfg.MatchRegex == "" {
				return emitErr(stdout, stderr, cfg.JSONOutput, ExitUsage,
					"headless 'download' requires --select, --match, --match-regex, or --from-stdin")
			}
			if cfg.SelectIDs != "" {
				selected, err = index.SelectByIDs(entries, cfg.SelectIDs)
				if err != nil {
					return emitErr(stdout, stderr, cfg.JSONOutput, ExitUsage, err.Error())
				}
			} else {
				selected, err = index.FilterEntries(entries, cfg.Match, cfg.MatchRegex)
				if err != nil {
					return emitErr(stdout, stderr, cfg.JSONOutput, ExitUsage, err.Error())
				}
			}
		} else {
			if !cfg.NoTUI && isTerminalReader(stdin) && !cfg.Standalone && !cfg.DryRun {
				absOut, err := filepath.Abs(cfg.OutDir)
				if err != nil {
					return emitErr(stdout, stderr, cfg.JSONOutput, ExitRuntime, fmt.Sprintf("resolving output dir: %v", err))
				}
				cfg.OutDir = absOut
				dc, health, _, err := daemon.EnsureDaemon(cfg.StateDir, daemon.SpawnOptions{
					ListenPort: cfg.ListenPort,
					MaxConns:   cfg.MaxConns,
					NoUpload:   cfg.NoUpload,
				})
				if err != nil {
					return emitErr(stdout, stderr, cfg.JSONOutput, ExitRuntime, err.Error())
				}
				pickerCfg := tui.PickerConfig{
					Query:        cfg.Query,
					OutDir:       cfg.OutDir,
					Flatten:      cfg.Flatten,
					SeedTime:     cfg.SeedTime,
					SeedRatio:    cfg.SeedRatio,
					SkipExisting: cfg.SkipExisting,
				}
				if err := tui.RunLivePicker(ctx, entries, pickerCfg, dc, health, stdin, stderr); err != nil {
					return emitErr(stdout, stderr, cfg.JSONOutput, ExitRuntime, err.Error())
				}
				return ExitOK
			}

			if !cfg.JSONOutput {
				fmt.Fprintf(stderr, "Indexed %d files across %d torrent(s).\n", len(entries), len(torrents))
			}
			selected, err = pickInteractiveFallback(ctx, entries, cfg, stdin, stderr)
			if err != nil {
				if errors.Is(err, tui.ErrCancelled) {
					if cfg.JSONOutput {
						return emitJSON(stdout, index.DownloadResult{DryRun: cfg.DryRun, OutDir: cfg.OutDir, Groups: []index.Group{}})
					}
					fmt.Fprintf(stderr, "Cancelled.\n")
					return ExitOK
				}
				return emitErr(stdout, stderr, cfg.JSONOutput, ExitRuntime, err.Error())
			}
		}
	}

	if len(selected) == 0 {
		if cfg.JSONOutput {
			return emitJSON(stdout, index.DownloadResult{DryRun: cfg.DryRun, OutDir: cfg.OutDir, Groups: []index.Group{}})
		}
		fmt.Fprintf(stderr, "No files matched or selected.\n")
		return ExitOK
	}

	var totalBytes int64
	for _, e := range selected {
		totalBytes += e.SizeBytes
	}

	if nonInteractive {
		if cfg.MaxFiles > 0 && len(selected) > cfg.MaxFiles {
			return emitErr(stdout, stderr, cfg.JSONOutput, ExitGuard,
				fmt.Sprintf("matched %d files which exceeds --max-files=%d (narrow query or raise --max-files)", len(selected), cfg.MaxFiles))
		}
		if cfg.MaxBytesGB > 0 {
			maxBytes := int64(cfg.MaxBytesGB * 1024 * 1024 * 1024)
			if totalBytes > maxBytes {
				return emitErr(stdout, stderr, cfg.JSONOutput, ExitGuard,
					fmt.Sprintf("matched %s which exceeds --max-bytes-gb=%.2f", index.FormatBytes(totalBytes), cfg.MaxBytesGB))
			}
		}
	}

	outDir, err := filepath.Abs(cfg.OutDir)
	if err != nil {
		return emitErr(stdout, stderr, cfg.JSONOutput, ExitRuntime, fmt.Sprintf("resolving output dir: %v", err))
	}

	groups := index.GroupSelected(selected)

	if cfg.DryRun {
		for i := range groups {
			for _, rel := range groups[i].Files {
				groups[i].SavedPaths = append(groups[i].SavedPaths, index.ResolveDestPath(outDir, rel, cfg.Flatten))
			}
		}
		if cfg.JSONOutput {
			return emitJSON(stdout, index.DownloadResult{
				DryRun:        true,
				OutDir:        outDir,
				SelectedCount: len(selected),
				TotalBytes:    totalBytes,
				Groups:        groups,
			})
		}
		fmt.Fprintf(stderr, "Dry run: %d file(s) (%s) across %d torrent(s) -> %s\n",
			len(selected), index.FormatBytes(totalBytes), len(groups), outDir)
		for _, g := range groups {
			fmt.Fprintf(stdout, "[%s] indices=%s\n", g.TorrentName, g.SelectSpec)
			for _, dst := range g.SavedPaths {
				fmt.Fprintf(stdout, "  -> %s\n", dst)
			}
		}
		return ExitOK
	}

	// Auto-handoff to a running daemon unless --standalone is set.
	if !cfg.Standalone {
		if _, err := daemon.Probe(cfg.StateDir); err == nil {
			dc := daemon.NewClient(cfg.StateDir)
			job, err := dc.SubmitJob(daemon.SubmitJobRequest{
				OutDir:       outDir,
				Flatten:      cfg.Flatten,
				SeedTime:     cfg.SeedTime,
				SeedRatio:    cfg.SeedRatio,
				SkipExisting: cfg.SkipExisting,
				Groups:       groups,
			})
			if err != nil {
				return emitErr(stdout, stderr, cfg.JSONOutput, ExitRuntime, fmt.Sprintf("submit to daemon: %v", err))
			}
			if cfg.Wait {
				finalJob, err := waitForDaemonJob(ctx, dc, job.ID, cfg, stderr)
				if err != nil {
					return emitErr(stdout, stderr, cfg.JSONOutput, ExitRuntime, err.Error())
				}
				job = finalJob
			}
			if cfg.JSONOutput {
				return emitJSON(stdout, job)
			}
			if cfg.Wait {
				fmt.Fprintf(stderr, "Daemon job %s finished (%s).\n", job.ID, job.State)
			} else {
				fmt.Fprintf(stderr, "Submitted %s to daemon (%d file(s) -> %s).\nRun 'torrentpick' or 'torrentpick status' to monitor.\n",
					job.ID, job.SelectedCount, job.OutDir)
			}
			return ExitOK
		}
	}

	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return emitErr(stdout, stderr, cfg.JSONOutput, ExitRuntime, fmt.Sprintf("creating output dir %s: %v", outDir, err))
	}

	fgSeedRatio, fgSeedTime := resolveForegroundSeeding(cfg, seedRatioSet, seedTimeSet)

	start := time.Now()
	if !cfg.JSONOutput {
		fmt.Fprintf(stderr, "\nDownloading %d file(s) (%s) across %d torrent(s) -> %s\n",
			len(selected), index.FormatBytes(totalBytes), len(groups), outDir)
	}

	if err := engine.ExecuteDownloads(ctx, outDir, groups, engine.Options{
		Flatten:      cfg.Flatten,
		SeedTime:     fgSeedTime,
		SeedRatio:    fgSeedRatio,
		MaxConns:     cfg.MaxConns,
		ListenPort:   cfg.ListenPort,
		NoUpload:     cfg.NoUpload,
		SkipExisting: cfg.SkipExisting,
		JSONOutput:   cfg.JSONOutput,
		ProgressJSON: cfg.ProgressJSON,
	}, stderr); err != nil {
		return emitErr(stdout, stderr, cfg.JSONOutput, ExitRuntime, err.Error())
	}

	elapsed := time.Since(start).Seconds()
	if cfg.JSONOutput {
		return emitJSON(stdout, index.DownloadResult{
			DryRun:        false,
			OutDir:        outDir,
			SelectedCount: len(selected),
			TotalBytes:    totalBytes,
			ElapsedSec:    elapsed,
			Groups:        groups,
		})
	}

	fmt.Fprintf(stderr, "\nDone in %.1fs.\n", elapsed)
	return ExitOK
}

func runDaemon(args []string, stdout, stderr io.Writer) int {
	var (
		cfg     daemon.Config
		stopNow bool
		jsonOut bool
	)
	fs := flag.NewFlagSet("torrentpick daemon", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&cfg.StateDir, "state-dir", daemon.DefaultStateDir(), "Directory for daemon socket, jobs.json, and piece cache (env: TORRENTPICK_STATE_DIR)")
	fs.IntVar(&cfg.ListenPort, "port", 0, "BitTorrent listen port (0 = random available port)")
	fs.IntVar(&cfg.MaxConns, "max-conns", 80, "Max established peer connections per torrent")
	fs.BoolVar(&cfg.NoUpload, "no-upload", false, "Disable uploading pieces while downloading")
	fs.StringVar(&cfg.LogLevel, "log-level", "warn", "Daemon log level in daemon.log (off, error, warn, info, debug)")
	fs.BoolVar(&stopNow, "stop", false, "Gracefully stop a running daemon")
	fs.BoolVar(&jsonOut, "json", false, "Emit JSON status for --stop: {\"status\": \"stopped\", \"state_dir\"}")
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: torrentpick daemon [flags]\n\nRuns or stops the persistent background BitTorrent daemon over a local Unix socket.\n\nFlags:\n")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if cfg.ListenPort < 0 || cfg.ListenPort > 65535 {
		return emitErr(stdout, stderr, jsonOut, ExitUsage, "--port must be between 0 and 65535")
	}
	if cfg.MaxConns < 0 {
		return emitErr(stdout, stderr, jsonOut, ExitUsage, "--max-conns must be >= 0")
	}

	if stopNow {
		c := daemon.NewClient(cfg.StateDir)
		if err := c.Shutdown(); err != nil {
			return emitErr(stdout, stderr, jsonOut, ExitRuntime, fmt.Sprintf("stop daemon: %v", err))
		}
		if jsonOut {
			return emitJSON(stdout, map[string]any{"status": "stopped", "state_dir": cfg.StateDir})
		}
		fmt.Fprintf(stderr, "Daemon stopping (%s).\n", cfg.StateDir)
		return ExitOK
	}

	d, err := daemon.New(cfg)
	if err != nil {
		return emitErr(stdout, stderr, jsonOut, ExitRuntime, err.Error())
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	fmt.Fprintf(stderr, "torrentpick daemon listening on %s (BitTorrent port %d, state: %s)\n",
		d.SocketPath(), d.LocalPort(), d.StateDir())
	if err := d.Start(ctx); err != nil {
		return emitErr(stdout, stderr, jsonOut, ExitRuntime, err.Error())
	}
	fmt.Fprintf(stderr, "torrentpick daemon stopped cleanly.\n")
	return ExitOK
}

func runStatus(args []string, stdout, stderr io.Writer) int {
	var (
		stateDir string
		jsonOut  bool
		verbose  bool
		debugOut bool
	)
	fs := flag.NewFlagSet("torrentpick status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&stateDir, "state-dir", daemon.DefaultStateDir(), "Daemon state directory (env: TORRENTPICK_STATE_DIR)")
	fs.BoolVar(&jsonOut, "json", false, "Emit structured JSON on stdout: {\"daemon\": HealthStatus, \"jobs\": [JobStatus]}")
	fs.BoolVar(&verbose, "v", false, "Show per-torrent and per-file breakdown")
	fs.BoolVar(&verbose, "verbose", false, "Show per-torrent and per-file breakdown")
	fs.BoolVar(&debugOut, "debug", false, "Dump raw torrent peer and wire statistics")
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: torrentpick status [flags]\n\nShows running daemon health and transfer status.\n\nFlags:\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}

	c := daemon.NewClient(stateDir)
	if debugOut {
		dump, err := c.DebugStatus()
		if err != nil {
			return emitErr(stdout, stderr, jsonOut, ExitRuntime,
				fmt.Sprintf("daemon debug unavailable at %s: %v", c.SocketPath(), err))
		}
		fmt.Fprint(stdout, dump)
		return ExitOK
	}

	health, err := c.Health()
	if err != nil {
		return emitErr(stdout, stderr, jsonOut, ExitRuntime,
			fmt.Sprintf("daemon not reachable at %s (start with 'torrentpick daemon'): %v", c.SocketPath(), err))
	}
	jobs, err := c.ListJobs()
	if err != nil {
		return emitErr(stdout, stderr, jsonOut, ExitRuntime, err.Error())
	}

	if jsonOut {
		return emitJSON(stdout, map[string]any{
			"daemon": health,
			"jobs":   jobs,
		})
	}

	fmt.Fprintf(stdout, "Daemon PID %d | Port %d | Active %d/%d | Uptime %ds | FD limit %d | Log %s\n",
		health.PID, health.ListenPort, health.ActiveJobs, health.TotalJobs, health.UptimeSec, health.FDLimit, health.LogPath)
	if len(jobs) == 0 {
		fmt.Fprintf(stdout, "No jobs queued.\n")
		return ExitOK
	}
	fmt.Fprintf(stdout, "%-8s %-12s %7s %-21s %-11s %-11s %-9s %-12s %s\n",
		"ID", "STATE", "PROG", "BYTES", "DOWN", "UP", "RATIO", "PEERS(SEED)", "OUT DIR")
	for _, j := range jobs {
		bytesStr := fmt.Sprintf("%s/%s", index.FormatBytes(j.CompletedBytes), index.FormatBytes(j.TotalBytes))
		downStr := index.FormatBytes(int64(j.RateBytesPerS)) + "/s"
		upStr := index.FormatBytes(int64(j.UploadRateBPS)) + "/s"
		ratioStr := fmt.Sprintf("%.2fx", j.Ratio)
		if j.SeedRatio > 0 {
			ratioStr = fmt.Sprintf("%.2f/%.1f", j.Ratio, j.SeedRatio)
		}
		peersStr := fmt.Sprintf("%d (%d)", j.ActivePeers, j.ConnectedSeeders)
		fmt.Fprintf(stdout, "%-8s %-12s %6.1f%% %-21s %-11s %-11s %-9s %-12s %s\n",
			j.ID, j.State, j.Percent, bytesStr, downStr, upStr, ratioStr, peersStr, j.OutDir)
		if j.Error != "" {
			fmt.Fprintf(stdout, "         error: %s\n", j.Error)
		}
		if verbose && len(j.Torrents) > 0 {
			for _, tp := range j.Torrents {
				sharedNote := ""
				if tp.SharedJobs > 1 {
					sharedNote = fmt.Sprintf("  (shared x%d)", tp.SharedJobs)
				}
				fmt.Fprintf(stdout, "  [torrent] %s  %5.1f%%  ↓%s/s ↑%s/s  peers:%d seeders:%d pending:%d total:%d%s\n",
					tp.TorrentName, tp.Percent,
					index.FormatBytes(int64(tp.DownloadRateBPS)), index.FormatBytes(int64(tp.UploadRateBPS)),
					tp.ActivePeers, tp.ConnectedSeeders, tp.PendingPeers, tp.TotalPeers, sharedNote)
				for _, fp := range tp.Files {
					mark := "[ ]"
					if fp.Saved {
						mark = "[✓]"
					} else if fp.CompletedBytes > 0 {
						mark = "[↓]"
					}
					_, base := index.SplitPath(fp.Path)
					fmt.Fprintf(stdout, "      %s %5.1f%%  %s/%s  %s\n",
						mark, fp.Percent, index.FormatBytes(fp.CompletedBytes), index.FormatBytes(fp.TotalBytes), base)
				}
			}
		}
	}
	return ExitOK
}

func runWatch(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	var stateDir string
	fs := flag.NewFlagSet("torrentpick watch", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&stateDir, "state-dir", daemon.DefaultStateDir(), "Daemon state directory")
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: torrentpick watch [flags]\n\nAlias for running 'torrentpick' with no arguments to view and manage live daemon transfers.\n\nFlags:\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}

	c := daemon.NewClient(stateDir)
	health, err := c.Health()
	if err != nil {
		return emitErr(stdout, stderr, false, ExitRuntime,
			fmt.Sprintf("daemon not reachable at %s (start with 'torrentpick daemon')", c.SocketPath()))
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := tui.RunTransfers(ctx, c, health, stdin, stderr); err != nil {
		return emitErr(stdout, stderr, false, ExitRuntime, err.Error())
	}
	return ExitOK
}

func runJobAction(action string, args []string, stdout, stderr io.Writer) int {
	var (
		stateDir  string
		jsonOut   bool
		completed bool
		all       bool
	)
	fs := flag.NewFlagSet("torrentpick "+action, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&stateDir, "state-dir", daemon.DefaultStateDir(), "Daemon state directory (env: TORRENTPICK_STATE_DIR)")
	fs.BoolVar(&jsonOut, "json", false, "Emit structured JSON on stdout")
	if action == "remove" || action == "cancel" {
		fs.BoolVar(&completed, "completed", false, "Remove all completed jobs")
		fs.BoolVar(&all, "all", false, "Cancel and remove all jobs")
		fs.Usage = func() {
			fmt.Fprintf(stderr, "Usage: torrentpick remove [flags] <job-id | --completed | --all>\n\nRemoves one or more daemon jobs and prunes unreferenced cache.\nNote: Place flags before <job-id> (e.g. 'torrentpick remove --json job-1').\n\nFlags:\n")
			fs.PrintDefaults()
		}
	} else {
		fs.Usage = func() {
			fmt.Fprintf(stderr, "Usage: torrentpick %s [flags] <job-id>\n\nNote: Place flags before <job-id> (e.g. 'torrentpick %s --json job-1').\n\nFlags:\n", action, action)
			fs.PrintDefaults()
		}
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}

	c := daemon.NewClient(stateDir)
	if (action == "remove" || action == "cancel") && (completed || all) {
		stateFilter := "completed"
		if all {
			stateFilter = "all"
		}
		deleted, err := c.DeleteJobsByState(stateFilter)
		if err != nil {
			return emitErr(stdout, stderr, jsonOut, ExitRuntime, err.Error())
		}
		if jsonOut {
			return emitJSON(stdout, map[string]any{"deleted": deleted, "count": len(deleted)})
		}
		fmt.Fprintf(stdout, "Removed %d job(s).\n", len(deleted))
		return ExitOK
	}

	if fs.NArg() != 1 {
		return emitErr(stdout, stderr, jsonOut, ExitUsage, fmt.Sprintf("usage: torrentpick %s [flags] <job-id>", action))
	}
	id := fs.Arg(0)

	switch action {
	case "pause":
		st, err := c.PauseJob(id)
		if err != nil {
			return emitErr(stdout, stderr, jsonOut, ExitRuntime, err.Error())
		}
		if jsonOut {
			return emitJSON(stdout, st)
		}
		fmt.Fprintf(stdout, "Paused %s (%s)\n", st.ID, st.State)
	case "resume":
		st, err := c.ResumeJob(id)
		if err != nil {
			return emitErr(stdout, stderr, jsonOut, ExitRuntime, err.Error())
		}
		if jsonOut {
			return emitJSON(stdout, st)
		}
		fmt.Fprintf(stdout, "Resumed %s (%s)\n", st.ID, st.State)
	case "remove", "cancel":
		if err := c.DeleteJob(id); err != nil {
			return emitErr(stdout, stderr, jsonOut, ExitRuntime, err.Error())
		}
		if jsonOut {
			return emitJSON(stdout, map[string]any{"deleted": id})
		}
		fmt.Fprintf(stdout, "Removed %s\n", id)
	}
	return ExitOK
}

func waitForDaemonJob(ctx context.Context, c *daemon.Client, id string, cfg downloadFlags, stderr io.Writer) (*daemon.JobStatus, error) {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	var progressEnc *json.Encoder
	if cfg.ProgressJSON {
		progressEnc = json.NewEncoder(stderr)
	}

	for {
		st, err := c.GetJob(id)
		if err != nil {
			return nil, err
		}
		if progressEnc != nil {
			_ = progressEnc.Encode(index.ProgressEvent{
				Type:           "progress",
				Torrent:        st.ID,
				CompletedBytes: st.CompletedBytes,
				TotalBytes:     st.TotalBytes,
				Percent:        st.Percent,
				RateBytesPerS:  st.RateBytesPerS,
				ActivePeers:    st.ActivePeers,
			})
		} else if !cfg.JSONOutput {
			fmt.Fprintf(stderr, "\r  [%s] %5.1f%% | %s / %s | %s/s | peers: %d   ",
				st.State, st.Percent, index.FormatBytes(st.CompletedBytes), index.FormatBytes(st.TotalBytes),
				index.FormatBytes(int64(st.RateBytesPerS)), st.ActivePeers)
		}

		switch st.State {
		case daemon.JobCompleted, daemon.JobSeeding:
			if !cfg.JSONOutput && progressEnc == nil {
				fmt.Fprintf(stderr, "\n")
			}
			return st, nil
		case daemon.JobFailed:
			if !cfg.JSONOutput && progressEnc == nil {
				fmt.Fprintf(stderr, "\n")
			}
			return st, fmt.Errorf("daemon job %s failed: %s", st.ID, st.Error)
		case daemon.JobPaused:
			if !cfg.JSONOutput && progressEnc == nil {
				fmt.Fprintf(stderr, "\n")
			}
			return st, nil
		}

		select {
		case <-ctx.Done():
			return st, ctx.Err()
		case <-ticker.C:
		}
	}
}

func pickInteractiveFallback(ctx context.Context, entries []index.Entry, cfg downloadFlags, stdin io.Reader, stderr io.Writer) ([]index.Entry, error) {
	if !cfg.NoTUI && isTerminalReader(stdin) {
		return tui.RunStandalonePicker(ctx, entries, tui.PickerConfig{
			Query:        cfg.Query,
			OutDir:       cfg.OutDir,
			Flatten:      cfg.Flatten,
			SeedTime:     cfg.SeedTime,
			SeedRatio:    cfg.SeedRatio,
			SkipExisting: cfg.SkipExisting,
		}, stdin, stderr)
	}
	return pickLineMode(entries, cfg.Query, stdin, stderr)
}

func isTerminalReader(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	fd := f.Fd()
	return isatty.IsTerminal(fd) || isatty.IsCygwinTerminal(fd)
}

func pickLineMode(entries []index.Entry, initialQuery string, stdin io.Reader, stderr io.Writer) ([]index.Entry, error) {
	reader := bufio.NewReader(stdin)
	chosen := make(map[int]bool)
	query := initialQuery

	for {
		tokens := strings.Fields(strings.ToLower(strings.TrimSpace(query)))
		var matches []int
		for i, e := range entries {
			haystack := strings.ToLower(e.TorrentName + " " + e.Path)
			if len(tokens) == 0 || index.MatchTokens(haystack, tokens) {
				matches = append(matches, i)
			}
		}

		fmt.Fprintf(stderr, "\nMatches for %q: %d (selected: %d)\n", query, len(matches), len(chosen))
		limit := min(len(matches), 30)
		for pos := 0; pos < limit; pos++ {
			idx := matches[pos]
			e := entries[idx]
			mark := " "
			if chosen[idx] {
				mark = "x"
			}
			fmt.Fprintf(stderr, " [%s] %2d) %9s  [%s] %s\n", mark, pos+1, e.SizeLabel, e.TorrentName, e.Path)
		}
		if len(matches) > limit {
			fmt.Fprintf(stderr, " ... and %d more (refine search with /<text>)\n", len(matches)-limit)
		}

		fmt.Fprintf(stderr, "Command (/search, numbers like 1,3-5 to toggle, 'go' to download, 'q' to quit): ")
		line, err := reader.ReadString('\n')
		if err != nil && line == "" {
			return nil, tui.ErrCancelled
		}
		cmd := strings.TrimSpace(line)
		switch {
		case cmd == "q" || cmd == "quit":
			return nil, tui.ErrCancelled
		case cmd == "go" || cmd == "done" || cmd == "":
			if len(chosen) == 0 && cmd == "" {
				continue
			}
			var out []index.Entry
			for i := range entries {
				if chosen[i] {
					out = append(out, entries[i])
				}
			}
			return out, nil
		case strings.HasPrefix(cmd, "/"):
			query = strings.TrimPrefix(cmd, "/")
		default:
			nums, err := index.ParseSelectionList(cmd, limit)
			if err != nil {
				fmt.Fprintf(stderr, "Invalid input: %v\n", err)
				continue
			}
			for _, n := range nums {
				idx := matches[n-1]
				if chosen[idx] {
					delete(chosen, idx)
				} else {
					chosen[idx] = true
				}
			}
		}
	}
}

func validateDownloadFlags(cfg downloadFlags) error {
	if cfg.MaxFiles < 0 {
		return fmt.Errorf("--max-files must be >= 0")
	}
	if cfg.MaxBytesGB < 0 {
		return fmt.Errorf("--max-bytes-gb must be >= 0")
	}
	if cfg.SeedRatio < 0 {
		return fmt.Errorf("--seed-ratio must be >= 0")
	}
	if cfg.SeedTime < 0 {
		return fmt.Errorf("--seed-time must be >= 0")
	}
	if cfg.MaxConns < 0 {
		return fmt.Errorf("--max-conns must be >= 0")
	}
	if cfg.ListenPort < 0 || cfg.ListenPort > 65535 {
		return fmt.Errorf("--port must be between 0 and 65535")
	}
	return nil
}

func resolveForegroundSeeding(cfg downloadFlags, seedRatioSet, seedTimeSet bool) (float64, int) {
	if cfg.NoUpload {
		return 0, 0
	}
	ratio := cfg.SeedRatio
	minutes := cfg.SeedTime
	if !seedRatioSet {
		ratio = 0
	}
	if !seedTimeSet {
		minutes = 0
	}
	return ratio, minutes
}

func resolveSeedingFlags(cfg *downloadFlags, seedRatioSet, seedTimeSet bool) {
	if cfg.NoUpload {
		cfg.SeedRatio = 0
		cfg.SeedTime = 0
		return
	}
	// Standalone foreground transfers exit immediately once saved unless the user
	// explicitly asks to seed with --seed-ratio or --seed-time.
	if cfg.Standalone {
		if !seedRatioSet {
			cfg.SeedRatio = 0
		}
		if !seedTimeSet {
			cfg.SeedTime = 0
		}
		return
	}
	// In daemon mode:
	// - neither flag passed -> healthy defaults (2.0x ratio OR 72h, whichever comes first).
	// - explicit --seed-ratio 0 (without --seed-time) -> disable seeding.
	// - explicit --seed-time 0 (without --seed-ratio) -> disable seeding.
	// - explicit --seed-time N > 0 (without --seed-ratio) -> seed for N minutes only.
	if seedRatioSet && !seedTimeSet && cfg.SeedRatio <= 0 {
		cfg.SeedTime = 0
	} else if seedTimeSet && !seedRatioSet {
		cfg.SeedRatio = 0
	}
}

func emitJSON(stdout io.Writer, v any) int {
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return ExitRuntime
	}
	return ExitOK
}

func emitErr(stdout, stderr io.Writer, jsonOut bool, code int, msg string) int {
	if jsonOut {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(index.ErrorResult{Error: msg, Code: code})
	} else {
		fmt.Fprintf(stderr, "error: %s\n", msg)
	}
	return code
}
