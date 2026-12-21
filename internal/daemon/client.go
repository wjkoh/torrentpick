package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/wjkoh/torrentpick/internal/index"
)

// Client communicates with a local torrentpick daemon over its Unix domain socket.
type Client struct {
	stateDir   string
	socketPath string
	httpClient *http.Client
}

// SpawnOptions configures an auto-started background daemon process.
type SpawnOptions struct {
	ListenPort int
	MaxConns   int
	NoUpload   bool
}

// NewClient constructs a Client pointing at stateDir (or DefaultStateDir if empty).
func NewClient(stateDir string) *Client {
	if stateDir == "" {
		stateDir = DefaultStateDir()
	}
	sock := SocketPath(stateDir)
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "unix", sock)
		},
	}
	return &Client{
		stateDir:   stateDir,
		socketPath: sock,
		httpClient: &http.Client{Transport: tr, Timeout: 15 * time.Second},
	}
}

// SocketPath returns the Unix socket path targeted by this client.
func (c *Client) SocketPath() string {
	return c.socketPath
}

// Probe checks whether a daemon is healthy and reachable for stateDir.
func Probe(stateDir string) (*HealthStatus, error) {
	return NewClient(stateDir).Health()
}

// EnsureDaemon connects to an already-running daemon or spawns a detached
// background `torrentpick daemon` process that survives closing the UI or SSH.
func EnsureDaemon(stateDir string, opts SpawnOptions) (*Client, *HealthStatus, bool, error) {
	if stateDir == "" {
		stateDir = DefaultStateDir()
	}
	absState, err := filepath.Abs(stateDir)
	if err != nil {
		return nil, nil, false, err
	}
	c := NewClient(absState)
	if h, err := c.Health(); err == nil {
		return c, h, false, nil
	}

	if err := os.MkdirAll(absState, 0o755); err != nil {
		return nil, nil, false, fmt.Errorf("create daemon state dir: %w", err)
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, nil, false, fmt.Errorf("locate executable: %w", err)
	}

	logPath := filepath.Join(absState, "daemon.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, nil, false, fmt.Errorf("open daemon log: %w", err)
	}

	args := []string{"daemon", "--state-dir", absState}
	if opts.ListenPort > 0 {
		args = append(args, "--port", fmt.Sprintf("%d", opts.ListenPort))
	}
	if opts.MaxConns > 0 {
		args = append(args, "--max-conns", fmt.Sprintf("%d", opts.MaxConns))
	}
	if opts.NoUpload {
		args = append(args, "--no-upload")
	}

	cmd := exec.Command(exe, args...)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.Stdin = nil
	cmd.SysProcAttr = detachSysProcAttr()
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return nil, nil, false, fmt.Errorf("spawn background daemon: %w", err)
	}
	_ = logFile.Close()
	_ = cmd.Process.Release()

	deadline := time.Now().Add(5 * time.Second)
	for {
		if h, err := c.Health(); err == nil {
			return c, h, true, nil
		}
		if time.Now().After(deadline) {
			return nil, nil, false, fmt.Errorf("background daemon did not start within 5s (see %s)", logPath)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (c *Client) doJSON(method, reqPath string, reqBody any, respOut any) error {
	var body io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, "http://unix"+reqPath, body)
	if err != nil {
		return err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		var er index.ErrorResult
		if json.Unmarshal(raw, &er) == nil && er.Error != "" {
			return errors.New(er.Error)
		}
		return fmt.Errorf("daemon HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if respOut != nil && len(bytes.TrimSpace(raw)) > 0 {
		return json.Unmarshal(raw, respOut)
	}
	return nil
}

// Health queries GET /v1/health.
func (c *Client) Health() (*HealthStatus, error) {
	var hs HealthStatus
	if err := c.doJSON(http.MethodGet, "/v1/health", nil, &hs); err != nil {
		return nil, err
	}
	return &hs, nil
}

// GetSession retrieves the last saved interactive session (or job-derived catalog) via GET /v1/session.
func (c *Client) GetSession() (*Session, error) {
	var s Session
	if err := c.doJSON(http.MethodGet, "/v1/session", nil, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

// SaveSession persists the active interactive workspace via PUT /v1/session.
func (c *Client) SaveSession(s Session) (*Session, error) {
	var out Session
	if err := c.doJSON(http.MethodPut, "/v1/session", s, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DebugStatus returns the raw anacrolix/torrent status dump from GET /v1/debug.
func (c *Client) DebugStatus() (string, error) {
	req, err := http.NewRequest(http.MethodGet, "http://unix/v1/debug", nil)
	if err != nil {
		return "", err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("daemon HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return string(raw), nil
}

// ListJobs queries GET /v1/jobs.
func (c *Client) ListJobs() ([]JobStatus, error) {
	var jobs []JobStatus
	if err := c.doJSON(http.MethodGet, "/v1/jobs", nil, &jobs); err != nil {
		return nil, err
	}
	return jobs, nil
}

// GetJob queries GET /v1/jobs/{id}.
func (c *Client) GetJob(id string) (*JobStatus, error) {
	var job JobStatus
	if err := c.doJSON(http.MethodGet, "/v1/jobs/"+url.PathEscape(id), nil, &job); err != nil {
		return nil, err
	}
	return &job, nil
}

// SubmitJob submits a new download job via POST /v1/jobs.
func (c *Client) SubmitJob(req SubmitJobRequest) (*JobStatus, error) {
	var job JobStatus
	if err := c.doJSON(http.MethodPost, "/v1/jobs", req, &job); err != nil {
		return nil, err
	}
	return &job, nil
}

// PauseJob pauses an active job via POST /v1/jobs/{id}/pause.
func (c *Client) PauseJob(id string) (*JobStatus, error) {
	var job JobStatus
	if err := c.doJSON(http.MethodPost, "/v1/jobs/"+url.PathEscape(id)+"/pause", nil, &job); err != nil {
		return nil, err
	}
	return &job, nil
}

// ResumeJob resumes a paused or failed job via POST /v1/jobs/{id}/resume.
func (c *Client) ResumeJob(id string) (*JobStatus, error) {
	var job JobStatus
	if err := c.doJSON(http.MethodPost, "/v1/jobs/"+url.PathEscape(id)+"/resume", nil, &job); err != nil {
		return nil, err
	}
	return &job, nil
}

// DeleteJob removes one job via DELETE /v1/jobs/{id}.
func (c *Client) DeleteJob(id string) error {
	return c.doJSON(http.MethodDelete, "/v1/jobs/"+url.PathEscape(id), nil, nil)
}

// DeleteJobsByState removes matching jobs ("completed" or "all") via DELETE /v1/jobs?state=...
func (c *Client) DeleteJobsByState(state string) ([]string, error) {
	var resp struct {
		Deleted []string `json:"deleted"`
	}
	if err := c.doJSON(http.MethodDelete, "/v1/jobs?state="+url.QueryEscape(state), nil, &resp); err != nil {
		return nil, err
	}
	return resp.Deleted, nil
}

// Shutdown requests graceful daemon termination via POST /v1/shutdown.
func (c *Client) Shutdown() error {
	return c.doJSON(http.MethodPost, "/v1/shutdown", nil, nil)
}
