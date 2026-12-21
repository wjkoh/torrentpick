package cli_test

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wjkoh/torrentpick/internal/cli"
	"github.com/wjkoh/torrentpick/internal/daemon"
	"github.com/wjkoh/torrentpick/internal/index"
	"github.com/wjkoh/torrentpick/internal/testutil"
)

func buildTestBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "torrentpick")
	cmd := exec.Command("go", "build", "-ldflags", "-X main.version=v0.1.0-test", "-o", bin, "../../cmd/torrentpick")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("build torrentpick binary: %v\n%s", err, string(out))
	}
	return bin
}

func runBin(t *testing.T, bin, stateDir, stdinText string, args ...string) (exitCode int, stdout, stderr string) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Env = append(os.Environ(), "TORRENTPICK_STATE_DIR="+stateDir)
	if stdinText != "" {
		cmd.Stdin = strings.NewReader(stdinText)
	}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode(), outBuf.String(), errBuf.String()
		}
		t.Fatalf("exec %v: %v", args, err)
	}
	return 0, outBuf.String(), errBuf.String()
}

func TestE2EVersionAndHelp(t *testing.T) {
	bin := buildTestBinary(t)
	stateDir := t.TempDir()

	code, out, _ := runBin(t, bin, stateDir, "", "--version")
	if code != cli.ExitOK || strings.TrimSpace(out) != "torrentpick v0.1.0-test" {
		t.Fatalf("unexpected --version: code=%d out=%q", code, out)
	}

	code, out, _ = runBin(t, bin, stateDir, "", "version", "--json")
	if code != cli.ExitOK {
		t.Fatalf("version --json failed: code=%d", code)
	}
	var ver map[string]string
	if err := json.Unmarshal([]byte(out), &ver); err != nil || ver["version"] != "v0.1.0-test" {
		t.Fatalf("unexpected version JSON: %s", out)
	}

	code, _, _ = runBin(t, bin, stateDir, "")
	if code != cli.ExitUsage {
		t.Fatalf("expected ExitUsage with no args, got %d", code)
	}
}

func TestE2EListSortFilterAndGuardrails(t *testing.T) {
	swarm := testutil.NewLocalSwarm(t)
	defer swarm.Close()
	bin := buildTestBinary(t)
	stateDir := t.TempDir()

	// 1. list --json --sort size-desc
	code, out, errOut := runBin(t, bin, stateDir, "", "list", "--json", "--sort", "size-desc", swarm.TorrentDir)
	if code != cli.ExitOK {
		t.Fatalf("list --json failed code=%d stderr=%s", code, errOut)
	}
	var lr index.ListResult
	if err := json.Unmarshal([]byte(out), &lr); err != nil {
		t.Fatalf("unmarshal list JSON: %v", err)
	}
	if lr.TotalIndexed != 4 || lr.Returned != 4 {
		t.Fatalf("expected 4 indexed/returned entries, got %+v", lr)
	}
	if lr.Entries[0].SizeBytes < lr.Entries[1].SizeBytes {
		t.Errorf("expected size-desc sorting, got %d before %d", lr.Entries[0].SizeBytes, lr.Entries[1].SizeBytes)
	}

	// 2. list --ndjson with multi-word AND + !exclude
	code, ndOut, errOut := runBin(t, bin, stateDir, "", "list", "--ndjson", "-q", "datasets !ocean", swarm.TorrentDir)
	if code != cli.ExitOK {
		t.Fatalf("list --ndjson failed code=%d stderr=%s", code, errOut)
	}
	lines := strings.Split(strings.TrimSpace(ndOut), "\n")
	if len(lines) != 1 || !strings.Contains(lines[0], "climate_2026.csv") {
		t.Fatalf("expected 1 NDJSON line for climate_2026.csv, got: %s", ndOut)
	}

	// 3. Safety guardrail exit code 3 (--max-files)
	code, guardOut, _ := runBin(t, bin, stateDir, "", "download", "--json", "--max-files", "1", "--match", "datasets", swarm.TorrentDir)
	if code != cli.ExitGuard {
		t.Fatalf("expected ExitGuard (3), got %d out=%s", code, guardOut)
	}
	var er index.ErrorResult
	if err := json.Unmarshal([]byte(guardOut), &er); err != nil || er.Code != cli.ExitGuard {
		t.Fatalf("expected structured ErrorResult code=3, got: %s", guardOut)
	}

	// 4. Dry-run JSON preview
	outDir := filepath.Join(t.TempDir(), "dry-out")
	code, dryOut, errOut := runBin(t, bin, stateDir, "", "download", "--dry-run", "--json", "-o", outDir, "--select", "0:1,1:1", swarm.TorrentDir)
	if code != cli.ExitOK {
		t.Fatalf("dry-run failed code=%d stderr=%s", code, errOut)
	}
	var dr index.DownloadResult
	if err := json.Unmarshal([]byte(dryOut), &dr); err != nil || !dr.DryRun || dr.SelectedCount != 2 {
		t.Fatalf("unexpected dry-run JSON: %s", dryOut)
	}
	if _, err := os.Stat(outDir); !os.IsNotExist(err) {
		t.Fatal("dry-run must not create output directory")
	}
}

func TestE2EAgentPipelineStdinAndFallbackLinePicker(t *testing.T) {
	swarm := testutil.NewLocalSwarm(t)
	defer swarm.Close()
	bin := buildTestBinary(t)
	stateDir := t.TempDir()

	// Pipe list --ndjson -> download --from-stdin --json --standalone
	code, ndOut, errOut := runBin(t, bin, stateDir, "", "list", "--ndjson", "-q", "climate", swarm.TorrentDir)
	if code != cli.ExitOK {
		t.Fatalf("list --ndjson failed: %s", errOut)
	}

	outDir := filepath.Join(t.TempDir(), "pipe-out")
	code, dlOut, dlErr := runBin(t, bin, stateDir, ndOut, "download", "--from-stdin", "--standalone", "--json", "-o", outDir)
	if code != cli.ExitOK {
		t.Fatalf("download --from-stdin failed code=%d out=%s err=%s", code, dlOut, dlErr)
	}
	var dr index.DownloadResult
	if err := json.Unmarshal([]byte(dlOut), &dr); err != nil || dr.SelectedCount != 1 {
		t.Fatalf("unexpected download JSON: %s", dlOut)
	}
	gotPath := filepath.Join(outDir, "datasets", "climate_2026.csv")
	if got := testutil.FileSHA256(t, gotPath); got != swarm.ExpectedSHA["datasets/climate_2026.csv"] {
		t.Fatalf("climate_2026.csv SHA-256 mismatch")
	}
	testutil.AssertNoTempCache(t, outDir)

	// Test --no-tui line picker interactive flow via stdin script ("/readme", "1", "go").
	lineOut := filepath.Join(t.TempDir(), "line-out")
	code, _, errOut = runBin(t, bin, stateDir, "/readme\n1\ngo\n", "pick", "--no-tui", "--standalone", "--flatten", "-o", lineOut, swarm.TorrentDir)
	if code != cli.ExitOK {
		t.Fatalf("pick --no-tui failed code=%d stderr=%s", code, errOut)
	}
	if got := testutil.FileSHA256(t, filepath.Join(lineOut, "readme.txt")); got != swarm.ExpectedSHA["docs/readme.txt"] {
		t.Fatalf("readme.txt SHA-256 mismatch from line picker")
	}
}

func TestE2EDaemonSubcommands(t *testing.T) {
	swarm := testutil.NewLocalSwarm(t)
	defer swarm.Close()
	bin := buildTestBinary(t)
	stateDir := filepath.Join(t.TempDir(), "daemon-state")
	outDir := filepath.Join(t.TempDir(), "daemon-out")

	// Start daemon process in background.
	daemonCmd := exec.Command(bin, "daemon", "--state-dir", stateDir, "--log-level", "info")
	daemonCmd.Env = append(os.Environ(), "TORRENTPICK_STATE_DIR="+stateDir)
	if err := daemonCmd.Start(); err != nil {
		t.Fatalf("start daemon subprocess: %v", err)
	}
	defer func() {
		_, _, _ = runBin(t, bin, stateDir, "", "daemon", "--stop", "--state-dir", stateDir)
		_ = daemonCmd.Wait()
	}()

	// Wait for status --json to report healthy daemon.
	deadline := time.Now().Add(5 * time.Second)
	for {
		code, _, _ := runBin(t, bin, stateDir, "", "status", "--json", "--state-dir", stateDir)
		if code == cli.ExitOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("daemon subprocess did not become reachable")
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Submit job with --wait --json (auto-handoffs to running daemon with default 2.0x/72h seeding).
	// --wait returns as soon as the file is verified and saved (entering 'seeding' state).
	code, jobOut, errOut := runBin(t, bin, stateDir, "",
		"download", "--json", "--wait", "--state-dir", stateDir,
		"-o", outDir, "--select", "1:1", swarm.TorrentDir)
	if code != cli.ExitOK {
		t.Fatalf("daemon download --wait failed code=%d out=%s err=%s", code, jobOut, errOut)
	}
	var job daemon.JobStatus
	if err := json.Unmarshal([]byte(jobOut), &job); err != nil || (job.State != daemon.JobSeeding && job.State != daemon.JobCompleted) {
		t.Fatalf("expected seeding or completed daemon job JSON, got: %s", jobOut)
	}
	if job.SeedRatio != daemon.DefaultSeedRatio || job.SeedTime != daemon.DefaultSeedTime {
		t.Fatalf("expected healthy default seed targets (2.0x / 4320m), got ratio=%v time=%v", job.SeedRatio, job.SeedTime)
	}
	if got := testutil.FileSHA256(t, filepath.Join(outDir, "license_cc_by.txt")); got != swarm.ExpectedSHA["license_cc_by.txt"] {
		t.Fatalf("daemon downloaded license_cc_by.txt SHA-256 mismatch")
	}

	// Submit a second job with --seed-ratio 0 so it finishes immediately to 'completed'.
	code, job2Out, errOut := runBin(t, bin, stateDir, "",
		"download", "--json", "--wait", "--seed-ratio", "0", "--state-dir", stateDir,
		"-o", outDir, "--select", "0:1", swarm.TorrentDir)
	if code != cli.ExitOK {
		t.Fatalf("daemon download --seed-ratio 0 failed code=%d out=%s err=%s", code, job2Out, errOut)
	}
	var job2 daemon.JobStatus
	if err := json.Unmarshal([]byte(job2Out), &job2); err != nil || job2.State != daemon.JobCompleted {
		t.Fatalf("expected completed daemon job with --seed-ratio 0, got: %s", job2Out)
	}

	// Verify status -v and status --debug work.
	code, verbOut, errOut := runBin(t, bin, stateDir, "", "status", "-v", "--state-dir", stateDir)
	if code != cli.ExitOK || !strings.Contains(verbOut, "license_cc_by.txt") {
		t.Fatalf("status -v failed code=%d out=%s err=%s", code, verbOut, errOut)
	}
	code, dbgOut, errOut := runBin(t, bin, stateDir, "", "status", "--debug", "--state-dir", stateDir)
	if code != cli.ExitOK || len(dbgOut) == 0 {
		t.Fatalf("status --debug failed code=%d err=%s", code, errOut)
	}

	// Remove completed jobs via `remove --completed --json`.
	code, rmOut, errOut := runBin(t, bin, stateDir, "", "remove", "--completed", "--json", "--state-dir", stateDir)
	if code != cli.ExitOK || !strings.Contains(rmOut, job2.ID) {
		t.Fatalf("remove --completed failed code=%d out=%s err=%s", code, rmOut, errOut)
	}

	// Stop daemon via `daemon --stop --json`.
	code, stopOut, errOut := runBin(t, bin, stateDir, "", "daemon", "--stop", "--json", "--state-dir", stateDir)
	if code != cli.ExitOK || !strings.Contains(stopOut, `"stopped"`) {
		t.Fatalf("daemon --stop failed code=%d out=%s err=%s", code, stopOut, errOut)
	}
	_ = daemonCmd.Wait()
}
