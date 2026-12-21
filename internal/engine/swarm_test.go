package engine_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wjkoh/torrentpick/internal/engine"
	"github.com/wjkoh/torrentpick/internal/index"
	"github.com/wjkoh/torrentpick/internal/testutil"
)

func TestExecuteDownloadsParallelMultiTorrentSelective(t *testing.T) {
	swarm := testutil.NewLocalSwarm(t)
	defer swarm.Close()

	torrents, err := index.CollectTorrents([]string{swarm.TorrentDir})
	if err != nil {
		t.Fatalf("CollectTorrents: %v", err)
	}
	entries, err := index.IndexTorrents(torrents)
	if err != nil {
		t.Fatalf("IndexTorrents: %v", err)
	}

	// Pick one file from ArchiveA (datasets/climate_2026.csv) and one from ArchiveB (license_cc_by.txt).
	var picked []index.Entry
	for _, e := range entries {
		if strings.HasSuffix(e.Path, "climate_2026.csv") || strings.HasSuffix(e.Path, "license_cc_by.txt") {
			picked = append(picked, e)
		}
	}
	if len(picked) != 2 {
		t.Fatalf("expected 2 picked entries, got %d", len(picked))
	}

	groups := index.GroupSelected(picked)
	outDir := filepath.Join(t.TempDir(), "out")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}

	var stderr bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	err = engine.ExecuteDownloads(ctx, outDir, groups, engine.Options{
		Flatten:      false,
		SkipExisting: true,
		ProgressJSON: true,
	}, &stderr)
	if err != nil {
		t.Fatalf("ExecuteDownloads: %v", err)
	}

	// Verify exact SHA-256 of both downloaded files.
	climatePath := filepath.Join(outDir, "datasets", "climate_2026.csv")
	if got := testutil.FileSHA256(t, climatePath); got != swarm.ExpectedSHA["datasets/climate_2026.csv"] {
		t.Errorf("climate_2026.csv SHA-256 mismatch: got %s", got)
	}
	licPath := filepath.Join(outDir, "license_cc_by.txt")
	if got := testutil.FileSHA256(t, licPath); got != swarm.ExpectedSHA["license_cc_by.txt"] {
		t.Errorf("license_cc_by.txt SHA-256 mismatch: got %s", got)
	}

	// Verify unselected files in ArchiveA were NOT written.
	if _, err := os.Stat(filepath.Join(outDir, "datasets", "ocean_temp.parquet")); !os.IsNotExist(err) {
		t.Errorf("unselected file ocean_temp.parquet should not exist")
	}
	if _, err := os.Stat(filepath.Join(outDir, "docs", "readme.txt")); !os.IsNotExist(err) {
		t.Errorf("unselected file readme.txt should not exist")
	}

	// Verify clean state cleanup.
	testutil.AssertNoTempCache(t, outDir)

	// Verify NDJSON progress events were emitted.
	lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
	if len(lines) == 0 {
		t.Fatal("expected NDJSON progress lines on stderr")
	}
	var ev index.ProgressEvent
	if err := json.Unmarshal([]byte(lines[0]), &ev); err != nil {
		t.Fatalf("invalid NDJSON progress line %q: %v", lines[0], err)
	}
	if ev.Type != "progress" {
		t.Errorf("expected type=progress, got %q", ev.Type)
	}

	// Second run with SkipExisting=true must complete instantly via fast path.
	var stderr2 bytes.Buffer
	groups2 := index.GroupSelected(picked)
	if err := engine.ExecuteDownloads(ctx, outDir, groups2, engine.Options{SkipExisting: true}, &stderr2); err != nil {
		t.Fatalf("second ExecuteDownloads (skip): %v", err)
	}
	if !strings.Contains(stderr2.String(), "[skip]") {
		t.Errorf("expected [skip] fast-path notice, got: %s", stderr2.String())
	}
	testutil.AssertNoTempCache(t, outDir)
}

func TestExecuteDownloadsFlatten(t *testing.T) {
	swarm := testutil.NewLocalSwarm(t)
	defer swarm.Close()

	entries, err := index.IndexTorrents([]string{swarm.BundleAPath})
	if err != nil {
		t.Fatal(err)
	}
	filtered, err := index.FilterEntries(entries, "readme", "")
	if err != nil || len(filtered) != 1 {
		t.Fatalf("filter readme: len=%d err=%v", len(filtered), err)
	}

	outDir := filepath.Join(t.TempDir(), "flat-out")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var stderr bytes.Buffer
	if err := engine.ExecuteDownloads(ctx, outDir, index.GroupSelected(filtered), engine.Options{
		Flatten:      true,
		SkipExisting: true,
	}, &stderr); err != nil {
		t.Fatalf("ExecuteDownloads flatten: %v", err)
	}

	flatPath := filepath.Join(outDir, "readme.txt")
	if got := testutil.FileSHA256(t, flatPath); got != swarm.ExpectedSHA["docs/readme.txt"] {
		t.Errorf("flattened readme.txt SHA-256 mismatch")
	}
	testutil.AssertNoTempCache(t, outDir)
}
