// Package testutil provides deterministic localhost BitTorrent swarm fixtures
// for integration, daemon, TUI, and end-to-end binary tests.
package testutil

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

// LocalSwarm runs an isolated localhost BitTorrent seeder and compact-peer HTTP
// tracker serving two synthetic torrents with verified multi-piece payloads.
type LocalSwarm struct {
	TorrentDir  string
	BundleAPath string
	BundleBPath string
	ExpectedSHA map[string]string // display path -> sha256 hex
	cleanup     func()
}

// Close shuts down the localhost tracker and seeder client.
func (s *LocalSwarm) Close() {
	if s.cleanup != nil {
		s.cleanup()
	}
}

// NewLocalSwarm starts a localhost BitTorrent seeder and HTTP tracker serving:
//   - 01_ArchiveA.torrent (multi-file): datasets/climate_2026.csv, datasets/ocean_temp.parquet, docs/readme.txt
//   - 02_ArchiveB.torrent (single-file): license_cc_by.txt
func NewLocalSwarm(t *testing.T) *LocalSwarm {
	t.Helper()

	root := t.TempDir()
	seedDir := filepath.Join(root, "seed")
	torrentDir := filepath.Join(root, "torrents")
	if err := os.MkdirAll(seedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(torrentDir, 0o755); err != nil {
		t.Fatal(err)
	}

	expected := make(map[string]string)
	writeFixture := func(rel string, size int, seedByte byte) string {
		full := filepath.Join(seedDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, size)
		for i := range buf {
			buf[i] = byte((int(seedByte) + i*31 + (i >> 8)) & 0xff)
		}
		if err := os.WriteFile(full, buf, 0o644); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(buf)
		return hex.EncodeToString(sum[:])
	}

	// ArchiveA: multi-file torrent spanning multiple 16 KiB pieces.
	expected["datasets/climate_2026.csv"] = writeFixture("ArchiveA/datasets/climate_2026.csv", 45*1024+137, 0x11)
	expected["datasets/ocean_temp.parquet"] = writeFixture("ArchiveA/datasets/ocean_temp.parquet", 64*1024+519, 0x22)
	expected["docs/readme.txt"] = writeFixture("ArchiveA/docs/readme.txt", 38*1024+19, 0x33)

	// ArchiveB: single-file torrent.
	expected["license_cc_by.txt"] = writeFixture("license_cc_by.txt", 24*1024+77, 0x44)

	silentLogger := slog.New(slog.NewTextHandler(io.Discard, nil))
	seederCfg := torrent.NewDefaultClientConfig()
	seederCfg.ListenHost = func(string) string { return "127.0.0.1" }
	seederCfg.ListenPort = 0
	seederCfg.DisableIPv6 = true
	seederCfg.NoDHT = true
	seederCfg.DisablePEX = true
	seederCfg.Seed = true
	seederCfg.Slogger = silentLogger
	seederCfg.DefaultStorage = storage.NewFileOpts(storage.NewFileClientOpts{
		ClientBaseDir:   seedDir,
		PieceCompletion: storage.NewMapPieceCompletion(),
		DisableMmap:     true,
		Logger:          silentLogger,
	})

	seeder, err := torrent.NewClient(seederCfg)
	if err != nil {
		t.Fatalf("start localhost seeder: %v", err)
	}

	seederPort := seeder.LocalPort()
	if seederPort <= 0 {
		seeder.Close()
		t.Fatalf("invalid seeder port: %d", seederPort)
	}

	compactPeer := make([]byte, 6)
	copy(compactPeer[0:4], net.IPv4(127, 0, 0, 1).To4())
	binary.BigEndian.PutUint16(compactPeer[4:6], uint16(seederPort))

	trackerResp, err := bencode.Marshal(map[string]any{
		"interval": 5,
		"peers":    compactPeer,
	})
	if err != nil {
		seeder.Close()
		t.Fatalf("marshal tracker response: %v", err)
	}

	tracker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write(trackerResp)
	}))

	buildTorrent := func(srcPath, outTorrent string) *metainfo.MetaInfo {
		info := metainfo.Info{PieceLength: 16 * 1024}
		if err := info.BuildFromFilePath(srcPath); err != nil {
			t.Fatalf("BuildFromFilePath(%s): %v", srcPath, err)
		}
		infoBytes, err := bencode.Marshal(info)
		if err != nil {
			t.Fatalf("marshal info: %v", err)
		}
		mi := &metainfo.MetaInfo{
			Announce:  tracker.URL + "/announce",
			InfoBytes: infoBytes,
		}
		f, err := os.Create(outTorrent)
		if err != nil {
			t.Fatalf("create %s: %v", outTorrent, err)
		}
		defer f.Close()
		if err := mi.Write(f); err != nil {
			t.Fatalf("write %s: %v", outTorrent, err)
		}
		return mi
	}

	bundleAPath := filepath.Join(torrentDir, "01_ArchiveA.torrent")
	bundleBPath := filepath.Join(torrentDir, "02_ArchiveB.torrent")
	miA := buildTorrent(filepath.Join(seedDir, "ArchiveA"), bundleAPath)
	miB := buildTorrent(filepath.Join(seedDir, "license_cc_by.txt"), bundleBPath)

	for _, mi := range []*metainfo.MetaInfo{miA, miB} {
		tor, err := seeder.AddTorrent(mi)
		if err != nil {
			tracker.Close()
			seeder.Close()
			t.Fatalf("seeder AddTorrent: %v", err)
		}
		<-tor.GotInfo()
		_ = tor.VerifyDataContext(context.Background())
	}

	return &LocalSwarm{
		TorrentDir:  torrentDir,
		BundleAPath: bundleAPath,
		BundleBPath: bundleBPath,
		ExpectedSHA: expected,
		cleanup: func() {
			tracker.Close()
			seeder.Close()
		},
	}
}

// FileSHA256 computes the lowercase hex SHA-256 digest of a file on disk.
func FileSHA256(t *testing.T, p string) string {
	t.Helper()
	f, err := os.Open(p)
	if err != nil {
		t.Fatalf("open %s: %v", p, err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		t.Fatalf("hash %s: %v", p, err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// AssertNoTempCache fails the test if a leftover torrentpick state or cache directory exists.
func AssertNoTempCache(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir %s: %v", dir, err)
	}
	for _, de := range entries {
		name := de.Name()
		if name == ".torrentpick-state" || (len(name) >= 18 && name[:18] == ".torrentpick-cache") {
			t.Errorf("leftover temp/state directory found: %s", name)
		}
	}
}
