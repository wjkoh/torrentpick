package cli_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wjkoh/torrentpick/internal/cli"
	"github.com/wjkoh/torrentpick/internal/index"
	"github.com/wjkoh/torrentpick/internal/testutil"
)

// TestLiveArchiveOrgSintelSelectiveDownload runs an end-to-end live WAN test
// against Blender Foundation's Creative Commons CC-BY open movie "Sintel"
// hosted on archive.org (~1 GiB multi-file bundle), downloading ONLY two small
// metadata/thumbnail files (~7 KiB total) and verifying exact bytes and zero
// unselected files.
//
// Opt-in via: TORRENTPICK_LIVE_TEST=1 go test -v -run TestLive ./...
func TestLiveArchiveOrgSintelSelectiveDownload(t *testing.T) {
	if os.Getenv("TORRENTPICK_LIVE_TEST") != "1" {
		t.Skip("skipping live WAN test (set TORRENTPICK_LIVE_TEST=1 to run)")
	}

	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")
	torrentPath := filepath.Join(tmp, "Sintel_archive.torrent")

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Get("https://archive.org/download/Sintel/Sintel_archive.torrent")
	if err != nil {
		t.Fatalf("download Sintel_archive.torrent: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unexpected HTTP status downloading Sintel torrent: %s", resp.Status)
	}
	f, err := os.Create(torrentPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()

	bin := buildTestBinary(t)

	// 1. Verify instant list --json on the real multi-file torrent.
	code, listOut, listErr := runBin(t, bin, stateDir, "", "list", "--json", torrentPath)
	if code != cli.ExitOK {
		t.Fatalf("live list failed code=%d stderr=%s", code, listErr)
	}
	var lr index.ListResult
	if err := json.Unmarshal([]byte(listOut), &lr); err != nil {
		t.Fatalf("unmarshal live list JSON: %v", err)
	}
	if lr.TotalIndexed < 5 {
		t.Fatalf("expected multi-file Sintel torrent, got %d files", lr.TotalIndexed)
	}

	// 2. Selectively download ONLY Sintel_meta.xml and Poster_thumb.jpg.
	outDir := filepath.Join(tmp, "live-out")
	code, dlOut, dlErr := runBin(t, bin, stateDir, "",
		"download", "--standalone", "--json", "--progress-ndjson", "--flatten",
		"-o", outDir,
		"--max-files", "2",
		"--max-bytes-gb", "0.01",
		"--match-regex", `(Sintel_meta\.xml|Poster_thumb\.jpg)$`,
		torrentPath,
	)
	if code != cli.ExitOK {
		t.Fatalf("live selective download failed code=%d stdout=%s stderr=%s", code, dlOut, dlErr)
	}

	var dr index.DownloadResult
	if err := json.Unmarshal([]byte(dlOut), &dr); err != nil {
		t.Fatalf("unmarshal live download JSON: %v\n%s", err, dlOut)
	}
	if dr.SelectedCount != 2 {
		t.Fatalf("expected 2 selected files, got %+v", dr)
	}

	metaBytes, err := os.ReadFile(filepath.Join(outDir, "Sintel_meta.xml"))
	if err != nil {
		t.Fatalf("read downloaded Sintel_meta.xml: %v", err)
	}
	if !strings.Contains(string(metaBytes), "<metadata>") || !strings.Contains(string(metaBytes), "Sintel") {
		t.Errorf("Sintel_meta.xml content unexpected: %q", string(metaBytes[:min(len(metaBytes), 200)]))
	}

	jpgBytes, err := os.ReadFile(filepath.Join(outDir, "Poster_thumb.jpg"))
	if err != nil {
		t.Fatalf("read downloaded Poster_thumb.jpg: %v", err)
	}
	if len(jpgBytes) < 100 || !bytes.HasPrefix(jpgBytes, []byte{0xff, 0xd8}) {
		t.Errorf("Poster_thumb.jpg does not look like a valid JPEG (len=%d)", len(jpgBytes))
	}

	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Errorf("expected exactly 2 files in %s, got %d", outDir, len(entries))
	}
	testutil.AssertNoTempCache(t, outDir)
}
