package daemon_test

import (
	"context"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"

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

func TestDaemonSeedingUntilRatioReachedAndPrunesCache(t *testing.T) {
	swarm := testutil.NewLocalSwarm(t)
	defer swarm.Close()

	stateDir := filepath.Join(t.TempDir(), "state")
	outDir := filepath.Join(t.TempDir(), "downloads")
	d, client, stop := startTestDaemon(t, stateDir)
	defer stop()

	entries, err := index.IndexTorrents([]string{swarm.BundleBPath})
	if err != nil {
		t.Fatal(err)
	}

	// Submit with SeedRatio=1.0 and SeedTime=5 -> should save file immediately and enter JobSeeding.
	job, err := client.SubmitJob(daemon.SubmitJobRequest{
		OutDir:       outDir,
		SeedRatio:    1.0,
		SeedTime:     5,
		SkipExisting: true,
		Groups:       index.GroupSelected(entries),
	})
	if err != nil {
		t.Fatalf("SubmitJob: %v", err)
	}
	seedingJob := waitJobState(t, client, job.ID, daemon.JobSeeding, 20*time.Second)
	if seedingJob.SeedRatio != 1.0 {
		t.Fatalf("expected SeedRatio=1.0, got %v", seedingJob.SeedRatio)
	}
	// Verify the downloaded file is ALREADY verified and saved on disk while seeding!
	dst := filepath.Join(outDir, "license_cc_by.txt")
	if got := testutil.FileSHA256(t, dst); got != swarm.ExpectedSHA["license_cc_by.txt"] {
		t.Fatalf("license_cc_by.txt not saved properly before seeding")
	}

	// Start a second local BitTorrent leecher pointing directly at our daemon's listen port
	// so our daemon uploads 100% of the file and hits SeedRatio >= 1.0!
	mi, err := metainfo.LoadFromFile(swarm.BundleBPath)
	if err != nil {
		t.Fatal(err)
	}
	// Strip tracker so leecher downloads exclusively from our daemon peer.
	mi.Announce = ""
	mi.AnnounceList = nil

	silent := slog.New(slog.NewTextHandler(io.Discard, nil))
	leechCfg := torrent.NewDefaultClientConfig()
	leechCfg.ListenHost = func(string) string { return "127.0.0.1" }
	leechCfg.ListenPort = 0
	leechCfg.DisableIPv6 = true
	leechCfg.NoDHT = true
	leechCfg.DisablePEX = true
	leechCfg.Slogger = silent
	leechCfg.DefaultStorage = storage.NewFileOpts(storage.NewFileClientOpts{
		ClientBaseDir:   t.TempDir(),
		PieceCompletion: storage.NewMapPieceCompletion(),
		DisableMmap:     true,
		Logger:          silent,
	})
	leecher, err := torrent.NewClient(leechCfg)
	if err != nil {
		t.Fatalf("start local leecher: %v", err)
	}
	defer leecher.Close()

	lt, err := leecher.AddTorrent(mi)
	if err != nil {
		t.Fatalf("leecher AddTorrent: %v", err)
	}
	<-lt.GotInfo()
	lt.AddPeers([]torrent.PeerInfo{{
		Addr: netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), uint16(d.LocalPort())),
	}})
	lt.DownloadAll()

	// Wait for daemon job to reach SeedRatio >= 1.0 and transition cleanly to JobCompleted.
	doneJob := waitJobState(t, client, job.ID, daemon.JobCompleted, 25*time.Second)
	if doneJob.Ratio < 1.0 {
		t.Fatalf("expected final ratio >= 1.0, got %.2f (uploaded=%d total=%d)", doneJob.Ratio, doneJob.UploadedBytes, doneJob.TotalBytes)
	}

	// Verify temporary cache was pruned after seeding completed cleanly.
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(stateDir, "cache", "license_cc_by.txt")); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected cache file to be pruned after seeding finished")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestDaemonSeedingResumesAcrossRestartAndDeletePrunesCache(t *testing.T) {
	swarm := testutil.NewLocalSwarm(t)
	defer swarm.Close()

	stateDir := filepath.Join(t.TempDir(), "state")
	outDir := filepath.Join(t.TempDir(), "downloads")
	_, client, stop := startTestDaemon(t, stateDir)

	entries, err := index.IndexTorrents([]string{swarm.BundleBPath})
	if err != nil {
		stop()
		t.Fatal(err)
	}

	// Submit with SeedRatio=2.0 -> enters JobSeeding after saving file.
	job, err := client.SubmitJob(daemon.SubmitJobRequest{
		OutDir:       outDir,
		SeedRatio:    2.0,
		SeedTime:     60,
		SkipExisting: true,
		Groups:       index.GroupSelected(entries),
	})
	if err != nil {
		stop()
		t.Fatalf("SubmitJob: %v", err)
	}
	waitJobState(t, client, job.ID, daemon.JobSeeding, 20*time.Second)

	// Verify cache exists while seeding.
	cachePath := filepath.Join(stateDir, "cache", "license_cc_by.txt")
	if _, err := os.Stat(cachePath); err != nil {
		stop()
		t.Fatalf("expected cache file while seeding: %v", err)
	}

	// Restart daemon while job is seeding -> must resume back into JobSeeding, NOT drop to JobCompleted with 0 bytes!
	stop()
	_, client2, stop2 := startTestDaemon(t, stateDir)
	defer stop2()

	resumed := waitJobState(t, client2, job.ID, daemon.JobSeeding, 15*time.Second)
	if resumed.TotalBytes == 0 {
		t.Fatalf("expected resumed seeding job to preserve TotalBytes > 0, got %+v", resumed)
	}

	// Pause the seeding job (cache must stay for future resume), then delete it -> cache MUST be pruned!
	if _, err := client2.PauseJob(job.ID); err != nil {
		t.Fatalf("PauseJob: %v", err)
	}
	if _, err := os.Stat(cachePath); err != nil {
		t.Fatalf("expected cache to remain while paused: %v", err)
	}
	if err := client2.DeleteJob(job.ID); err != nil {
		t.Fatalf("DeleteJob: %v", err)
	}
	if _, err := os.Stat(cachePath); !os.IsNotExist(err) {
		t.Fatalf("expected cache file to be pruned when paused job is deleted")
	}
}

func TestDaemonAPIValidationShutdownAndErrors(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")

	// DefaultStateDir honors TORRENTPICK_STATE_DIR and XDG_STATE_HOME.
	t.Setenv("TORRENTPICK_STATE_DIR", "/tmp/custom-tp-state")
	if got := daemon.DefaultStateDir(); got != "/tmp/custom-tp-state" {
		t.Fatalf("DefaultStateDir env override = %q", got)
	}
	t.Setenv("TORRENTPICK_STATE_DIR", "")
	t.Setenv("XDG_STATE_HOME", "/tmp/xdg-state")
	if got := daemon.DefaultStateDir(); got != filepath.Join("/tmp/xdg-state", "torrentpick") {
		t.Fatalf("DefaultStateDir XDG = %q", got)
	}

	// Probe fails when no daemon is running.
	if _, err := daemon.Probe(stateDir); err == nil {
		t.Fatal("expected Probe error before daemon starts")
	}

	d, err := daemon.New(daemon.Config{StateDir: stateDir, LogLevel: "debug"})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	if d.StateDir() != stateDir || d.SocketPath() == "" {
		t.Fatalf("unexpected StateDir=%q SocketPath=%q", d.StateDir(), d.SocketPath())
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- d.Start(ctx) }()

	client := daemon.NewClient(stateDir)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := daemon.Probe(stateDir); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("daemon failed to become healthy")
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Invalid SubmitJob requests must be rejected with HTTP 400.
	badReqs := []daemon.SubmitJobRequest{
		{OutDir: "", Groups: []index.Group{{TorrentPath: "/a.torrent", Indices: []int{1}}}},
		{OutDir: "/tmp/out", Groups: nil},
		{OutDir: "/tmp/out", SeedTime: -1, Groups: []index.Group{{TorrentPath: "/a.torrent", Indices: []int{1}}}},
		{OutDir: "/tmp/out", SeedRatio: -0.5, Groups: []index.Group{{TorrentPath: "/a.torrent", Indices: []int{1}}}},
		{OutDir: "/tmp/out", Groups: []index.Group{{TorrentPath: "", Indices: []int{1}}}},
		{OutDir: "/tmp/out", Groups: []index.Group{{TorrentPath: "/a.torrent", Indices: nil}}},
		{OutDir: "/tmp/out", Groups: []index.Group{{TorrentPath: "/a.torrent", Indices: []int{0}}}},
	}
	for i, req := range badReqs {
		if _, err := client.SubmitJob(req); err == nil {
			t.Errorf("bad request #%d unexpectedly succeeded", i)
		}
	}

	// Unknown job IDs return errors.
	if _, err := client.GetJob("job-999"); err == nil {
		t.Error("expected 404 on unknown GetJob")
	}
	if _, err := client.PauseJob("job-999"); err == nil {
		t.Error("expected 404 on unknown PauseJob")
	}
	if _, err := client.ResumeJob("job-999"); err == nil {
		t.Error("expected 404 on unknown ResumeJob")
	}
	if err := client.DeleteJob("job-999"); err == nil {
		t.Error("expected 404 on unknown DeleteJob")
	}
	if _, err := client.DeleteJobsByState("bogus"); err == nil {
		t.Error("expected 400 on invalid DeleteJobsByState")
	}

	// Job referencing a missing .torrent transitions cleanly to JobFailed.
	badJob, err := client.SubmitJob(daemon.SubmitJobRequest{
		OutDir: filepath.Join(t.TempDir(), "out"),
		Groups: []index.Group{{TorrentPath: "/nonexistent/file.torrent", Indices: []int{1}}},
	})
	if err != nil {
		t.Fatalf("SubmitJob missing torrent: %v", err)
	}
	failed := waitJobState(t, client, badJob.ID, daemon.JobFailed, 5*time.Second)
	if failed.Error == "" {
		t.Fatal("expected non-empty error message on JobFailed")
	}

	// Bulk delete state=all clears remaining jobs.
	deleted, err := client.DeleteJobsByState("all")
	if err != nil || len(deleted) != 1 {
		t.Fatalf("DeleteJobsByState(all) = (%v, %v)", deleted, err)
	}

	// Graceful API shutdown terminates Start() cleanly.
	if err := client.Shutdown(); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("daemon.Start error after Shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not exit after Shutdown")
	}
}
