// Package daemon manages the persistent background BitTorrent daemon and its
// Unix-socket HTTP API, job ledger, piece-level bbolt resume cache, and automatic
// cache pruning.
package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"

	"github.com/wjkoh/torrentpick/internal/engine"
	"github.com/wjkoh/torrentpick/internal/index"
)

// JobState enumerates lifecycle states for a daemon-managed download job.
type JobState string

const (
	JobDownloading JobState = "downloading"
	JobSeeding     JobState = "seeding"
	JobPaused      JobState = "paused"
	JobCompleted   JobState = "completed"
	JobFailed      JobState = "failed"
)

// Default good-citizen seeding targets for background daemon transfers:
// seed until 2.0x upload ratio OR 72 hours (4320 minutes), whichever comes first.
const (
	DefaultSeedRatio = 2.0
	DefaultSeedTime  = 4320
)

// SubmitJobRequest is the JSON payload accepted by POST /v1/jobs.
type SubmitJobRequest struct {
	OutDir       string        `json:"out_dir"`
	Flatten      bool          `json:"flatten"`
	SeedTime     int           `json:"seed_time"`
	SeedRatio    float64       `json:"seed_ratio,omitempty"`
	SkipExisting bool          `json:"skip_existing"`
	Groups       []index.Group `json:"groups"`
}

// FileProgress describes per-file completion inside a daemon job.
type FileProgress struct {
	Index          int     `json:"index"`
	Path           string  `json:"path"`
	Dest           string  `json:"dest"`
	CompletedBytes int64   `json:"completed_bytes"`
	TotalBytes     int64   `json:"total_bytes"`
	Percent        float64 `json:"percent"`
	Saved          bool    `json:"saved"`
	Skipped        bool    `json:"skipped,omitempty"`
}

// TorrentProgress describes per-torrent telemetry inside a daemon job.
type TorrentProgress struct {
	TorrentName      string         `json:"torrent_name"`
	InfoHash         string         `json:"info_hash"`
	SharedJobs       int            `json:"shared_jobs,omitempty"`
	CompletedBytes   int64          `json:"completed_bytes"`
	TotalBytes       int64          `json:"total_bytes"`
	Percent          float64        `json:"percent"`
	DownloadRateBPS  float64        `json:"download_rate_bps"`
	UploadRateBPS    float64        `json:"upload_rate_bps"`
	ActivePeers      int            `json:"active_peers"`
	ConnectedSeeders int            `json:"connected_seeders"`
	PendingPeers     int            `json:"pending_peers"`
	TotalPeers       int            `json:"total_peers"`
	Files            []FileProgress `json:"files"`
}

// JobStatus is the persisted and API-visible state of one download job.
type JobStatus struct {
	ID               string            `json:"id"`
	State            JobState          `json:"state"`
	OutDir           string            `json:"out_dir"`
	Flatten          bool              `json:"flatten"`
	SeedTime         int               `json:"seed_time"`
	SeedRatio        float64           `json:"seed_ratio,omitempty"`
	SkipExisting     bool              `json:"skip_existing"`
	Groups           []index.Group     `json:"groups"`
	Torrents         []TorrentProgress `json:"torrents,omitempty"`
	SelectedCount    int               `json:"selected_count"`
	CompletedBytes   int64             `json:"completed_bytes"`
	TotalBytes       int64             `json:"total_bytes"`
	UploadedBytes    int64             `json:"uploaded_bytes,omitempty"`
	Ratio            float64           `json:"ratio,omitempty"`
	SeedElapsedSec   int64             `json:"seed_elapsed_sec,omitempty"`
	Percent          float64           `json:"percent"`
	RateBytesPerS    float64           `json:"rate_bps"`
	UploadRateBPS    float64           `json:"upload_rate_bps"`
	ActivePeers      int               `json:"active_peers"`
	ConnectedSeeders int               `json:"connected_seeders"`
	Error            string            `json:"error,omitempty"`
	CreatedAt        time.Time         `json:"created_at"`
	UpdatedAt        time.Time         `json:"updated_at"`
}

// HealthStatus is returned by GET /v1/health.
type HealthStatus struct {
	Status     string `json:"status"`
	PID        int    `json:"pid"`
	ListenPort int    `json:"listen_port"`
	StateDir   string `json:"state_dir"`
	LogPath    string `json:"log_path"`
	UptimeSec  int64  `json:"uptime_sec"`
	ActiveJobs int    `json:"active_jobs"`
	TotalJobs  int    `json:"total_jobs"`
	FDLimit    uint64 `json:"fd_limit"`
}

type jobLedger struct {
	NextID int          `json:"next_id"`
	Jobs   []*JobStatus `json:"jobs"`
}

type managedJob struct {
	status *JobStatus
	cancel context.CancelFunc
	done   chan struct{}
}

// Config configures a Daemon instance.
type Config struct {
	StateDir   string
	ListenPort int
	MaxConns   int
	NoUpload   bool
	LogLevel   string
}

// Daemon runs a persistent BitTorrent client with a Unix-socket JSON control API.
type Daemon struct {
	cfg        Config
	socketPath string
	ledgerPath string
	cacheDir   string
	logPath    string
	logFile    *os.File
	logger     *slog.Logger
	fdLimit    uint64
	startedAt  time.Time

	pc     storage.PieceCompletion
	client *torrent.Client

	mu       sync.Mutex
	nextID   int
	jobs     map[string]*managedJob
	torRefs  map[metainfo.Hash]int
	fileRefs map[string]int // "<infoHashHex>:<fileIdx>" -> active job count
	closing  bool

	srv      *http.Server
	ln       net.Listener
	shutdown chan struct{}
	onceStop sync.Once
}

// DefaultStateDir returns TORRENTPICK_STATE_DIR, $XDG_STATE_HOME/torrentpick,
// or ~/.local/state/torrentpick.
func DefaultStateDir() string {
	if env := strings.TrimSpace(os.Getenv("TORRENTPICK_STATE_DIR")); env != "" {
		return env
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_STATE_HOME")); xdg != "" {
		return filepath.Join(xdg, "torrentpick")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(os.TempDir(), "torrentpick-state")
	}
	return filepath.Join(home, ".local", "state", "torrentpick")
}

// SocketPath returns the Unix socket path for stateDir, falling back to a short
// deterministic /tmp socket when stateDir exceeds macOS's 104-byte sun_path limit.
func SocketPath(stateDir string) string {
	if abs, err := filepath.Abs(stateDir); err == nil {
		stateDir = abs
	}
	direct := filepath.Join(stateDir, "daemon.sock")
	if len(direct) <= 95 {
		return direct
	}
	sum := sha256.Sum256([]byte(stateDir))
	return filepath.Join(os.TempDir(), "tp-"+hex.EncodeToString(sum[:6])+".sock")
}

// LocalPort returns the BitTorrent TCP/UDP port bound by the daemon.
func (d *Daemon) LocalPort() int {
	return d.client.LocalPort()
}

// SocketPath returns the active Unix domain socket path for this daemon.
func (d *Daemon) SocketPath() string {
	return d.socketPath
}

// StateDir returns the resolved absolute state directory for this daemon.
func (d *Daemon) StateDir() string {
	return d.cfg.StateDir
}

func parseSlogLevel(lvl string) (slog.Level, bool) {
	switch strings.ToLower(strings.TrimSpace(lvl)) {
	case "off", "none":
		return slog.LevelError, true
	case "debug":
		return slog.LevelDebug, false
	case "info":
		return slog.LevelInfo, false
	case "error":
		return slog.LevelError, false
	default:
		return slog.LevelWarn, false
	}
}

// New creates and initializes a Daemon instance (without starting its HTTP server yet).
func New(cfg Config) (*Daemon, error) {
	if cfg.StateDir == "" {
		cfg.StateDir = DefaultStateDir()
	}
	stateDir, err := filepath.Abs(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	cfg.StateDir = stateDir
	if cfg.MaxConns <= 0 {
		cfg.MaxConns = 80
	}

	fdLimit, _ := engine.RaiseFDLimit(10240)

	cacheDir := filepath.Join(stateDir, "cache")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return nil, fmt.Errorf("create daemon cache dir: %w", err)
	}

	logPath := filepath.Join(stateDir, "daemon.log")
	lvl, disabled := parseSlogLevel(cfg.LogLevel)
	var logFile *os.File
	var torrentLogger *slog.Logger
	var appLogger *slog.Logger

	if disabled {
		silent := slog.New(slog.NewTextHandler(io.Discard, nil))
		torrentLogger = silent
		appLogger = silent
	} else {
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return nil, fmt.Errorf("open daemon log %s: %w", logPath, err)
		}
		logFile = f
		torrentLogger = slog.New(slog.NewTextHandler(f, &slog.HandlerOptions{Level: lvl}))
		appLogger = slog.New(slog.NewTextHandler(f, &slog.HandlerOptions{Level: slog.LevelInfo}))
	}

	pc, err := storage.NewBoltPieceCompletion(stateDir)
	if err != nil {
		if logFile != nil {
			_ = logFile.Close()
		}
		return nil, fmt.Errorf("open bbolt piece completion: %w", err)
	}

	clCfg := torrent.NewDefaultClientConfig()
	clCfg.ListenPort = cfg.ListenPort
	clCfg.NoUpload = cfg.NoUpload
	clCfg.Seed = true
	clCfg.EstablishedConnsPerTorrent = cfg.MaxConns
	clCfg.HalfOpenConnsPerTorrent = cfg.MaxConns / 2
	clCfg.Callbacks.ReadExtendedHandshake = engine.AllowOversizedMetadataHandshake
	clCfg.Slogger = torrentLogger
	clCfg.DefaultStorage = storage.NewFileOpts(storage.NewFileClientOpts{
		ClientBaseDir:   cacheDir,
		PieceCompletion: pc,
		DisableMmap:     true,
		Logger:          torrentLogger,
	})

	client, err := torrent.NewClient(clCfg)
	if err != nil {
		_ = pc.Close()
		if logFile != nil {
			_ = logFile.Close()
		}
		return nil, fmt.Errorf("start daemon BitTorrent client: %w", err)
	}

	d := &Daemon{
		cfg:        cfg,
		socketPath: SocketPath(stateDir),
		ledgerPath: filepath.Join(stateDir, "jobs.json"),
		cacheDir:   cacheDir,
		logPath:    logPath,
		logFile:    logFile,
		logger:     appLogger,
		fdLimit:    fdLimit,
		startedAt:  time.Now(),
		pc:         pc,
		client:     client,
		nextID:     1,
		jobs:       make(map[string]*managedJob),
		torRefs:    make(map[metainfo.Hash]int),
		fileRefs:   make(map[string]int),
		shutdown:   make(chan struct{}),
	}

	if err := d.loadLedger(); err != nil {
		client.Close()
		_ = pc.Close()
		if logFile != nil {
			_ = logFile.Close()
		}
		return nil, fmt.Errorf("load job ledger: %w", err)
	}

	d.logger.Info("daemon_initialized",
		"pid", os.Getpid(),
		"port", client.LocalPort(),
		"fd_limit", fdLimit,
		"state_dir", stateDir,
		"loaded_jobs", len(d.jobs),
	)
	return d, nil
}

// Start binds the Unix socket, resumes active jobs from the persisted ledger,
// and blocks until ctx is cancelled or Shutdown is called.
func (d *Daemon) Start(ctx context.Context) error {
	if _, err := os.Stat(d.socketPath); err == nil {
		if _, err := Probe(d.cfg.StateDir); err == nil {
			return fmt.Errorf("daemon is already running on %s", d.socketPath)
		}
		_ = os.Remove(d.socketPath)
	}

	ln, err := net.Listen("unix", d.socketPath)
	if err != nil {
		return fmt.Errorf("listen unix %s: %w", d.socketPath, err)
	}
	_ = os.Chmod(d.socketPath, 0o600)
	d.ln = ln

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", d.handleHealth)
	mux.HandleFunc("GET /v1/debug", d.handleDebug)
	mux.HandleFunc("GET /v1/jobs", d.handleListJobs)
	mux.HandleFunc("POST /v1/jobs", d.handleCreateJob)
	mux.HandleFunc("DELETE /v1/jobs", d.handleBulkDeleteJobs)
	mux.HandleFunc("GET /v1/jobs/{id}", d.handleGetJob)
	mux.HandleFunc("POST /v1/jobs/{id}/pause", d.handlePauseJob)
	mux.HandleFunc("POST /v1/jobs/{id}/resume", d.handleResumeJob)
	mux.HandleFunc("DELETE /v1/jobs/{id}", d.handleDeleteJob)
	mux.HandleFunc("POST /v1/shutdown", d.handleShutdown)

	d.srv = &http.Server{Handler: mux}

	d.mu.Lock()
	var toResume []string
	for id, mj := range d.jobs {
		if mj.status.State == JobDownloading || mj.status.State == JobSeeding {
			mj.status.State = JobDownloading
			toResume = append(toResume, id)
		}
	}
	d.mu.Unlock()
	for _, id := range toResume {
		d.logger.Info("job_auto_resumed", "job_id", id)
		d.startJobRunner(id)
	}

	errCh := make(chan error, 1)
	go func() {
		if err := d.srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		d.Close()
		return nil
	case <-d.shutdown:
		d.Close()
		return nil
	case err := <-errCh:
		d.Close()
		return err
	}
}

// Close gracefully stops active runners, flushes jobs.json, removes the Unix
// socket, and closes the BitTorrent client and bbolt piece store.
func (d *Daemon) Close() {
	d.onceStop.Do(func() {
		d.logger.Info("daemon_stopping")
		d.mu.Lock()
		d.closing = true
		var cancels []context.CancelFunc
		var dones []chan struct{}
		for _, mj := range d.jobs {
			if mj.cancel != nil {
				cancels = append(cancels, mj.cancel)
			}
			if mj.done != nil {
				dones = append(dones, mj.done)
			}
		}
		_ = d.saveLedgerLocked()
		d.mu.Unlock()

		for _, c := range cancels {
			c()
		}
		for _, ch := range dones {
			select {
			case <-ch:
			case <-time.After(3 * time.Second):
			}
		}

		if d.srv != nil {
			sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = d.srv.Shutdown(sctx)
			cancel()
		}
		if d.ln != nil {
			_ = d.ln.Close()
		}
		_ = os.Remove(d.socketPath)
		d.client.Close()
		_ = d.pc.Close()
		if d.logFile != nil {
			_ = d.logFile.Close()
		}
	})
}

func (d *Daemon) loadLedger() error {
	raw, err := os.ReadFile(d.ledgerPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var ledger jobLedger
	if err := json.Unmarshal(raw, &ledger); err != nil {
		return err
	}
	if ledger.NextID > d.nextID {
		d.nextID = ledger.NextID
	}
	for _, st := range ledger.Jobs {
		if st == nil || st.ID == "" {
			continue
		}
		d.jobs[st.ID] = &managedJob{status: st}
	}
	return nil
}

func (d *Daemon) saveLedgerLocked() error {
	jobs := make([]*JobStatus, 0, len(d.jobs))
	for _, mj := range d.jobs {
		jobs = append(jobs, mj.status)
	}
	sort.Slice(jobs, func(i, j int) bool {
		return jobs[i].CreatedAt.Before(jobs[j].CreatedAt)
	})
	raw, err := json.MarshalIndent(jobLedger{
		NextID: d.nextID,
		Jobs:   jobs,
	}, "", "  ")
	if err != nil {
		return err
	}
	tmp := d.ledgerPath + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, d.ledgerPath)
}

func (d *Daemon) snapshotJobLocked(mj *managedJob) JobStatus {
	cp := *mj.status
	cp.Groups = make([]index.Group, len(mj.status.Groups))
	for i, g := range mj.status.Groups {
		cp.Groups[i] = g
		cp.Groups[i].Indices = append([]int(nil), g.Indices...)
		cp.Groups[i].Files = append([]string(nil), g.Files...)
		cp.Groups[i].SavedPaths = append([]string(nil), g.SavedPaths...)
	}
	if len(mj.status.Torrents) > 0 {
		cp.Torrents = make([]TorrentProgress, len(mj.status.Torrents))
		for i, tp := range mj.status.Torrents {
			cp.Torrents[i] = tp
			cp.Torrents[i].Files = append([]FileProgress(nil), tp.Files...)
		}
	}
	return cp
}

func (d *Daemon) handleHealth(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	active := 0
	for _, mj := range d.jobs {
		if mj.status.State == JobDownloading || mj.status.State == JobSeeding {
			active++
		}
	}
	total := len(d.jobs)
	d.mu.Unlock()

	writeHTTPJSON(w, http.StatusOK, HealthStatus{
		Status:     "ok",
		PID:        os.Getpid(),
		ListenPort: d.client.LocalPort(),
		StateDir:   d.cfg.StateDir,
		LogPath:    d.logPath,
		UptimeSec:  int64(time.Since(d.startedAt).Seconds()),
		ActiveJobs: active,
		TotalJobs:  total,
		FDLimit:    d.fdLimit,
	})
}

func (d *Daemon) handleDebug(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	torrents := d.client.Torrents()
	fmt.Fprintf(w, "torrentpick daemon debug\n")
	fmt.Fprintf(w, "PID: %d | ListenPort: %d | FDLimit: %d | ActiveTorrents: %d\n\n",
		os.Getpid(), d.client.LocalPort(), d.fdLimit, len(torrents))
	for _, t := range torrents {
		st := t.Stats()
		fmt.Fprintf(w, "=== %s (%s) ===\n", t.Name(), t.InfoHash().HexString())
		fmt.Fprintf(w, "Completed: %s / %s | Pieces: %d\n",
			index.FormatBytes(t.BytesCompleted()), index.FormatBytes(t.Length()), t.NumPieces())
		fmt.Fprintf(w, "Peers: active=%d seeders=%d pending=%d halfOpen=%d total=%d\n",
			st.ActivePeers, st.ConnectedSeeders, st.PendingPeers, st.HalfOpenPeers, st.TotalPeers)
		fmt.Fprintf(w, "Wire: readUseful=%s readAll=%s written=%s\n",
			index.FormatBytes(st.BytesReadUsefulData.Int64()),
			index.FormatBytes(st.BytesRead.Int64()),
			index.FormatBytes(st.BytesWrittenData.Int64()))
		conns := t.PeerConns()
		if len(conns) > 0 {
			fmt.Fprintf(w, "Connected peers (%d):\n", len(conns))
			for _, pc := range conns {
				ps := pc.Stats()
				fmt.Fprintf(w, "  - %s (%s) down=%s up=%s\n",
					pc.RemoteAddr, pc.Network,
					index.FormatBytes(ps.BytesReadUsefulData.Int64()),
					index.FormatBytes(ps.BytesWrittenData.Int64()))
			}
		}
		fmt.Fprintln(w)
	}
}

func (d *Daemon) handleListJobs(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	list := make([]JobStatus, 0, len(d.jobs))
	for _, mj := range d.jobs {
		list = append(list, d.snapshotJobLocked(mj))
	}
	d.mu.Unlock()

	sort.Slice(list, func(i, j int) bool {
		return list[i].CreatedAt.Before(list[j].CreatedAt)
	})
	writeHTTPJSON(w, http.StatusOK, list)
}

func (d *Daemon) handleGetJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	d.mu.Lock()
	mj, ok := d.jobs[id]
	if !ok {
		d.mu.Unlock()
		writeHTTPJSON(w, http.StatusNotFound, index.ErrorResult{Error: "job not found: " + id, Code: 2})
		return
	}
	snap := d.snapshotJobLocked(mj)
	d.mu.Unlock()
	writeHTTPJSON(w, http.StatusOK, snap)
}

func (d *Daemon) handleCreateJob(w http.ResponseWriter, r *http.Request) {
	var req SubmitJobRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeHTTPJSON(w, http.StatusBadRequest, index.ErrorResult{Error: "invalid JSON body: " + err.Error(), Code: 2})
		return
	}
	if req.OutDir == "" || len(req.Groups) == 0 {
		writeHTTPJSON(w, http.StatusBadRequest, index.ErrorResult{Error: "out_dir and non-empty groups are required", Code: 2})
		return
	}
	if req.SeedTime < 0 || req.SeedRatio < 0 {
		writeHTTPJSON(w, http.StatusBadRequest, index.ErrorResult{Error: "seed_time and seed_ratio must be >= 0", Code: 2})
		return
	}
	selectedCount := 0
	for i, g := range req.Groups {
		if strings.TrimSpace(g.TorrentPath) == "" {
			writeHTTPJSON(w, http.StatusBadRequest, index.ErrorResult{Error: fmt.Sprintf("group %d missing torrent_path", i), Code: 2})
			return
		}
		if len(g.Indices) == 0 {
			writeHTTPJSON(w, http.StatusBadRequest, index.ErrorResult{Error: fmt.Sprintf("group %d must specify at least one file index", i), Code: 2})
			return
		}
		for _, idx := range g.Indices {
			if idx < 1 {
				writeHTTPJSON(w, http.StatusBadRequest, index.ErrorResult{Error: fmt.Sprintf("group %d has invalid file index %d (must be >= 1)", i, idx), Code: 2})
				return
			}
		}
		selectedCount += len(g.Indices)
	}
	outDir, err := filepath.Abs(req.OutDir)
	if err != nil {
		writeHTTPJSON(w, http.StatusBadRequest, index.ErrorResult{Error: err.Error(), Code: 2})
		return
	}

	now := time.Now()

	d.mu.Lock()
	id := fmt.Sprintf("job-%d", d.nextID)
	d.nextID++
	st := &JobStatus{
		ID:            id,
		State:         JobDownloading,
		OutDir:        outDir,
		Flatten:       req.Flatten,
		SeedTime:      req.SeedTime,
		SeedRatio:     req.SeedRatio,
		SkipExisting:  req.SkipExisting,
		Groups:        req.Groups,
		SelectedCount: selectedCount,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	d.jobs[id] = &managedJob{status: st}
	_ = d.saveLedgerLocked()
	snap := d.snapshotJobLocked(d.jobs[id])
	d.mu.Unlock()

	d.logger.Info("job_submitted", "job_id", id, "files", selectedCount, "torrents", len(req.Groups), "out_dir", outDir)
	d.startJobRunner(id)
	writeHTTPJSON(w, http.StatusCreated, snap)
}

func (d *Daemon) handlePauseJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	d.mu.Lock()
	mj, ok := d.jobs[id]
	if !ok {
		d.mu.Unlock()
		writeHTTPJSON(w, http.StatusNotFound, index.ErrorResult{Error: "job not found: " + id, Code: 2})
		return
	}
	if mj.status.State == JobCompleted {
		snap := d.snapshotJobLocked(mj)
		d.mu.Unlock()
		writeHTTPJSON(w, http.StatusOK, snap)
		return
	}
	mj.status.State = JobPaused
	mj.status.RateBytesPerS = 0
	mj.status.UploadRateBPS = 0
	mj.status.ActivePeers = 0
	mj.status.ConnectedSeeders = 0
	mj.status.UpdatedAt = time.Now()
	cancel := mj.cancel
	done := mj.done
	_ = d.saveLedgerLocked()
	d.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
	}
	d.logger.Info("job_paused", "job_id", id)

	d.mu.Lock()
	snap := d.snapshotJobLocked(mj)
	d.mu.Unlock()
	writeHTTPJSON(w, http.StatusOK, snap)
}

func (d *Daemon) handleResumeJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	d.mu.Lock()
	mj, ok := d.jobs[id]
	if !ok {
		d.mu.Unlock()
		writeHTTPJSON(w, http.StatusNotFound, index.ErrorResult{Error: "job not found: " + id, Code: 2})
		return
	}
	if mj.status.State == JobDownloading || mj.status.State == JobSeeding || mj.status.State == JobCompleted {
		snap := d.snapshotJobLocked(mj)
		d.mu.Unlock()
		writeHTTPJSON(w, http.StatusOK, snap)
		return
	}
	mj.status.State = JobDownloading
	mj.status.Error = ""
	mj.status.UpdatedAt = time.Now()
	_ = d.saveLedgerLocked()
	snap := d.snapshotJobLocked(mj)
	d.mu.Unlock()

	d.logger.Info("job_resumed", "job_id", id)
	d.startJobRunner(id)
	writeHTTPJSON(w, http.StatusOK, snap)
}

func (d *Daemon) handleDeleteJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	d.mu.Lock()
	mj, ok := d.jobs[id]
	if !ok {
		d.mu.Unlock()
		writeHTTPJSON(w, http.StatusNotFound, index.ErrorResult{Error: "job not found: " + id, Code: 2})
		return
	}
	cancel := mj.cancel
	done := mj.done
	groups := append([]index.Group(nil), mj.status.Groups...)
	delete(d.jobs, id)
	_ = d.saveLedgerLocked()
	d.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
	}
	d.pruneOrphanedGroups(groups)
	d.logger.Info("job_deleted", "job_id", id)
	writeHTTPJSON(w, http.StatusOK, map[string]any{"deleted": id})
}

func (d *Daemon) handleBulkDeleteJobs(w http.ResponseWriter, r *http.Request) {
	stateFilter := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("state")))
	if stateFilter != "completed" && stateFilter != "all" {
		writeHTTPJSON(w, http.StatusBadRequest, index.ErrorResult{
			Error: "query parameter state must be 'completed' or 'all'",
			Code:  2,
		})
		return
	}

	d.mu.Lock()
	var deleted []string
	var cancels []context.CancelFunc
	var dones []chan struct{}
	var removedGroups []index.Group
	for id, mj := range d.jobs {
		if stateFilter == "completed" && mj.status.State != JobCompleted {
			continue
		}
		deleted = append(deleted, id)
		removedGroups = append(removedGroups, mj.status.Groups...)
		if mj.cancel != nil {
			cancels = append(cancels, mj.cancel)
		}
		if mj.done != nil {
			dones = append(dones, mj.done)
		}
		delete(d.jobs, id)
	}
	sort.Strings(deleted)
	_ = d.saveLedgerLocked()
	d.mu.Unlock()

	for _, c := range cancels {
		c()
	}
	for _, ch := range dones {
		select {
		case <-ch:
		case <-time.After(3 * time.Second):
		}
	}
	d.pruneOrphanedGroups(removedGroups)
	if deleted == nil {
		deleted = []string{}
	}
	d.logger.Info("jobs_bulk_deleted", "state", stateFilter, "count", len(deleted))
	writeHTTPJSON(w, http.StatusOK, map[string]any{"deleted": deleted, "count": len(deleted)})
}

func (d *Daemon) handleShutdown(w http.ResponseWriter, r *http.Request) {
	writeHTTPJSON(w, http.StatusOK, map[string]any{"status": "shutting_down"})
	go func() {
		select {
		case <-d.shutdown:
		default:
			close(d.shutdown)
		}
	}()
}

func (d *Daemon) startJobRunner(id string) {
	d.mu.Lock()
	mj, ok := d.jobs[id]
	if !ok || d.closing {
		d.mu.Unlock()
		return
	}
	if mj.cancel != nil {
		d.mu.Unlock()
		return
	}
	jctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	mj.cancel = cancel
	mj.done = done
	d.mu.Unlock()

	go func() {
		defer close(done)
		d.runManagedJob(jctx, id)
		d.mu.Lock()
		if cur, exists := d.jobs[id]; exists && cur.done == done {
			cur.cancel = nil
			cur.done = nil
		}
		d.mu.Unlock()
	}()
}

// torrentStillNeededLocked reports whether any non-completed job (other than excludeJobID)
// still references torrentPath so its cached partial pieces must be preserved.
func (d *Daemon) torrentStillNeededLocked(torrentPath, excludeJobID string) bool {
	for otherID, mj := range d.jobs {
		if otherID == excludeJobID {
			continue
		}
		if mj.status.State == JobCompleted {
			continue
		}
		for _, g := range mj.status.Groups {
			if g.TorrentPath == torrentPath {
				return true
			}
		}
	}
	return false
}

func (d *Daemon) pruneCacheDir(cacheName string) {
	clean := filepath.Clean(cacheName)
	if clean == "" || clean == "." || clean == ".." || strings.ContainsRune(clean, filepath.Separator) {
		return
	}
	target := filepath.Join(d.cacheDir, clean)
	if err := os.RemoveAll(target); err == nil {
		d.logger.Info("cache_pruned", "entry", clean)
	}
}

func (d *Daemon) pruneOrphanedGroups(groups []index.Group) {
	seen := make(map[string]bool, len(groups))
	for _, g := range groups {
		if g.TorrentPath == "" || seen[g.TorrentPath] {
			continue
		}
		seen[g.TorrentPath] = true

		d.mu.Lock()
		needed := d.closing || d.torrentStillNeededLocked(g.TorrentPath, "")
		d.mu.Unlock()
		if needed {
			continue
		}

		mi, err := metainfo.LoadFromFile(g.TorrentPath)
		if err != nil {
			continue
		}
		info, err := mi.UnmarshalInfo()
		if err != nil || info.Name == "" {
			continue
		}
		hash := mi.HashInfoBytes()

		d.mu.Lock()
		canPrune := !d.closing && d.torRefs[hash] == 0 && !d.torrentStillNeededLocked(g.TorrentPath, "")
		d.mu.Unlock()
		if canPrune {
			d.pruneCacheDir(info.Name)
		}
	}
}

func (d *Daemon) runManagedJob(ctx context.Context, id string) {
	d.mu.Lock()
	mj, ok := d.jobs[id]
	if !ok {
		d.mu.Unlock()
		return
	}
	st := d.snapshotJobLocked(mj)
	d.mu.Unlock()

	if err := os.MkdirAll(st.OutDir, 0o755); err != nil {
		d.failJob(id, fmt.Sprintf("create output dir: %v", err))
		return
	}

	type fileRef struct {
		index  int
		key    string
		path   string
		length int64
		file   *torrent.File
		dest   string
		skip   bool
		done   bool
	}
	type torHandle struct {
		groupIdx    int
		torrentPath string
		name        string
		cacheName   string
		hash        metainfo.Hash
		tor         *torrent.Torrent
		startUp     int64
		targets     []*fileRef
		pending     []*fileRef
		rates       *engine.RateTracker
	}

	wantsSeeding := !d.cfg.NoUpload && (st.SeedTime > 0 || st.SeedRatio > 0)
	baseUploaded := st.UploadedBytes
	baseSeedSec := st.SeedElapsedSec

	var handles []*torHandle
	completedCleanly := false
	defer func() {
		var pruneCandidates []string
		d.mu.Lock()
		_, stillExists := d.jobs[id]
		for _, h := range handles {
			if h.tor == nil {
				continue
			}
			for _, ft := range h.pending {
				d.fileRefs[ft.key]--
				if d.fileRefs[ft.key] <= 0 {
					delete(d.fileRefs, ft.key)
					ft.file.SetPriority(torrent.PiecePriorityNone)
				}
			}
			d.torRefs[h.hash]--
			if d.torRefs[h.hash] <= 0 {
				delete(d.torRefs, h.hash)
				h.tor.Drop()
				if (completedCleanly || (!stillExists && !d.closing)) && h.cacheName != "" && !d.torrentStillNeededLocked(h.torrentPath, id) {
					pruneCandidates = append(pruneCandidates, h.cacheName)
				}
			}
		}
		d.mu.Unlock()
		for _, name := range pruneCandidates {
			d.pruneCacheDir(name)
		}
	}()

	var totalBytes int64
	var pendingCount int
	var seedableBytes int64
	var seedableCount int

	for gi, g := range st.Groups {
		mi, err := metainfo.LoadFromFile(g.TorrentPath)
		if err != nil {
			d.failJob(id, fmt.Sprintf("load %s: %v", filepath.Base(g.TorrentPath), err))
			return
		}
		info, err := mi.UnmarshalInfo()
		if err != nil {
			d.failJob(id, fmt.Sprintf("unmarshal info %s: %v", filepath.Base(g.TorrentPath), err))
			return
		}
		upverted := info.UpvertedFiles()

		// Fast path: if every selected file in this group already exists on disk with
		// exact expected size and no seeding is requested, avoid adding the torrent.
		if st.SkipExisting && !wantsSeeding {
			allSkipped := true
			skipTargets := make([]*fileRef, 0, len(g.Indices))
			for _, idx := range g.Indices {
				if idx < 1 || idx > len(upverted) {
					d.failJob(id, fmt.Sprintf("file index %d out of range in %s", idx, filepath.Base(g.TorrentPath)))
					return
				}
				fi := upverted[idx-1]
				disp := fi.DisplayPath(&info)
				dest := index.ResolveDestPath(st.OutDir, disp, st.Flatten)
				stat, statErr := os.Stat(dest)
				if statErr != nil || stat.Size() != fi.Length {
					allSkipped = false
					break
				}
				skipTargets = append(skipTargets, &fileRef{
					index:  idx,
					path:   disp,
					length: fi.Length,
					dest:   dest,
					skip:   true,
					done:   true,
				})
			}
			if allSkipped {
				handles = append(handles, &torHandle{
					groupIdx:    gi,
					torrentPath: g.TorrentPath,
					name:        g.TorrentName,
					hash:        mi.HashInfoBytes(),
					targets:     skipTargets,
				})
				continue
			}
		}

		t, err := d.client.AddTorrent(mi)
		if err != nil {
			d.failJob(id, fmt.Sprintf("add torrent %s: %v", filepath.Base(g.TorrentPath), err))
			return
		}
		hash := t.InfoHash()
		d.mu.Lock()
		d.torRefs[hash]++
		d.mu.Unlock()

		initStats := t.Stats()
		h := &torHandle{
			groupIdx:    gi,
			torrentPath: g.TorrentPath,
			name:        g.TorrentName,
			cacheName:   info.Name,
			hash:        hash,
			tor:         t,
			startUp:     initStats.BytesWrittenData.Int64(),
			rates:       engine.NewRateTracker(5 * time.Second),
		}
		handles = append(handles, h)

		select {
		case <-t.GotInfo():
		case <-ctx.Done():
			return
		}

		allFiles := t.Files()
		for _, idx := range g.Indices {
			if idx < 1 || idx > len(allFiles) {
				d.failJob(id, fmt.Sprintf("file index %d out of range in %s", idx, filepath.Base(g.TorrentPath)))
				return
			}
			f := allFiles[idx-1]
			dest := index.ResolveDestPath(st.OutDir, f.DisplayPath(), st.Flatten)
			key := fmt.Sprintf("%s:%d", hash.HexString(), idx)
			if st.SkipExisting {
				if stat, err := os.Stat(dest); err == nil && stat.Size() == f.Length() {
					if wantsSeeding && f.Length() > 0 && f.BytesCompleted() >= f.Length() {
						seedableBytes += f.Length()
						seedableCount++
					}
					h.targets = append(h.targets, &fileRef{
						index:  idx,
						key:    key,
						path:   f.DisplayPath(),
						length: f.Length(),
						file:   f,
						dest:   dest,
						skip:   true,
						done:   true,
					})
					continue
				}
			}
			fr := &fileRef{
				index:  idx,
				key:    key,
				path:   f.DisplayPath(),
				length: f.Length(),
				file:   f,
				dest:   dest,
			}
			h.targets = append(h.targets, fr)
			h.pending = append(h.pending, fr)
			totalBytes += f.Length()
			pendingCount++

			d.mu.Lock()
			d.fileRefs[key]++
			d.mu.Unlock()
			f.Download()
		}
	}

	buildTelemetry := func(now time.Time) (completed, uploaded int64, downRate, upRate float64, peers, seeders int, torProgs []TorrentProgress, allDone bool) {
		allDone = true
		uploaded = baseUploaded
		torProgs = make([]TorrentProgress, 0, len(handles))
		for _, h := range handles {
			var tdRate, tuRate float64
			var activePeers, connSeeders, pendingPeers, totalPeers, sharedJobs int
			if h.tor != nil {
				tStats := h.tor.Stats()
				upDelta := tStats.BytesWrittenData.Int64() - h.startUp
				if upDelta > 0 {
					uploaded += upDelta
				}
				tdRate, tuRate = h.rates.Record(now, tStats.BytesReadUsefulData.Int64(), tStats.BytesWrittenData.Int64())
				downRate += tdRate
				upRate += tuRate
				activePeers = tStats.ActivePeers
				connSeeders = tStats.ConnectedSeeders
				pendingPeers = tStats.PendingPeers
				totalPeers = tStats.TotalPeers
				peers += activePeers
				seeders += connSeeders

				d.mu.Lock()
				sharedJobs = d.torRefs[h.hash]
				d.mu.Unlock()
			}

			var torComp, torTot int64
			fileProgs := make([]FileProgress, 0, len(h.targets))
			for _, ft := range h.targets {
				flen := ft.length
				var fc int64
				if ft.skip || ft.done {
					fc = flen
				} else {
					fc = ft.file.BytesCompleted()
					allDone = false
				}
				if !ft.skip {
					torComp += fc
					torTot += flen
					completed += fc
				}
				fpct := 100.0
				if flen > 0 {
					fpct = (float64(fc) / float64(flen)) * 100.0
				}
				fileProgs = append(fileProgs, FileProgress{
					Index:          ft.index,
					Path:           ft.path,
					Dest:           ft.dest,
					CompletedBytes: fc,
					TotalBytes:     flen,
					Percent:        fpct,
					Saved:          ft.done,
					Skipped:        ft.skip,
				})
			}
			tpct := 100.0
			if torTot > 0 {
				tpct = (float64(torComp) / float64(torTot)) * 100.0
			}
			torProgs = append(torProgs, TorrentProgress{
				TorrentName:      h.name,
				InfoHash:         h.hash.HexString(),
				SharedJobs:       sharedJobs,
				CompletedBytes:   torComp,
				TotalBytes:       torTot,
				Percent:          tpct,
				DownloadRateBPS:  tdRate,
				UploadRateBPS:    tuRate,
				ActivePeers:      activePeers,
				ConnectedSeeders: connSeeders,
				PendingPeers:     pendingPeers,
				TotalPeers:       totalPeers,
				Files:            fileProgs,
			})
		}
		return
	}

	now := time.Now()
	initComp, initUp, _, _, initPeers, initSeeds, initProgs, _ := buildTelemetry(now)
	d.mu.Lock()
	if cur, exists := d.jobs[id]; exists {
		cur.status.TotalBytes = totalBytes
		cur.status.CompletedBytes = initComp
		cur.status.UploadedBytes = initUp
		if totalBytes > 0 {
			cur.status.Ratio = float64(initUp) / float64(totalBytes)
		}
		cur.status.ActivePeers = initPeers
		cur.status.ConnectedSeeders = initSeeds
		cur.status.Torrents = initProgs
		cur.status.UpdatedAt = now
		_ = d.saveLedgerLocked()
	}
	d.mu.Unlock()

	if pendingCount > 0 {
		ticker := time.NewTicker(500 * time.Millisecond)
		defer ticker.Stop()

		for {
			for _, h := range handles {
				for _, ft := range h.pending {
					if !ft.done && ft.file.BytesCompleted() >= ft.length {
						if err := engine.ExtractVerifiedFile(ctx, ft.file, ft.dest); err != nil {
							if ctx.Err() != nil {
								return
							}
							d.failJob(id, fmt.Sprintf("write %s: %v", ft.dest, err))
							return
						}
						ft.done = true
						d.logger.Info("file_saved", "job_id", id, "dest", ft.dest, "bytes", ft.length)
					}
				}
			}

			tickNow := time.Now()
			completed, uploaded, downRate, upRate, peers, seeders, torProgs, allDone := buildTelemetry(tickNow)
			pct := 100.0
			var ratio float64
			if totalBytes > 0 {
				pct = (float64(completed) / float64(totalBytes)) * 100.0
				ratio = float64(uploaded) / float64(totalBytes)
			}

			d.mu.Lock()
			if cur, exists := d.jobs[id]; exists && cur.status.State == JobDownloading {
				cur.status.CompletedBytes = completed
				cur.status.UploadedBytes = uploaded
				cur.status.Ratio = ratio
				cur.status.Percent = pct
				cur.status.RateBytesPerS = downRate
				cur.status.UploadRateBPS = upRate
				cur.status.ActivePeers = peers
				cur.status.ConnectedSeeders = seeders
				cur.status.Torrents = torProgs
				cur.status.UpdatedAt = tickNow
			}
			d.mu.Unlock()

			if allDone {
				break
			}

			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}

	finalNow := time.Now()
	_, finalUp, _, _, _, _, finalProgs, _ := buildTelemetry(finalNow)
	ratioDenom := totalBytes
	if ratioDenom == 0 {
		ratioDenom = seedableBytes
	}
	var finalRatio float64
	if ratioDenom > 0 {
		finalRatio = float64(finalUp) / float64(ratioDenom)
	}
	hasSeedableData := pendingCount > 0 || seedableCount > 0
	shouldSeed := wantsSeeding && hasSeedableData &&
		!(st.SeedRatio > 0 && finalRatio >= st.SeedRatio) &&
		!(st.SeedTime > 0 && baseSeedSec >= int64(st.SeedTime)*60)

	displayTotal := totalBytes
	if displayTotal == 0 && seedableBytes > 0 {
		displayTotal = seedableBytes
	}

	d.mu.Lock()
	if cur, exists := d.jobs[id]; exists {
		for _, h := range handles {
			paths := make([]string, 0, len(h.targets))
			for _, tg := range h.targets {
				paths = append(paths, tg.dest)
			}
			cur.status.Groups[h.groupIdx].SavedPaths = paths
		}
		cur.status.Torrents = finalProgs
		cur.status.TotalBytes = displayTotal
		cur.status.CompletedBytes = displayTotal
		cur.status.UploadedBytes = finalUp
		cur.status.Ratio = finalRatio
		cur.status.Percent = 100
		cur.status.RateBytesPerS = 0
		if shouldSeed {
			cur.status.State = JobSeeding
		} else {
			cur.status.State = JobCompleted
			cur.status.UploadRateBPS = 0
			cur.status.ActivePeers = 0
			cur.status.ConnectedSeeders = 0
		}
		cur.status.UpdatedAt = finalNow
		_ = d.saveLedgerLocked()
	}
	d.mu.Unlock()

	if shouldSeed {
		d.logger.Info("job_seeding", "job_id", id, "target_ratio", st.SeedRatio, "max_minutes", st.SeedTime)
		seedStart := time.Now()
		lastSave := seedStart
		ticker := time.NewTicker(1 * time.Second)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case tickNow := <-ticker.C:
				_, uploaded, _, upRate, peers, seeders, torProgs, _ := buildTelemetry(tickNow)
				var ratio float64
				if ratioDenom > 0 {
					ratio = float64(uploaded) / float64(ratioDenom)
				}
				elapsedSec := baseSeedSec + int64(tickNow.Sub(seedStart).Seconds())

				reachedRatio := st.SeedRatio > 0 && ratio >= st.SeedRatio
				reachedTime := st.SeedTime > 0 && elapsedSec >= int64(st.SeedTime)*60

				d.mu.Lock()
				if cur, exists := d.jobs[id]; exists && cur.status.State == JobSeeding {
					cur.status.UploadedBytes = uploaded
					cur.status.Ratio = ratio
					cur.status.SeedElapsedSec = elapsedSec
					cur.status.UploadRateBPS = upRate
					cur.status.ActivePeers = peers
					cur.status.ConnectedSeeders = seeders
					cur.status.Torrents = torProgs
					cur.status.UpdatedAt = tickNow
					if reachedRatio || reachedTime {
						cur.status.State = JobCompleted
						cur.status.UploadRateBPS = 0
						cur.status.ActivePeers = 0
						cur.status.ConnectedSeeders = 0
						_ = d.saveLedgerLocked()
					} else if tickNow.Sub(lastSave) >= 15*time.Second {
						_ = d.saveLedgerLocked()
						lastSave = tickNow
					}
				}
				d.mu.Unlock()

				if reachedRatio {
					d.logger.Info("job_seed_ratio_reached", "job_id", id, "ratio", ratio, "target_ratio", st.SeedRatio)
					goto seedFinished
				}
				if reachedTime {
					d.logger.Info("job_seed_time_reached", "job_id", id, "elapsed_sec", elapsedSec, "max_minutes", st.SeedTime)
					goto seedFinished
				}
			}
		}
	}
seedFinished:
	completedCleanly = true
	d.logger.Info("job_completed", "job_id", id, "bytes", totalBytes)
}

func (d *Daemon) failJob(id, msg string) {
	d.logger.Error("job_failed", "job_id", id, "error", msg)
	d.mu.Lock()
	defer d.mu.Unlock()
	if cur, exists := d.jobs[id]; exists {
		cur.status.State = JobFailed
		cur.status.Error = msg
		cur.status.RateBytesPerS = 0
		cur.status.UploadRateBPS = 0
		cur.status.ActivePeers = 0
		cur.status.ConnectedSeeders = 0
		cur.status.UpdatedAt = time.Now()
		_ = d.saveLedgerLocked()
	}
}

func writeHTTPJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
