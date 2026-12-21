// Package engine implements the pure-Go selective BitTorrent download engine,
// BEP-9 oversized metadata handshake workaround, smooth wire-level rate tracking,
// and atomic verified file extraction.
package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	pp "github.com/anacrolix/torrent/peer_protocol"
	"github.com/anacrolix/torrent/storage"

	"github.com/wjkoh/torrentpick/internal/index"
)

const anacrolixMaxMetadataSize = 16 * 1024 * 1024

// AllowOversizedMetadataHandshake prevents anacrolix/torrent from dropping peers
// on large multi-thousand-file .torrent archives whose info dict exceeds the
// library's 16 MiB BEP-9 metadata_size cap. Because torrentpick loads .torrent
// metadata locally, peers' advertised metadata_size is unnecessary.
func AllowOversizedMetadataHandshake(_ *torrent.PeerConn, msg *pp.ExtendedHandshakeMessage) {
	if msg != nil && msg.MetadataSize > anacrolixMaxMetadataSize {
		msg.MetadataSize = 0
	}
}

type rateSample struct {
	at   time.Time
	down int64
	up   int64
}

// RateTracker computes smooth moving-window download and upload speeds (bytes/sec)
// from monotonic wire-level byte counters (BytesReadUsefulData / BytesWrittenData).
type RateTracker struct {
	window  time.Duration
	samples []rateSample
}

// NewRateTracker creates a moving-window rate tracker with a 5-second default window.
func NewRateTracker(window time.Duration) *RateTracker {
	if window <= 0 {
		window = 5 * time.Second
	}
	return &RateTracker{window: window}
}

// Record appends a sample and returns smoothed download and upload speeds in bytes/sec.
func (r *RateTracker) Record(now time.Time, downBytes, upBytes int64) (downBPS, upBPS float64) {
	r.samples = append(r.samples, rateSample{at: now, down: downBytes, up: upBytes})

	cutoff := now.Add(-r.window)
	keep := 0
	for keep < len(r.samples)-2 && r.samples[keep].at.Before(cutoff) {
		keep++
	}
	if keep > 0 {
		r.samples = append(r.samples[:0], r.samples[keep:]...)
	}
	if len(r.samples) < 2 {
		return 0, 0
	}

	oldest := r.samples[0]
	newest := r.samples[len(r.samples)-1]
	dt := newest.at.Sub(oldest.at).Seconds()
	if dt <= 0 {
		return 0, 0
	}
	if d := newest.down - oldest.down; d > 0 {
		downBPS = float64(d) / dt
	}
	if u := newest.up - oldest.up; u > 0 {
		upBPS = float64(u) / dt
	}
	return downBPS, upBPS
}

// StandaloneStateDir returns the hidden persistent state directory used by
// standalone foreground downloads for piece-level resume across interruptions.
func StandaloneStateDir(outDir string) string {
	return filepath.Join(outDir, ".torrentpick-state")
}

// Options configures a standalone foreground selective download session.
type Options struct {
	Flatten      bool
	SeedTime     int
	SeedRatio    float64
	MaxConns     int
	ListenPort   int
	NoUpload     bool
	SkipExisting bool
	JSONOutput   bool
	ProgressJSON bool
}

// ExecuteDownloads downloads all selected files across all groups in parallel
// using a single BitTorrent client and persistent bbolt piece-completion store.
// On clean completion, the temporary state directory is removed automatically.
// On cancellation or error, partial pieces remain intact for exact resume.
func ExecuteDownloads(ctx context.Context, outDir string, groups []index.Group, opts Options, stderr io.Writer) (retErr error) {
	_, _ = RaiseFDLimit(10240)

	stateDir := StandaloneStateDir(outDir)
	cacheDir := filepath.Join(stateDir, "cache")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return fmt.Errorf("create persistent state dir: %w", err)
	}

	pc, err := storage.NewBoltPieceCompletion(stateDir)
	if err != nil {
		return fmt.Errorf("open persistent piece completion: %w", err)
	}

	silentLogger := slog.New(slog.NewTextHandler(io.Discard, nil))
	clCfg := torrent.NewDefaultClientConfig()
	clCfg.ListenPort = opts.ListenPort
	clCfg.NoUpload = opts.NoUpload
	clCfg.Seed = !opts.NoUpload && (opts.SeedTime > 0 || opts.SeedRatio > 0)
	if opts.MaxConns > 0 {
		clCfg.EstablishedConnsPerTorrent = opts.MaxConns
		clCfg.HalfOpenConnsPerTorrent = opts.MaxConns / 2
	}
	clCfg.Callbacks.ReadExtendedHandshake = AllowOversizedMetadataHandshake
	clCfg.Slogger = silentLogger
	clCfg.DefaultStorage = storage.NewFileOpts(storage.NewFileClientOpts{
		ClientBaseDir:   cacheDir,
		PieceCompletion: pc,
		DisableMmap:     true,
		Logger:          silentLogger,
	})

	client, err := torrent.NewClient(clCfg)
	if err != nil {
		_ = pc.Close()
		return fmt.Errorf("start BitTorrent client: %w", err)
	}

	defer func() {
		client.Close()
		_ = pc.Close()
		if retErr == nil {
			_ = os.RemoveAll(stateDir)
		} else if !opts.JSONOutput {
			fmt.Fprintf(stderr, "Partial pieces preserved in %s for resume on next run.\n", stateDir)
		}
	}()

	type fileTarget struct {
		file      *torrent.File
		dest      string
		skip      bool
		extracted bool
	}
	type activeTorrent struct {
		group       *index.Group
		tor         *torrent.Torrent
		targets     []*fileTarget
		pending     []*fileTarget
		targetTotal int64
	}

	active := make([]*activeTorrent, 0, len(groups))
	var grandTotal int64
	var totalPending int

	for gi := range groups {
		g := &groups[gi]
		mi, err := metainfo.LoadFromFile(g.TorrentPath)
		if err != nil {
			return fmt.Errorf("load %s: %w", filepath.Base(g.TorrentPath), err)
		}
		info, err := mi.UnmarshalInfo()
		if err != nil {
			return fmt.Errorf("unmarshal info in %s: %w", filepath.Base(g.TorrentPath), err)
		}
		upverted := info.UpvertedFiles()

		// Fast path: if every selected file already exists with exact expected size
		// and no seeding is requested, skip adding the torrent to the BitTorrent swarm.
		if opts.SkipExisting && opts.SeedTime <= 0 && opts.SeedRatio <= 0 {
			allSkipped := true
			savedPaths := make([]string, 0, len(g.Indices))
			for _, idx := range g.Indices {
				if idx < 1 || idx > len(upverted) {
					return fmt.Errorf("file index %d out of range (1..%d) in %s", idx, len(upverted), filepath.Base(g.TorrentPath))
				}
				fi := upverted[idx-1]
				dest := index.ResolveDestPath(outDir, fi.DisplayPath(&info), opts.Flatten)
				st, statErr := os.Stat(dest)
				if statErr != nil || st.Size() != fi.Length {
					allSkipped = false
					break
				}
				savedPaths = append(savedPaths, dest)
			}
			if allSkipped {
				g.SavedPaths = savedPaths
				if !opts.JSONOutput && !opts.ProgressJSON {
					for _, dst := range savedPaths {
						fmt.Fprintf(stderr, "  [skip] %s (already exists)\n", dst)
					}
				}
				continue
			}
		}

		t, err := client.AddTorrent(mi)
		if err != nil {
			return fmt.Errorf("add torrent %s: %w", filepath.Base(g.TorrentPath), err)
		}
		defer t.Drop()

		select {
		case <-t.GotInfo():
		case <-ctx.Done():
			return ctx.Err()
		}

		allFiles := t.Files()
		at := &activeTorrent{
			group:   g,
			tor:     t,
			targets: make([]*fileTarget, 0, len(g.Indices)),
		}
		for _, idx := range g.Indices {
			if idx < 1 || idx > len(allFiles) {
				return fmt.Errorf("file index %d out of range (1..%d) in %s", idx, len(allFiles), filepath.Base(g.TorrentPath))
			}
			f := allFiles[idx-1]
			dest := index.ResolveDestPath(outDir, f.DisplayPath(), opts.Flatten)
			if opts.SkipExisting {
				if st, err := os.Stat(dest); err == nil && st.Size() == f.Length() {
					at.targets = append(at.targets, &fileTarget{file: f, dest: dest, skip: true, extracted: true})
					continue
				}
			}
			ft := &fileTarget{file: f, dest: dest}
			at.targets = append(at.targets, ft)
			at.pending = append(at.pending, ft)
			at.targetTotal += f.Length()
			grandTotal += f.Length()
			totalPending++
		}
		for _, ft := range at.pending {
			ft.file.Download()
		}
		active = append(active, at)
	}

	if !opts.JSONOutput && !opts.ProgressJSON && totalPending > 0 {
		fmt.Fprintf(stderr, "Active torrents: %d (%d file(s) downloading in parallel)\n", len(active), totalPending)
	}

	if totalPending > 0 {
		ticker := time.NewTicker(1 * time.Second)
		defer ticker.Stop()

		rates := NewRateTracker(5 * time.Second)
		var progressEnc *json.Encoder
		if opts.ProgressJSON {
			progressEnc = json.NewEncoder(stderr)
		}

		for {
			var completed int64
			var wireDown, wireUp int64
			var activePeers, connectedSeeders int
			activeTorrents := 0
			allDone := true

			for _, at := range active {
				var torCompleted int64
				torDone := true
				for _, ft := range at.pending {
					c := ft.file.BytesCompleted()
					torCompleted += c
					if c < ft.file.Length() {
						torDone = false
						allDone = false
					} else if !ft.extracted {
						if err := ExtractVerifiedFile(ctx, ft.file, ft.dest); err != nil {
							return fmt.Errorf("write %s: %w", ft.dest, err)
						}
						ft.extracted = true
						if !opts.JSONOutput && progressEnc == nil {
							fmt.Fprintf(stderr, "\r\033[K  [saved] %s (%s)\n", ft.dest, index.FormatBytes(ft.file.Length()))
						}
					}
				}
				completed += torCompleted
				ts := at.tor.Stats()
				wireDown += ts.BytesReadUsefulData.Int64()
				wireUp += ts.BytesWrittenData.Int64()
				activePeers += ts.ActivePeers
				connectedSeeders += ts.ConnectedSeeders
				if !torDone {
					activeTorrents++
				}
				if progressEnc != nil && at.targetTotal > 0 {
					tpct := (float64(torCompleted) / float64(at.targetTotal)) * 100.0
					_ = progressEnc.Encode(index.ProgressEvent{
						Type:           "progress",
						Torrent:        at.group.TorrentName,
						CompletedBytes: torCompleted,
						TotalBytes:     at.targetTotal,
						Percent:        tpct,
						ActivePeers:    ts.ActivePeers,
					})
				}
			}

			downRate, upRate := rates.Record(time.Now(), wireDown, wireUp)
			pct := 100.0
			if grandTotal > 0 {
				pct = (float64(completed) / float64(grandTotal)) * 100.0
			}

			if !opts.JSONOutput && progressEnc == nil {
				eta := "--"
				if downRate > 0 && grandTotal > completed {
					eta = (time.Duration(float64(grandTotal-completed)/downRate) * time.Second).Round(time.Second).String()
				}
				fmt.Fprintf(stderr, "\r  [%5.1f%%] %s / %s | ↓%s/s ↑%s/s | peers: %d (seed:%d) | active: %d/%d | ETA %s   ",
					pct, index.FormatBytes(completed), index.FormatBytes(grandTotal),
					index.FormatBytes(int64(downRate)), index.FormatBytes(int64(upRate)),
					activePeers, connectedSeeders, activeTorrents, len(active), eta)
			}

			if allDone {
				if !opts.JSONOutput && progressEnc == nil {
					fmt.Fprintf(stderr, "\n")
				}
				break
			}

			select {
			case <-ctx.Done():
				if !opts.JSONOutput && progressEnc == nil {
					fmt.Fprintf(stderr, "\n")
				}
				return ctx.Err()
			case <-ticker.C:
			}
		}
	}

	for _, at := range active {
		saved := make([]string, 0, len(at.targets))
		for _, tg := range at.targets {
			if tg.skip && !opts.JSONOutput && !opts.ProgressJSON {
				fmt.Fprintf(stderr, "  [skip] %s (already exists)\n", tg.dest)
			}
			saved = append(saved, tg.dest)
		}
		at.group.SavedPaths = saved
	}

	if !opts.NoUpload && (opts.SeedTime > 0 || opts.SeedRatio > 0) && totalPending > 0 {
		if !opts.JSONOutput && !opts.ProgressJSON {
			fmt.Fprintf(stderr, "Seeding %d torrent(s) (target ratio: %.2fx, max time: %dm)...\n",
				len(active), opts.SeedRatio, opts.SeedTime)
		}
		seedStart := time.Now()
		rates := NewRateTracker(5 * time.Second)
		ticker := time.NewTicker(1 * time.Second)
		defer ticker.Stop()

		for {
			var wireDown, wireUp int64
			var activePeers int
			for _, at := range active {
				ts := at.tor.Stats()
				wireDown += ts.BytesReadUsefulData.Int64()
				wireUp += ts.BytesWrittenData.Int64()
				activePeers += ts.ActivePeers
			}
			_, upRate := rates.Record(time.Now(), wireDown, wireUp)
			var ratio float64
			if grandTotal > 0 {
				ratio = float64(wireUp) / float64(grandTotal)
			}
			elapsed := time.Since(seedStart)

			if !opts.JSONOutput && !opts.ProgressJSON {
				fmt.Fprintf(stderr, "\r  [seeding] ratio %.2fx | ↑%s/s | peers: %d | elapsed %s   ",
					ratio, index.FormatBytes(int64(upRate)), activePeers, elapsed.Round(time.Second))
			}
			if opts.SeedRatio > 0 && ratio >= opts.SeedRatio {
				if !opts.JSONOutput && !opts.ProgressJSON {
					fmt.Fprintf(stderr, "\n")
				}
				break
			}
			if opts.SeedTime > 0 && elapsed >= time.Duration(opts.SeedTime)*time.Minute {
				if !opts.JSONOutput && !opts.ProgressJSON {
					fmt.Fprintf(stderr, "\n")
				}
				break
			}
			select {
			case <-ctx.Done():
				if !opts.JSONOutput && !opts.ProgressJSON {
					fmt.Fprintf(stderr, "\nSeeding stopped; all downloaded files are saved.\n")
				}
				return nil
			case <-ticker.C:
			}
		}
	}

	return nil
}

// ExtractVerifiedFile streams a SHA-1-verified torrent file to a temporary
// .torrentpick.part file and atomically renames it to dest.
func ExtractVerifiedFile(ctx context.Context, f *torrent.File, dest string) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	part := dest + ".torrentpick.part"
	out, err := os.OpenFile(part, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}

	reader := f.NewReader()
	reader.SetContext(ctx)
	reader.SetReadahead(16 << 20)
	defer reader.Close()

	n, copyErr := io.CopyBuffer(out, reader, make([]byte, 1<<20))
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(part)
		return copyErr
	}
	if closeErr != nil {
		_ = os.Remove(part)
		return closeErr
	}
	if n != f.Length() {
		_ = os.Remove(part)
		return fmt.Errorf("short write: got %d bytes, expected %d", n, f.Length())
	}
	return os.Rename(part, dest)
}
