package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wjkoh/torrentpick/internal/daemon"
	"github.com/wjkoh/torrentpick/internal/index"
	"github.com/wjkoh/torrentpick/internal/testutil"
)

func runCLI(args []string, stdin string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	code := Run(args, "v0.3.1-test", strings.NewReader(stdin), &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func startInProcessDaemon(t *testing.T) (string, func()) {
	t.Helper()
	stateDir := filepath.Join(t.TempDir(), "state")
	d, err := daemon.New(daemon.Config{StateDir: stateDir, MaxConns: 20, LogLevel: "warn"})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Start(ctx) }()

	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := daemon.Probe(stateDir); err == nil {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("daemon did not become healthy")
		}
		time.Sleep(25 * time.Millisecond)
	}
	return stateDir, func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Errorf("daemon did not stop within 5s")
		}
	}
}

func TestResolveSeedingFlagsMatrix(t *testing.T) {
	// Daemon defaults: 2.0x / 72h when neither flag is set.
	cfg := downloadFlags{SeedRatio: daemon.DefaultSeedRatio, SeedTime: daemon.DefaultSeedTime}
	resolveSeedingFlags(&cfg, false, false)
	if cfg.SeedRatio != daemon.DefaultSeedRatio || cfg.SeedTime != daemon.DefaultSeedTime {
		t.Fatalf("daemon default = (%.1f, %d)", cfg.SeedRatio, cfg.SeedTime)
	}

	// Daemon explicit --seed-ratio 0 disables seeding completely.
	cfg = downloadFlags{SeedRatio: 0, SeedTime: daemon.DefaultSeedTime}
	resolveSeedingFlags(&cfg, true, false)
	if cfg.SeedRatio != 0 || cfg.SeedTime != 0 {
		t.Fatalf("daemon --seed-ratio 0 = (%.1f, %d)", cfg.SeedRatio, cfg.SeedTime)
	}

	// Daemon explicit --seed-time 15 clears default ratio.
	cfg = downloadFlags{SeedRatio: daemon.DefaultSeedRatio, SeedTime: 15}
	resolveSeedingFlags(&cfg, false, true)
	if cfg.SeedRatio != 0 || cfg.SeedTime != 15 {
		t.Fatalf("daemon --seed-time 15 = (%.1f, %d)", cfg.SeedRatio, cfg.SeedTime)
	}

	// Standalone without explicit flags disables seeding.
	cfg = downloadFlags{Standalone: true, SeedRatio: daemon.DefaultSeedRatio, SeedTime: daemon.DefaultSeedTime}
	resolveSeedingFlags(&cfg, false, false)
	if cfg.SeedRatio != 0 || cfg.SeedTime != 0 {
		t.Fatalf("standalone default = (%.1f, %d)", cfg.SeedRatio, cfg.SeedTime)
	}

	// Foreground fallback without daemon must NOT inherit 2.0x / 72h defaults.
	cfg = downloadFlags{SeedRatio: daemon.DefaultSeedRatio, SeedTime: daemon.DefaultSeedTime}
	resolveSeedingFlags(&cfg, false, false)
	r, m := resolveForegroundSeeding(cfg, false, false)
	if r != 0 || m != 0 {
		t.Fatalf("foreground fallback default = (%.1f, %d), want (0, 0)", r, m)
	}
	// Explicit --seed-ratio in foreground fallback is honored.
	cfg = downloadFlags{SeedRatio: 1.5, SeedTime: daemon.DefaultSeedTime}
	r, m = resolveForegroundSeeding(cfg, true, false)
	if r != 1.5 || m != 0 {
		t.Fatalf("foreground explicit ratio = (%.1f, %d), want (1.5, 0)", r, m)
	}
	// --no-upload forces 0, 0 everywhere.
	cfg = downloadFlags{NoUpload: true, SeedRatio: 2.0, SeedTime: 60}
	resolveSeedingFlags(&cfg, true, true)
	r, m = resolveForegroundSeeding(cfg, true, true)
	if cfg.SeedRatio != 0 || cfg.SeedTime != 0 || r != 0 || m != 0 {
		t.Fatalf("--no-upload did not clear seeding")
	}
}

func TestCLIRootHelpVersionAndErrors(t *testing.T) {
	code, _, stderr := runCLI(nil, "")
	if code != ExitUsage || !strings.Contains(stderr, "No daemon running yet.") || !strings.Contains(stderr, "torrentpick -o ./out ~/Downloads/*.torrent") {
		t.Fatalf("bare invocation missing first-run guidance: code=%d stderr=%s", code, stderr)
	}

	code, stdout, stderr := runCLI([]string{"--help"}, "")
	if code != ExitOK || !strings.Contains(stdout, "selective multi-torrent downloader") {
		t.Fatalf("help failed: code=%d stdout=%s stderr=%s", code, stdout, stderr)
	}

	code, stdout, _ = runCLI([]string{"version", "--json"}, "")
	if code != ExitOK || !strings.Contains(stdout, "v0.3.1-test") {
		t.Fatalf("version --json failed: code=%d stdout=%s", code, stdout)
	}

	code, stdout, _ = runCLI([]string{"version"}, "")
	if code != ExitOK || !strings.Contains(stdout, "torrentpick v0.3.1-test") {
		t.Fatalf("version failed: code=%d stdout=%s", code, stdout)
	}

	code, _, stderr = runCLI([]string{"nonexistent.torrent"}, "")
	if code != ExitRuntime || !strings.Contains(stderr, "nonexistent.torrent") {
		t.Fatalf("missing torrent path failed: code=%d stderr=%s", code, stderr)
	}

	code, _, _ = runCLI([]string{"--bogus-flag"}, "")
	if code != ExitUsage {
		t.Fatalf("unknown flag expected ExitUsage, got %d", code)
	}

	// Verify agent-friendly --help metadata across root and subcommands.
	code, stdout, _ = runCLI([]string{"--help"}, "")
	if code != ExitOK || !strings.Contains(stdout, "TORRENTPICK_STATE_DIR") || !strings.Contains(stdout, "before positional arguments") {
		t.Fatalf("root help missing env or flag-order guidance: %s", stdout)
	}
	code, _, stderr = runCLI([]string{"list", "--help"}, "")
	if code != ExitOK || !strings.Contains(stderr, "JSON Output:") || !strings.Contains(stderr, "Examples:") {
		t.Fatalf("list --help missing schema or examples: %s", stderr)
	}
	code, _, stderr = runCLI([]string{"download", "--help"}, "")
	if code != ExitOK || !strings.Contains(stderr, "Daemon behavior:") || !strings.Contains(stderr, "Examples:") || strings.Contains(stderr, "-no-tui") {
		t.Fatalf("download --help missing daemon behavior/examples or leaked -no-tui: %s", stderr)
	}
	code, _, stderr = runCLI([]string{"pick", "--help"}, "")
	if code != ExitOK || !strings.Contains(stderr, "-no-tui") {
		t.Fatalf("pick --help should retain -no-tui: %s", stderr)
	}
}

func TestCLIListAndDownloadValidation(t *testing.T) {
	swarm := testutil.NewLocalSwarm(t)
	defer swarm.Close()

	// list --json, --ndjson, plain text, limit, sort.
	code, stdout, _ := runCLI([]string{"list", "--json", "--sort", "size-desc", "--limit", "2", swarm.TorrentDir}, "")
	if code != ExitOK {
		t.Fatalf("list --json failed: code=%d", code)
	}
	var lr index.ListResult
	if err := json.Unmarshal([]byte(stdout), &lr); err != nil {
		t.Fatalf("unmarshal ListResult: %v", err)
	}
	if lr.Returned != 2 || lr.TotalIndexed != 4 {
		t.Fatalf("unexpected ListResult: %+v", lr)
	}

	code, stdout, _ = runCLI([]string{"list", "--ndjson", "-q", "climate", swarm.TorrentDir}, "")
	if code != ExitOK || !strings.Contains(stdout, "climate_2026.csv") {
		t.Fatalf("list --ndjson failed: code=%d stdout=%s", code, stdout)
	}

	code, stdout, stderr := runCLI([]string{"list", swarm.TorrentDir}, "")
	if code != ExitOK || !strings.Contains(stdout, "climate_2026.csv") || !strings.Contains(stderr, "Shown 4") {
		t.Fatalf("list text failed: code=%d stdout=%s stderr=%s", code, stdout, stderr)
	}

	// Negative flag validations return ExitUsage.
	for _, args := range [][]string{
		{"list", "--limit", "-1", swarm.TorrentDir},
		{"download", "--max-files", "-1", swarm.TorrentDir},
		{"download", "--max-bytes-gb", "-1", swarm.TorrentDir},
		{"download", "--seed-ratio", "-1", swarm.TorrentDir},
		{"download", "--seed-time", "-1", swarm.TorrentDir},
		{"download", "--max-conns", "-1", swarm.TorrentDir},
		{"download", "--port", "70000", swarm.TorrentDir},
		{"daemon", "--port", "70000"},
		{"daemon", "--max-conns", "-1"},
	} {
		code, _, _ = runCLI(args, "")
		if code != ExitUsage {
			t.Errorf("args %v: got exit %d, want %d", args, code, ExitUsage)
		}
	}

	// Empty ListResult JSON piped into download --from-stdin must return ExitOK with 0 files (not parse error).
	code, emptyJSON, _ := runCLI([]string{"list", "--json", "-q", "does_not_exist_xyz", swarm.TorrentDir}, "")
	if code != ExitOK {
		t.Fatalf("empty list --json failed: code=%d", code)
	}
	code, stdout, _ = runCLI([]string{"download", "--from-stdin", "--json", "--dry-run"}, emptyJSON)
	if code != ExitOK {
		t.Fatalf("download --from-stdin on empty ListResult failed: code=%d stdout=%s", code, stdout)
	}

	// --max-files and --max-bytes-gb safety caps return ExitGuard.
	code, _, _ = runCLI([]string{"download", "--match", "a", "--max-files", "1", "--dry-run", swarm.TorrentDir}, "")
	if code != ExitGuard {
		t.Fatalf("expected ExitGuard for --max-files, got %d", code)
	}
	code, _, _ = runCLI([]string{"download", "--match", "climate", "--max-bytes-gb", "0.000001", "--dry-run", swarm.TorrentDir}, "")
	if code != ExitGuard {
		t.Fatalf("expected ExitGuard for --max-bytes-gb, got %d", code)
	}
}

func TestCLIForegroundFallbackDoesNotHangSeeding(t *testing.T) {
	swarm := testutil.NewLocalSwarm(t)
	defer swarm.Close()

	// Point --state-dir to an empty dir (no running daemon) and omit --standalone.
	// Foreground fallback MUST finish immediately after saving instead of blocking 72h seeding!
	stateDir := filepath.Join(t.TempDir(), "no-daemon")
	outDir := filepath.Join(t.TempDir(), "fg-out")

	done := make(chan int, 1)
	go func() {
		code, _, _ := runCLI([]string{
			"download",
			"--state-dir", stateDir,
			"--match", "license_cc_by",
			"-o", outDir,
			"--json",
			swarm.BundleBPath,
		}, "")
		done <- code
	}()

	select {
	case code := <-done:
		if code != ExitOK {
			t.Fatalf("foreground fallback download failed with code %d", code)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("foreground fallback download hung (likely entered 72h daemon seeding loop!)")
	}

	dst := filepath.Join(outDir, "license_cc_by.txt")
	if got := testutil.FileSHA256(t, dst); got != swarm.ExpectedSHA["license_cc_by.txt"] {
		t.Fatalf("downloaded file SHA-256 mismatch")
	}
}

func TestCLIDaemonLifecycleCommandsInProcess(t *testing.T) {
	swarm := testutil.NewLocalSwarm(t)
	defer swarm.Close()

	// Status against unreachable daemon returns ExitRuntime.
	code, _, _ := runCLI([]string{"status", "--state-dir", filepath.Join(t.TempDir(), "missing")}, "")
	if code != ExitRuntime {
		t.Fatalf("expected ExitRuntime for unreachable daemon, got %d", code)
	}

	stateDir, stop := startInProcessDaemon(t)
	defer stop()

	// Empty status table.
	code, stdout, _ := runCLI([]string{"status", "--state-dir", stateDir}, "")
	if code != ExitOK || !strings.Contains(stdout, "No jobs queued") {
		t.Fatalf("empty status failed: code=%d stdout=%s", code, stdout)
	}

	// Submit non-wait download and verify hint text + JSON status + verbose status + debug status.
	outDir := filepath.Join(t.TempDir(), "out")
	code, _, stderr := runCLI([]string{
		"download",
		"--state-dir", stateDir,
		"--match", "license_cc_by",
		"--seed-ratio", "0",
		"-o", outDir,
		swarm.BundleBPath,
	}, "")
	if code != ExitOK || !strings.Contains(stderr, "Run 'torrentpick' or 'torrentpick status' to monitor.") {
		t.Fatalf("daemon submit failed: code=%d stderr=%s", code, stderr)
	}

	// Submit second job with --wait --json.
	code, stdout, _ = runCLI([]string{
		"download",
		"--state-dir", stateDir,
		"--match", "climate_2026",
		"--seed-ratio", "0",
		"--wait",
		"--json",
		"-o", outDir,
		swarm.BundleAPath,
	}, "")
	if code != ExitOK {
		t.Fatalf("daemon --wait --json failed: code=%d stdout=%s", code, stdout)
	}
	var job daemon.JobStatus
	if err := json.Unmarshal([]byte(stdout), &job); err != nil {
		t.Fatalf("unmarshal waited job: %v", err)
	}
	if job.State != daemon.JobCompleted {
		t.Fatalf("expected JobCompleted, got %s", job.State)
	}

	// status -v, status --json, status --debug.
	code, stdout, _ = runCLI([]string{"status", "--state-dir", stateDir, "-v"}, "")
	if code != ExitOK || !strings.Contains(stdout, "[torrent]") {
		t.Fatalf("status -v failed: code=%d stdout=%s", code, stdout)
	}
	code, stdout, _ = runCLI([]string{"status", "--state-dir", stateDir, "--json"}, "")
	if code != ExitOK || !strings.Contains(stdout, `"daemon"`) {
		t.Fatalf("status --json failed: code=%d stdout=%s", code, stdout)
	}
	code, stdout, _ = runCLI([]string{"status", "--state-dir", stateDir, "--debug"}, "")
	if code != ExitOK || !strings.Contains(stdout, "Torrents:") {
		t.Fatalf("status --debug failed: code=%d stdout=%s", code, stdout)
	}

	// pause, resume, remove --completed, remove missing arg.
	code, _, _ = runCLI([]string{"pause", "--state-dir", stateDir}, "")
	if code != ExitUsage {
		t.Fatalf("expected ExitUsage for pause without job ID, got %d", code)
	}
	code, _, _ = runCLI([]string{"pause", "--state-dir", stateDir, "--json", job.ID}, "")
	if code != ExitOK {
		t.Fatalf("pause --json failed: code=%d", code)
	}
	code, _, _ = runCLI([]string{"resume", "--state-dir", stateDir, job.ID}, "")
	if code != ExitOK {
		t.Fatalf("resume failed: code=%d", code)
	}
	code, stdout, _ = runCLI([]string{"remove", "--state-dir", stateDir, "--completed", "--json"}, "")
	if code != ExitOK || !strings.Contains(stdout, `"deleted"`) {
		t.Fatalf("remove --completed --json failed: code=%d stdout=%s", code, stdout)
	}

	// daemon --stop --json stops daemon cleanly.
	code, stdout, _ = runCLI([]string{"daemon", "--state-dir", stateDir, "--stop", "--json"}, "")
	if code != ExitOK || !strings.Contains(stdout, `"stopped"`) {
		t.Fatalf("daemon --stop --json failed: code=%d stdout=%s", code, stdout)
	}
}

func TestCLIPickLineModeInteractive(t *testing.T) {
	swarm := testutil.NewLocalSwarm(t)
	defer swarm.Close()

	// Test search, bad input recovery, toggle, and 'go' without trailing newline in dry-run mode.
	outDir := filepath.Join(t.TempDir(), "line-out")
	code, stdout, stderr := runCLI([]string{
		"pick",
		"--no-tui",
		"--standalone",
		"--dry-run",
		"--json",
		"-o", outDir,
		swarm.BundleAPath,
	}, "/climate\nbogus\n1\ngo")
	if code != ExitOK {
		t.Fatalf("pick --no-tui failed: code=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	if !strings.Contains(stderr, "Invalid input") {
		t.Errorf("expected invalid input warning in stderr: %s", stderr)
	}
	var res index.DownloadResult
	if err := json.Unmarshal([]byte(stdout), &res); err != nil {
		t.Fatalf("unmarshal dry-run result: %v", err)
	}
	if res.SelectedCount != 1 {
		t.Fatalf("expected 1 selected entry, got %d", res.SelectedCount)
	}

	// Cancel with 'q' prints Cancelled and returns ExitOK.
	code, _, stderr = runCLI([]string{
		"pick",
		"--no-tui",
		"--standalone",
		"--dry-run",
		swarm.BundleAPath,
	}, "q\n")
	if code != ExitOK || !strings.Contains(stderr, "Cancelled.") {
		t.Fatalf("expected ExitOK + Cancelled on 'q', got code=%d stderr=%s", code, stderr)
	}

	// Ensure unused os import is exercised via temp file stat check.
	if _, err := os.Stat(swarm.BundleAPath); err != nil {
		t.Fatal(err)
	}
}
