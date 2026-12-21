package daemon_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wjkoh/torrentpick/internal/daemon"
	"github.com/wjkoh/torrentpick/internal/index"
	"github.com/wjkoh/torrentpick/internal/testutil"
)

func startTestDaemon(t *testing.T, stateDir string) (*daemon.Daemon, *daemon.Client, func()) {
	t.Helper()
	d, err := daemon.New(daemon.Config{
		StateDir: stateDir,
		MaxConns: 20,
		LogLevel: "info",
	})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- d.Start(ctx)
	}()

	c := daemon.NewClient(stateDir)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := c.Health(); err == nil {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("daemon did not become healthy at %s", c.SocketPath())
		}
		time.Sleep(25 * time.Millisecond)
	}

	stop := func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("daemon.Start returned error: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("daemon did not stop cleanly within 5s")
		}
	}
	return d, c, stop
}

func waitJobState(t *testing.T, c *daemon.Client, id string, want daemon.JobState, timeout time.Duration) *daemon.JobStatus {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		j, err := c.GetJob(id)
		if err != nil {
			t.Fatalf("GetJob(%s): %v", id, err)
		}
		if j.State == want {
			return j
		}
		if j.State == daemon.JobFailed && want != daemon.JobFailed {
			t.Fatalf("job %s failed unexpectedly: %s", id, j.Error)
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for job %s state=%s (current=%s %.1f%%)", id, want, j.State, j.Percent)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestDaemonLifecycleTelemetryCachePruningAndRestart(t *testing.T) {
	swarm := testutil.NewLocalSwarm(t)
	defer swarm.Close()

	stateDir := filepath.Join(t.TempDir(), "state")
	outDir := filepath.Join(t.TempDir(), "downloads")

	_, client, stop := startTestDaemon(t, stateDir)

	health, err := client.Health()
	if err != nil {
		stop()
		t.Fatalf("Health: %v", err)
	}
	if health.Status != "ok" || health.FDLimit == 0 || health.LogPath == "" {
		stop()
		t.Fatalf("unexpected health: %+v", health)
	}

	torrents, err := index.CollectTorrents([]string{swarm.TorrentDir})
	if err != nil {
		stop()
		t.Fatal(err)
	}
	entries, err := index.IndexTorrents(torrents)
	if err != nil {
		stop()
		t.Fatal(err)
	}
	picked, err := index.FilterEntries(entries, "climate", "")
	if err != nil || len(picked) != 1 {
		stop()
		t.Fatalf("filter climate: len=%d err=%v", len(picked), err)
	}

	// Submit job-1 and verify completion + SHA-256 + per-file telemetry.
	job1, err := client.SubmitJob(daemon.SubmitJobRequest{
		OutDir:       outDir,
		Flatten:      false,
		SkipExisting: true,
		Groups:       index.GroupSelected(picked),
	})
	if err != nil {
		stop()
		t.Fatalf("SubmitJob: %v", err)
	}
	done1 := waitJobState(t, client, job1.ID, daemon.JobCompleted, 30*time.Second)

	dst := filepath.Join(outDir, "datasets", "climate_2026.csv")
	if got := testutil.FileSHA256(t, dst); got != swarm.ExpectedSHA["datasets/climate_2026.csv"] {
		stop()
		t.Fatalf("climate_2026.csv SHA-256 mismatch")
	}
	if len(done1.Torrents) != 1 || len(done1.Torrents[0].Files) != 1 || !done1.Torrents[0].Files[0].Saved {
		stop()
		t.Fatalf("expected detailed saved file telemetry, got %+v", done1.Torrents)
	}

	// Verify automatic cache pruning removed the cached ArchiveA directory once job-1 completed.
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(stateDir, "cache", "ArchiveA")); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			stop()
			t.Fatalf("expected completed torrent cache dir ArchiveA to be pruned automatically")
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Verify GET /v1/debug works and returns torrent client dump.
	debugOut, err := client.DebugStatus()
	if err != nil || len(debugOut) == 0 {
		stop()
		t.Fatalf("DebugStatus failed: err=%v len=%d", err, len(debugOut))
	}

	// Submit a second job for the already-downloaded file -> must take fast skip path and complete immediately.
	job2, err := client.SubmitJob(daemon.SubmitJobRequest{
		OutDir:       outDir,
		Flatten:      false,
		SkipExisting: true,
		Groups:       index.GroupSelected(picked),
	})
	if err != nil {
		stop()
		t.Fatalf("SubmitJob skip fast-path: %v", err)
	}
	done2 := waitJobState(t, client, job2.ID, daemon.JobCompleted, 5*time.Second)
	if len(done2.Torrents) != 1 || len(done2.Torrents[0].Files) != 1 || !done2.Torrents[0].Files[0].Skipped {
		stop()
		t.Fatalf("expected fast-path skipped file, got %+v", done2.Torrents)
	}

	// Verify daemon.log captured structured events.
	logBytes, err := os.ReadFile(health.LogPath)
	if err != nil {
		stop()
		t.Fatalf("read daemon.log: %v", err)
	}
	logStr := string(logBytes)
	if !strings.Contains(logStr, "daemon_initialized") || !strings.Contains(logStr, "job_completed") {
		stop()
		t.Errorf("expected structured lifecycle events in daemon.log, got:\n%s", logStr)
	}

	// Test bulk delete of completed jobs.
	deleted, err := client.DeleteJobsByState("completed")
	if err != nil {
		stop()
		t.Fatalf("DeleteJobsByState: %v", err)
	}
	if len(deleted) != 2 {
		stop()
		t.Fatalf("expected 2 completed jobs deleted, got %v", deleted)
	}

	// Submit job-3 for ArchiveB, pause it, stop daemon, restart daemon, resume it, and verify completion.
	pickedB, err := index.FilterEntries(entries, "license_cc_by", "")
	if err != nil || len(pickedB) != 1 {
		stop()
		t.Fatal(err)
	}
	job3, err := client.SubmitJob(daemon.SubmitJobRequest{
		OutDir:       outDir,
		SkipExisting: true,
		Groups:       index.GroupSelected(pickedB),
	})
	if err != nil {
		stop()
		t.Fatal(err)
	}
	if _, err := client.PauseJob(job3.ID); err != nil {
		stop()
		t.Fatalf("PauseJob: %v", err)
	}
	stop()

	// Restart daemon on the same stateDir and verify job-3 persisted in jobs.json.
	_, client2, stop2 := startTestDaemon(t, stateDir)
	defer stop2()

	jobsAfterRestart, err := client2.ListJobs()
	if err != nil || len(jobsAfterRestart) != 1 {
		t.Fatalf("expected 1 persisted job after restart, got len=%d err=%v", len(jobsAfterRestart), err)
	}
	if jobsAfterRestart[0].ID != job3.ID {
		t.Fatalf("unexpected persisted job ID: %s", jobsAfterRestart[0].ID)
	}
	if jobsAfterRestart[0].State == daemon.JobPaused {
		if _, err := client2.ResumeJob(job3.ID); err != nil {
			t.Fatalf("ResumeJob after restart: %v", err)
		}
	}
	waitJobState(t, client2, job3.ID, daemon.JobCompleted, 30*time.Second)

	licDst := filepath.Join(outDir, "license_cc_by.txt")
	if got := testutil.FileSHA256(t, licDst); got != swarm.ExpectedSHA["license_cc_by.txt"] {
		t.Fatalf("license_cc_by.txt SHA-256 mismatch after daemon restart")
	}

	if err := client2.DeleteJob(job3.ID); err != nil {
		t.Fatalf("DeleteJob: %v", err)
	}
}

func TestDaemonSocketPathFallbackForDeepPath(t *testing.T) {
	deep := filepath.Join(t.TempDir(), strings.Repeat("nested-directory-segment-", 6))
	sock := daemon.SocketPath(deep)
	if len(sock) > 95 {
		t.Fatalf("expected fallback socket path <= 95 bytes, got len=%d (%s)", len(sock), sock)
	}
	if sock != daemon.SocketPath(deep) {
		t.Fatal("SocketPath must be deterministic")
	}
}

func TestDaemonSessionPersistenceAndJobFallback(t *testing.T) {
	swarm := testutil.NewLocalSwarm(t)
	defer swarm.Close()

	stateDir := filepath.Join(t.TempDir(), "state")
	outDir := filepath.Join(t.TempDir(), "out")

	_, client, stop := startTestDaemon(t, stateDir)

	// 1. Before any session is saved, submitting a job lets GET /v1/session derive its torrent path.
	entries, err := index.IndexTorrents([]string{swarm.BundleBPath})
	if err != nil {
		stop()
		t.Fatal(err)
	}
	job, err := client.SubmitJob(daemon.SubmitJobRequest{
		OutDir:       outDir,
		SkipExisting: true,
		Groups:       index.GroupSelected(entries),
	})
	if err != nil {
		stop()
		t.Fatal(err)
	}
	waitJobState(t, client, job.ID, daemon.JobCompleted, 20*time.Second)

	derived, err := client.GetSession()
	if err != nil {
		stop()
		t.Fatalf("GetSession (derived): %v", err)
	}
	if len(derived.Torrents) != 1 || derived.Torrents[0] != swarm.BundleBPath || derived.OutDir != outDir {
		stop()
		t.Fatalf("unexpected derived session: %+v", derived)
	}

	// 2. Saving an explicit session persists across daemon restarts.
	saved, err := client.SaveSession(daemon.Session{
		Torrents:     []string{swarm.BundleBPath, swarm.BundleAPath, swarm.BundleAPath},
		OutDir:       outDir,
		Flatten:      true,
		SeedTime:     5,
		SkipExisting: true,
	})
	if err != nil {
		stop()
		t.Fatalf("SaveSession: %v", err)
	}
	if len(saved.Torrents) != 2 || !saved.Flatten || saved.SeedTime != 5 {
		stop()
		t.Fatalf("unexpected saved session: %+v", saved)
	}
	stop()

	_, client2, stop2 := startTestDaemon(t, stateDir)
	defer stop2()

	reloaded, err := client2.GetSession()
	if err != nil {
		t.Fatalf("GetSession after restart: %v", err)
	}
	if len(reloaded.Torrents) != 2 || reloaded.Torrents[0] != swarm.BundleAPath || reloaded.Torrents[1] != swarm.BundleBPath || !reloaded.Flatten {
		t.Fatalf("unexpected reloaded session after restart: %+v", reloaded)
	}
}
