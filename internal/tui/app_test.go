package tui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/wjkoh/torrentpick/internal/daemon"
	"github.com/wjkoh/torrentpick/internal/index"
	"github.com/wjkoh/torrentpick/internal/testutil"
)

func sampleEntries() []index.Entry {
	return []index.Entry{
		{
			ID:          "0:1",
			TorrentPath: "/archives/OpenClimate_2026.torrent",
			TorrentName: "OpenClimate_2026",
			Index:       1,
			Path:        "OpenClimate_2026/global/surface_temperature_daily_station_observations_1950_2026_v3.parquet",
			SizeLabel:   "412.50 MiB",
			SizeBytes:   412 * 1024 * 1024,
		},
		{
			ID:          "0:2",
			TorrentPath: "/archives/OpenClimate_2026.torrent",
			TorrentName: "OpenClimate_2026",
			Index:       2,
			Path:        "OpenClimate_2026/global/surface_temperature_demo.parquet",
			SizeLabel:   "14.20 MiB",
			SizeBytes:   14 * 1024 * 1024,
		},
		{
			ID:          "1:1",
			TorrentPath: "/archives/Sintel_archive.torrent",
			TorrentName: "Sintel_archive",
			Index:       1,
			Path:        "Sintel_meta.xml",
			SizeLabel:   "1.32 KiB",
			SizeBytes:   1350,
		},
		{
			ID:          "1:2",
			TorrentPath: "/archives/Sintel_archive.torrent",
			TorrentName: "Sintel_archive",
			Index:       2,
			Path:        "Sintel.2010.1080p.mkv",
			SizeLabel:   "980.00 MiB",
			SizeBytes:   980 * 1024 * 1024,
		},
	}
}

func makeCatalogEntries(count int) []index.Entry {
	groups := []string{"climate", "ocean", "genomics", "astronomy"}
	out := make([]index.Entry, 0, count)
	for i := 0; i < count; i++ {
		grp := groups[i%len(groups)]
		out = append(out, index.Entry{
			ID:          fmt.Sprintf("%d:%d", i%len(groups), (i/len(groups))+1),
			TorrentPath: fmt.Sprintf("/archives/%s_2026.torrent", grp),
			TorrentName: grp + "_2026",
			Index:       (i / len(groups)) + 1,
			Path:        fmt.Sprintf("%s/batch_%02d/%s_dataset_%03d.parquet", grp, i/10, grp, i),
			SizeLabel:   fmt.Sprintf("%d.00 MiB", 10+i),
			SizeBytes:   int64(10+i) * 1024 * 1024,
		})
	}
	return out
}

func sendKey(m appModel, msg tea.KeyMsg) (appModel, tea.Cmd) {
	updated, cmd := m.Update(msg)
	return updated.(appModel), cmd
}

func typeQuery(m appModel, q string) appModel {
	for _, r := range q {
		if r == ' ' {
			m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeySpace})
		} else {
			m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		}
	}
	return m
}

func assertWidthFits(t *testing.T, view string, maxWidth int) {
	t.Helper()
	for idx, line := range strings.Split(view, "\n") {
		if w := lipgloss.Width(line); w > maxWidth {
			t.Errorf("line %d width %d exceeds terminal width %d: %q", idx, w, maxWidth, line)
		}
	}
}

func TestAppStandaloneSelectionPinningAndSearch(t *testing.T) {
	m := newAppModel(sampleEntries(), PickerConfig{OutDir: "/tmp/out"}, nil, nil)
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyTab})
	if len(m.selectedEntries()) != 1 || m.selectedEntries()[0].ID != "0:1" {
		t.Fatalf("expected 0:1 selected, got %+v", m.selectedEntries())
	}

	m = typeQuery(m, "sintel")
	if len(m.rows) != 3 {
		t.Fatalf("expected 1 pinned + 2 sintel rows, got %d", len(m.rows))
	}
	if m.rows[0].kind != rowSelected || m.entries[m.rows[0].entryIdx].ID != "0:1" {
		t.Fatalf("expected pinned 0:1 at top regardless of search, got %+v", m.rows[0])
	}

	view := m.View()
	assertWidthFits(t, view, m.width)
	if !strings.Contains(view, "[x]") || !strings.Contains(view, "SELECTED") || !strings.Contains(view, "FILES") {
		t.Errorf("expected borderless SELECTED and FILES sections:\n%s", view)
	}
	// Full long filename must remain readable from start to end.
	if !strings.Contains(view, "surface_temperature_daily_station_observations") || !strings.Contains(view, "_v3.parquet") {
		t.Error("expected full long filename to remain readable")
	}

	// Ctrl+U clears search; Ctrl+S cycles sort.
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyCtrlU})
	if m.query != "" {
		t.Fatalf("expected empty query after Ctrl+U, got %q", m.query)
	}
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyCtrlS})
	if m.sortBy != sortNameAsc {
		t.Fatalf("expected sortNameAsc, got %v", m.sortBy)
	}
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyCtrlS})
	if m.sortBy != sortSizeDesc || m.entries[m.filteredIdx[0]].ID != "1:2" {
		t.Fatalf("expected largest item 1:2 first under sortSizeDesc")
	}

	// Test !exclude token matching and Ctrl+W.
	m = typeQuery(m, "surface !demo")
	if len(m.filteredIdx) != 0 {
		t.Fatalf("expected 0 unpinned matches for 'surface !demo', got %d", len(m.filteredIdx))
	}
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyCtrlW})
	if strings.TrimSpace(m.query) != "surface" {
		t.Fatalf("expected query 'surface' after Ctrl+W, got %q", m.query)
	}

	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyCtrlU})
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyCtrlA})
	if len(m.selectedEntries()) != 4 {
		t.Fatalf("expected all 4 entries selected after Ctrl+A, got %d", len(m.selectedEntries()))
	}
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyCtrlX})
	if len(m.selectedEntries()) != 0 {
		t.Fatalf("expected 0 entries after Ctrl+X, got %d", len(m.selectedEntries()))
	}

	m, cmd := sendKey(m, tea.KeyMsg{Type: tea.KeyEnter})
	if !m.confirmed || len(m.selectedEntries()) != 1 || cmd == nil {
		t.Fatalf("expected Enter to confirm highlighted row")
	}
}

func TestAppTransfersOnlyModeAndExpandableFiles(t *testing.T) {
	dc := daemon.NewClient(t.TempDir())
	health := &daemon.HealthStatus{PID: 4242, ListenPort: 51413, ActiveJobs: 1, TotalJobs: 2}
	m := newAppModel(nil, PickerConfig{}, dc, health)
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 96, Height: 24})
	m = updated.(appModel)

	m.applyDaemonSnapshot(health, []daemon.JobStatus{
		{
			ID:               "job-1",
			State:            daemon.JobDownloading,
			OutDir:           "/Users/you/downloads",
			SelectedCount:    2,
			CompletedBytes:   150 * 1024 * 1024,
			TotalBytes:       500 * 1024 * 1024,
			Percent:          30.0,
			RateBytesPerS:    6_200_000,
			UploadRateBPS:    420_000,
			ActivePeers:      18,
			ConnectedSeeders: 4,
			Groups: []index.Group{{
				TorrentName: "OpenClimate_2026",
				Files: []string{
					"datasets/global_surface_temperature_daily_1950_2026_v3.parquet",
					"datasets/ocean_salinity_profiles_1980_2026_v2.parquet",
				},
			}},
			Torrents: []daemon.TorrentProgress{{
				TorrentName: "OpenClimate_2026",
				SharedJobs:  2,
				Percent:     30.0,
				Files: []daemon.FileProgress{
					{Index: 1, Path: "datasets/global_surface_temperature_daily_1950_2026_v3.parquet", CompletedBytes: 150 * 1024 * 1024, TotalBytes: 300 * 1024 * 1024, Percent: 50.0},
					{Index: 2, Path: "datasets/ocean_salinity_profiles_1980_2026_v2.parquet", CompletedBytes: 0, TotalBytes: 200 * 1024 * 1024, Percent: 0},
				},
			}},
		},
		{
			ID:            "job-2",
			State:         daemon.JobCompleted,
			OutDir:        "/Users/you/downloads",
			SelectedCount: 1,
			TotalBytes:    1352,
			Percent:       100,
			Groups: []index.Group{{
				TorrentName: "Sintel_archive",
				Files:       []string{"Sintel_meta.xml"},
			}},
		},
	})

	viewCollapsed := m.View()
	assertWidthFits(t, viewCollapsed, m.width)
	if strings.Contains(viewCollapsed, "FILES (") || strings.Contains(viewCollapsed, "> ") {
		t.Error("transfers-only mode should not render search bar or FILES section")
	}
	if !strings.Contains(viewCollapsed, "TRANSFERS (2)") {
		t.Errorf("expected TRANSFERS (2) header:\n%s", viewCollapsed)
	}

	// Press 'v' to expand multi-file breakdown inline.
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'v'}})
	viewExpanded := m.View()
	assertWidthFits(t, viewExpanded, m.width)
	if !strings.Contains(viewExpanded, "(shared x2)") || !strings.Contains(viewExpanded, "ocean_salinity_profiles") {
		t.Errorf("expected expanded per-file breakdown:\n%s", viewExpanded)
	}

	// Press 'j' to move to job-2, 'q' to open quit confirmation modal, 'q' again to detach.
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}})
	if m.cursor != 1 {
		t.Fatalf("expected cursor 1 after 'j', got %d", m.cursor)
	}
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'q'}})
	if !m.confirmQuit {
		t.Fatal("expected 'q' in transfers-only mode to open quit modal")
	}
	m, cmd := sendKey(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'q'}})
	if !m.confirmed || m.stopDaemonOnEnd || cmd == nil {
		t.Fatal("expected second 'q' to detach UI leaving daemon running")
	}
}

func TestAppLiveModeQuitModalAndTypingQ(t *testing.T) {
	dc := daemon.NewClient(t.TempDir())
	health := &daemon.HealthStatus{PID: 4242, ListenPort: 51413, ActiveJobs: 1, TotalJobs: 1}
	entries := sampleEntries()
	m := newAppModel(entries, PickerConfig{OutDir: "/tmp/out"}, dc, health)
	m.applyDaemonSnapshot(health, []daemon.JobStatus{{
		ID:            "job-1",
		State:         daemon.JobDownloading,
		OutDir:        "/tmp/out",
		SelectedCount: 1,
		Percent:       42.5,
		RateBytesPerS: 4_500_000,
		ActivePeers:   12,
		Groups: []index.Group{{
			TorrentPath: entries[0].TorrentPath,
			TorrentName: entries[0].TorrentName,
			Indices:     []int{1},
			Files:       []string{entries[0].Path},
		}},
	}})

	// Typing 'q' mid-query appends to search, never opens quit modal.
	m = typeQuery(m, "sq")
	if m.confirmQuit || m.query != "sq" {
		t.Fatalf("typing 'q' inside query must not trigger quit, confirm=%v query=%q", m.confirmQuit, m.query)
	}

	// Clear query and press 'q' -> opens centered detach modal.
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyCtrlU})
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'q'}})
	if !m.confirmQuit {
		t.Fatal("expected bare 'q' on empty query to open quit modal")
	}
	modalView := m.View()
	if !strings.Contains(modalView, "Detach from torrentpick?") || !strings.Contains(modalView, "torrentpick daemon --stop") {
		t.Errorf("unexpected modal content:\n%s", modalView)
	}
	// Dismiss with other key, then detach with double Esc.
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'x'}})
	if m.confirmQuit || m.confirmed {
		t.Fatal("expected other key to dismiss modal")
	}
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyEsc})
	m, cmd := sendKey(m, tea.KeyMsg{Type: tea.KeyEsc})
	if !m.confirmed || m.stopDaemonOnEnd || cmd == nil {
		t.Fatal("expected double Esc to detach UI")
	}
}

func TestAppPinnedVisibilityAcrossRepeatedSearchAndScrollLoops(t *testing.T) {
	entries := makeCatalogEntries(48)
	m := newAppModel(entries, PickerConfig{OutDir: "/tmp/out"}, nil, nil)
	m.width = 108
	m.height = 28

	assertInvariants := func(step string, mustSeePinned []string) {
		t.Helper()
		view := m.View()
		assertWidthFits(t, view, m.width)
		if !strings.Contains(view, "▸") {
			t.Fatalf("%s: cursor marker '▸' missing", step)
		}
		if len(mustSeePinned) > 0 {
			if !strings.Contains(view, "SELECTED") {
				t.Fatalf("%s: SELECTED header disappeared!\n%s", step, view)
			}
			for _, name := range mustSeePinned {
				if !strings.Contains(view, name) {
					t.Fatalf("%s: pinned file %q disappeared!\n%s", step, name, view)
				}
			}
		}
	}

	var pinnedNames []string
	for round, q := range []string{"climate", "ocean", "genomics", "astronomy"} {
		m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyCtrlU})
		m = typeQuery(m, q)
		assertInvariants(fmt.Sprintf("round %d query %q", round, q), pinnedNames)

		for step := 0; step < 9; step++ {
			m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyDown})
			assertInvariants(fmt.Sprintf("round %d down #%d", round, step+1), pinnedNames)
		}
		for step := 0; step < 4; step++ {
			m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyUp})
			assertInvariants(fmt.Sprintf("round %d up #%d", round, step+1), pinnedNames)
		}

		curEntry := m.entries[m.rows[m.cursor].entryIdx]
		_, fname := index.SplitPath(curEntry.Path)
		m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyTab})
		if len(pinnedNames) < 3 {
			pinnedNames = append(pinnedNames, fname)
		}
		assertInvariants(fmt.Sprintf("round %d after pin %s", round, fname), pinnedNames)

		for step := 0; step < 12; step++ {
			m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyUp})
		}
		if m.cursor != 0 {
			t.Fatalf("round %d: expected cursor 0, got %d", round, m.cursor)
		}

		// Zero-match query keeps pinned items visible.
		m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyCtrlU})
		m = typeQuery(m, "zzzz_no_match_xyz")
		assertInvariants(fmt.Sprintf("round %d zero-match", round), pinnedNames)
	}
}

func TestAppLiveModeEndToEndWithDaemon(t *testing.T) {
	swarm := testutil.NewLocalSwarm(t)
	defer swarm.Close()

	stateDir := filepath.Join(t.TempDir(), "state")
	outDir := filepath.Join(t.TempDir(), "out")
	d, err := daemon.New(daemon.Config{StateDir: stateDir, LogLevel: "off"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = d.Start(ctx) }()

	dc := daemon.NewClient(stateDir)
	deadline := time.Now().Add(5 * time.Second)
	var health *daemon.HealthStatus
	for {
		if h, err := dc.Health(); err == nil {
			health = h
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("daemon failed to start")
		}
		time.Sleep(25 * time.Millisecond)
	}

	torrents, err := index.CollectTorrents([]string{swarm.TorrentDir})
	if err != nil {
		t.Fatal(err)
	}
	entries, err := index.IndexTorrents(torrents)
	if err != nil {
		t.Fatal(err)
	}

	m := newAppModel(entries, PickerConfig{OutDir: outDir, SkipExisting: true}, dc, health)

	// Start download via TAB.
	m, cmd := sendKey(m, tea.KeyMsg{Type: tea.KeyTab})
	if cmd == nil {
		t.Fatal("expected TAB to return submit cmd")
	}
	updated, pollCmd := m.Update(cmd())
	m = updated.(appModel)
	if !strings.Contains(m.notice, "Started") {
		t.Fatalf("expected Started notice, got %q", m.notice)
	}
	if pollCmd != nil {
		updated, _ = m.Update(pollCmd())
		m = updated.(appModel)
	}
	if m.pinnedCount() != 1 {
		t.Fatalf("expected 1 pinned live transfer, got %d", m.pinnedCount())
	}

	// Wait for completion, verify [✓], then clear via Ctrl+K.
	waitDeadline := time.Now().Add(20 * time.Second)
	for {
		updated, _ = m.Update(m.pollDaemonCmd()())
		m = updated.(appModel)
		if len(m.jobs) == 1 && m.jobs[0].State == daemon.JobCompleted {
			break
		}
		if time.Now().After(waitDeadline) {
			t.Fatalf("timed out waiting for live TUI job completion: %+v", m.jobs)
		}
		time.Sleep(50 * time.Millisecond)
	}

	view := m.View()
	assertWidthFits(t, view, m.width)
	if !strings.Contains(view, "[✓]") || !strings.Contains(view, "TRANSFERS") {
		t.Errorf("expected [✓] and TRANSFERS in live view:\n%s", view)
	}

	m, clearCmd := sendKey(m, tea.KeyMsg{Type: tea.KeyCtrlK})
	if clearCmd == nil {
		t.Fatal("expected Ctrl+K to return clear cmd")
	}
	updated, pollCmd = m.Update(clearCmd())
	m = updated.(appModel)
	if pollCmd != nil {
		updated, _ = m.Update(pollCmd())
		m = updated.(appModel)
	}
	if len(m.jobs) != 0 {
		t.Fatalf("expected 0 jobs after Ctrl+K clear, got %d", len(m.jobs))
	}
}

func TestAppNarrowTerminalWidthClamping(t *testing.T) {
	m := newAppModel(sampleEntries(), PickerConfig{OutDir: "/tmp/out"}, nil, nil)
	for _, w := range []int{60, 74, 96, 128} {
		updated, _ := m.Update(tea.WindowSizeMsg{Width: w, Height: 22})
		m = updated.(appModel)
		assertWidthFits(t, m.View(), w)
	}
}

func TestAppSeedingPausedFailedStatesAndHelpers(t *testing.T) {
	dc := daemon.NewClient(t.TempDir())
	health := &daemon.HealthStatus{PID: 99, ListenPort: 51413, ActiveJobs: 2, TotalJobs: 4}
	m := newAppModel(nil, PickerConfig{}, dc, health)
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 92, Height: 26})
	m = updated.(appModel)

	// Empty transfers view.
	emptyView := m.View()
	assertWidthFits(t, emptyView, m.width)
	if !strings.Contains(emptyView, "No transfers in daemon") {
		t.Errorf("expected empty transfers hint:\n%s", emptyView)
	}

	m.applyDaemonSnapshot(health, []daemon.JobStatus{
		{
			ID:             "job-1",
			State:          daemon.JobSeeding,
			TotalBytes:     100 * 1024 * 1024,
			CompletedBytes: 100 * 1024 * 1024,
			Ratio:          12.5,
			SeedRatio:      20.0,
			SeedTime:       120,
			SeedElapsedSec: 600,
			UploadRateBPS:  1_200_000,
			ActivePeers:    3,
			Groups:         []index.Group{{TorrentName: "OpenClimate_2026", Files: []string{"climate_long_dataset_name.parquet"}}},
		},
		{
			ID:         "job-2",
			State:      daemon.JobPaused,
			Percent:    45,
			TotalBytes: 50 * 1024 * 1024,
			Groups:     []index.Group{{TorrentName: "Ocean", Files: []string{"a.bin", "b.bin"}}},
		},
		{
			ID:         "job-3",
			State:      daemon.JobFailed,
			TotalBytes: 1024,
			Error:      "disk full",
			Groups:     []index.Group{{TorrentName: "Broken"}},
		},
	})

	view := m.View()
	assertWidthFits(t, view, m.width)
	if !strings.Contains(view, "[↑12.5x]") || !strings.Contains(view, "saved · seeding") {
		t.Errorf("expected seeding badge and line-2 stats:\n%s", view)
	}
	if !strings.Contains(view, "paused") || !strings.Contains(view, "error: disk full") {
		t.Errorf("expected paused and failed rows:\n%s", view)
	}

	// Navigation keys: Mouse wheel, PgUp, PgDn, Home, End, Left, Right, Space.
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyPgDown})
	if m.cursor != 2 {
		t.Fatalf("expected cursor 2 after PgDown, got %d", m.cursor)
	}
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyHome})
	if m.cursor != 0 {
		t.Fatalf("expected cursor 0 after Home, got %d", m.cursor)
	}
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyEnd})
	if m.cursor != 2 {
		t.Fatalf("expected cursor 2 after End, got %d", m.cursor)
	}
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyPgUp})
	if m.cursor != 0 {
		t.Fatalf("expected cursor 0 after PgUp, got %d", m.cursor)
	}
	updated, _ = m.Update(tea.MouseMsg{Button: tea.MouseButtonWheelDown})
	m = updated.(appModel)
	if m.cursor != 1 {
		t.Fatalf("expected cursor 1 after wheel down, got %d", m.cursor)
	}
	updated, _ = m.Update(tea.MouseMsg{Button: tea.MouseButtonWheelUp})
	m = updated.(appModel)
	if m.cursor != 0 {
		t.Fatalf("expected cursor 0 after wheel up, got %d", m.cursor)
	}

	// Poll / Action error handling + Init + liveTickMsg.
	if cmd := m.Init(); cmd == nil {
		t.Fatal("expected Init to return tick cmd in live mode")
	}
	updated, tickCmd := m.Update(liveTickMsg(time.Now()))
	m = updated.(appModel)
	if tickCmd == nil {
		t.Fatal("expected liveTickMsg to schedule poll+tick")
	}
	updated, _ = m.Update(livePollMsg{err: errors.New("socket closed")})
	m = updated.(appModel)
	if !strings.Contains(m.notice, "daemon poll error") {
		t.Fatalf("expected poll error notice, got %q", m.notice)
	}
	updated, _ = m.Update(liveActionMsg{err: errors.New("boom")})
	m = updated.(appModel)
	if !strings.Contains(m.notice, "error: boom") {
		t.Fatalf("expected action error notice, got %q", m.notice)
	}

	// Helper edge cases.
	for _, sm := range []sortMode{sortDefault, sortNameAsc, sortSizeDesc, sortSizeAsc, sortMode(99)} {
		if sm.Label() == "" {
			t.Errorf("empty Label for sortMode %d", sm)
		}
	}
	if got := truncateFront("abcdef", 0); got != "" {
		t.Errorf("truncateFront(0) = %q", got)
	}
	if got := truncateFront("abcdef", 2); got != "ef" {
		t.Errorf("truncateFront(2) = %q", got)
	}
	if got := truncateRight("abcdef", 0); got != "" {
		t.Errorf("truncateRight(0) = %q", got)
	}
	if got := truncateRight("abcdef", 1); got != "a" {
		t.Errorf("truncateRight(1) = %q, want 'a'", got)
	}
	if got := truncateRight("abcdef", 4); got != "abc…" {
		t.Errorf("truncateRight(4) = %q", got)
	}
	if got := formatDurationShort(0); got != "0m" {
		t.Errorf("formatDurationShort(0) = %q", got)
	}
	if got := formatDurationShort(30 * time.Second); got != "1m" {
		t.Errorf("formatDurationShort(30s) = %q", got)
	}
	if got := formatDurationShort(2 * time.Hour); got != "2h" {
		t.Errorf("formatDurationShort(2h) = %q", got)
	}
	if got := formatDurationShort(2*time.Hour + 15*time.Minute); got != "2h15m" {
		t.Errorf("formatDurationShort(2h15m) = %q", got)
	}
	if got := formatDurationShort(72 * time.Hour); got != "3d" {
		t.Errorf("formatDurationShort(72h) = %q", got)
	}
	if got := formatDurationShort(75 * time.Hour); got != "3d3h" {
		t.Errorf("formatDurationShort(75h) = %q", got)
	}
	_ = renderProgressBar(-5, 10)
	_ = renderProgressBar(150, 10)
	if lines := wrapText("abcdefghijklmnop", 4, 4); len(lines) < 2 {
		t.Errorf("expected wrapped lines, got %v", lines)
	}

	var buf bytes.Buffer
	printDetachSummary(&buf, m)
	if !strings.Contains(buf.String(), "Detached from torrentpick daemon") {
		t.Errorf("unexpected detach summary: %s", buf.String())
	}
	buf.Reset()
	m.stopDaemonOnEnd = true
	printDetachSummary(&buf, m)
	if !strings.Contains(buf.String(), "Stopped torrentpick daemon") {
		t.Errorf("unexpected stop summary: %s", buf.String())
	}
}

func TestAppLivePauseResumeRemoveAndStopDaemon(t *testing.T) {
	swarm := testutil.NewLocalSwarm(t)
	defer swarm.Close()

	stateDir := filepath.Join(t.TempDir(), "state")
	outDir := filepath.Join(t.TempDir(), "out")
	d, err := daemon.New(daemon.Config{StateDir: stateDir, LogLevel: "off"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- d.Start(ctx) }()

	dc := daemon.NewClient(stateDir)
	deadline := time.Now().Add(5 * time.Second)
	var health *daemon.HealthStatus
	for {
		if h, err := dc.Health(); err == nil {
			health = h
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("daemon failed to start")
		}
		time.Sleep(25 * time.Millisecond)
	}

	entries, err := index.IndexTorrents([]string{swarm.BundleBPath})
	if err != nil {
		t.Fatal(err)
	}
	m := newAppModel(entries, PickerConfig{OutDir: outDir, SeedRatio: 2.0, SeedTime: 60, SkipExisting: true}, dc, health)

	// Start via Ctrl+A batch submit.
	m, cmd := sendKey(m, tea.KeyMsg{Type: tea.KeyCtrlA})
	if cmd == nil {
		t.Fatal("expected Ctrl+A to return batch submit cmd")
	}
	updated, pollCmd := m.Update(cmd())
	m = updated.(appModel)
	if pollCmd != nil {
		updated, _ = m.Update(pollCmd())
		m = updated.(appModel)
	}

	// Wait until job enters seeding (or downloading), pause via Enter on transfer row, resume via Enter, remove via Ctrl+D.
	if len(m.jobs) != 1 {
		t.Fatalf("expected 1 job, got %d", len(m.jobs))
	}
	m.cursor = 0 // transfer row
	m, toggleCmd := sendKey(m, tea.KeyMsg{Type: tea.KeyEnter})
	if toggleCmd == nil {
		t.Fatal("expected Enter on active transfer to return pause cmd")
	}
	updated, pollCmd = m.Update(toggleCmd())
	m = updated.(appModel)
	if pollCmd != nil {
		updated, _ = m.Update(pollCmd())
		m = updated.(appModel)
	}
	if len(m.jobs) != 1 || m.jobs[0].State != daemon.JobPaused {
		t.Fatalf("expected paused job after Enter, got %+v", m.jobs)
	}

	// Resume via Tab on paused transfer.
	m, resumeCmd := sendKey(m, tea.KeyMsg{Type: tea.KeyTab})
	if resumeCmd == nil {
		t.Fatal("expected Tab on paused transfer to return resume cmd")
	}
	updated, pollCmd = m.Update(resumeCmd())
	m = updated.(appModel)
	if pollCmd != nil {
		updated, _ = m.Update(pollCmd())
		m = updated.(appModel)
	}

	// Remove via Ctrl+D.
	m, rmCmd := sendKey(m, tea.KeyMsg{Type: tea.KeyCtrlD})
	if rmCmd == nil {
		t.Fatal("expected Ctrl+D on transfer to return remove cmd")
	}
	updated, pollCmd = m.Update(rmCmd())
	m = updated.(appModel)
	if pollCmd != nil {
		updated, _ = m.Update(pollCmd())
		m = updated.(appModel)
	}
	if len(m.jobs) != 0 {
		t.Fatalf("expected 0 jobs after Ctrl+D remove, got %d", len(m.jobs))
	}

	// Open quit modal and press 'k' to stop daemon cleanly.
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyEsc})
	m, quitCmd := sendKey(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'k'}})
	if !m.stopDaemonOnEnd || quitCmd == nil {
		t.Fatal("expected 'k' in quit modal to stop daemon and quit")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("daemon.Start error after modal stop: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not exit after modal 'k'")
	}
}
