package tui

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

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

func sendKey(m pickerModel, msg tea.KeyMsg) (pickerModel, tea.Cmd) {
	updated, cmd := m.Update(msg)
	return updated.(pickerModel), cmd
}

func TestPickerStandaloneSelectionPinningAndSearch(t *testing.T) {
	m := newPickerModel(sampleEntries(), PickerConfig{OutDir: "/tmp/out"}, nil, nil)
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyTab})
	if len(m.selectedEntries()) != 1 || m.selectedEntries()[0].ID != "0:1" {
		t.Fatalf("expected 0:1 selected, got %+v", m.selectedEntries())
	}

	// Search for "sintel": pinned 0:1 must STAY pinned at row 0 above matching Sintel rows!
	for _, r := range "sintel" {
		m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	if len(m.rows) != 3 {
		t.Fatalf("expected 1 pinned + 2 sintel rows, got %d", len(m.rows))
	}
	if !m.rows[0].pinned || m.entries[m.rows[0].entryIdx].ID != "0:1" {
		t.Fatalf("expected pinned 0:1 at top regardless of search, got %+v", m.rows[0])
	}

	view := m.View()
	if !strings.Contains(view, "[x]") {
		t.Error("expected [x] badge in standalone view")
	}
	if !strings.Contains(view, "PINNED SELECTED") {
		t.Error("expected PINNED SELECTED header")
	}
	if !strings.Contains(view, "FILE INSPECTOR") || !strings.Contains(view, "DOWNLOAD QUEUE") {
		t.Error("expected split-pane right inspector and queue on wide terminal")
	}
	// Long filename must be wrapped and completely readable from start to end.
	if !strings.Contains(view, "surface_temperature_daily_station_observations") || !strings.Contains(view, "_v3.parquet") {
		t.Error("expected full long filename to remain readable without truncating end")
	}

	// Ctrl+U clears search; Ctrl+S cycles sort; Ctrl+A selects visible; Ctrl+X clears all.
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyCtrlU})
	if m.query != "" {
		t.Fatalf("expected empty query after Ctrl+U, got %q", m.query)
	}
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyCtrlS})
	if m.sortBy != sortNameAsc {
		t.Fatalf("expected sortNameAsc after Ctrl+S, got %v", m.sortBy)
	}
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyCtrlS})
	if m.sortBy != sortSizeDesc {
		t.Fatalf("expected sortSizeDesc, got %v", m.sortBy)
	}
	// First non-pinned row under Largest sort must be 980 MiB Sintel.2010.1080p.mkv.
	if m.entries[m.filteredIdx[0]].ID != "1:2" {
		t.Fatalf("expected largest item 1:2 first, got %s", m.entries[m.filteredIdx[0]].ID)
	}

	// Test !exclude token matching.
	for _, r := range "surface !demo" {
		if r == ' ' {
			m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeySpace})
		} else {
			m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		}
	}
	// 0:1 is pinned, 0:2 is excluded by !demo -> 0 unpinned matches.
	if len(m.filteredIdx) != 0 {
		t.Fatalf("expected 0 unpinned matches for 'surface !demo', got %d", len(m.filteredIdx))
	}

	// Ctrl+W deletes last word ("!demo").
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

	// Enter with no selection picks highlighted row and confirms.
	m, cmd := sendKey(m, tea.KeyMsg{Type: tea.KeyEnter})
	if !m.confirmed || len(m.selectedEntries()) != 1 || cmd == nil {
		t.Fatalf("expected Enter to confirm highlighted row, confirmed=%v sel=%d", m.confirmed, len(m.selectedEntries()))
	}
}

func TestPickerNavigationAndResponsiveNarrowLayout(t *testing.T) {
	m := newPickerModel(sampleEntries(), PickerConfig{OutDir: "/tmp/out"}, nil, nil)
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 74, Height: 22})
	m = updated.(pickerModel)

	view := m.View()
	if strings.Contains(view, "FILE INSPECTOR") {
		t.Error("expected narrow terminal (<92 cols) to hide right inspector pane")
	}

	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyDown})
	if m.cursor != 1 {
		t.Fatalf("expected cursor 1 after Down, got %d", m.cursor)
	}
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyEnd})
	if m.cursor != 3 {
		t.Fatalf("expected cursor 3 after End, got %d", m.cursor)
	}
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyHome})
	if m.cursor != 0 {
		t.Fatalf("expected cursor 0 after Home, got %d", m.cursor)
	}
	updated, _ = m.Update(tea.MouseMsg{Button: tea.MouseButtonWheelDown})
	m = updated.(pickerModel)
	if m.cursor != 1 {
		t.Fatalf("expected cursor 1 after wheel down, got %d", m.cursor)
	}
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyEsc})
	if !m.cancelled {
		t.Fatal("expected standalone Esc to cancel")
	}
}

func TestPickerLiveModeCenteredQuitModalAndTypingQ(t *testing.T) {
	dc := daemon.NewClient(t.TempDir())
	health := &daemon.HealthStatus{PID: 4242, ListenPort: 51413, ActiveJobs: 1, TotalJobs: 2}
	entries := sampleEntries()
	m := newPickerModel(entries, PickerConfig{OutDir: "/tmp/out"}, dc, health)
	m.applyDaemonSnapshot(health, []daemon.JobStatus{
		{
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
		},
	})

	// Typing "sql" must NOT trigger quit when 'q' is typed inside a non-empty search query!
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'s'}})
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'q'}})
	if m.confirmQuit {
		t.Fatal("typing 'q' while search is non-empty must append to search, not open quit modal")
	}
	if m.query != "sq" {
		t.Fatalf("expected query 'sq', got %q", m.query)
	}

	// Clear query and press 'q' -> opens centered quit confirmation modal.
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyCtrlU})
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'q'}})
	if !m.confirmQuit {
		t.Fatal("expected bare 'q' on empty search to open quit confirmation modal")
	}

	modalView := m.View()
	if !strings.Contains(modalView, "Quit torrentpick UI?") ||
		!strings.Contains(modalView, "torrentpick daemon --stop") ||
		!strings.Contains(modalView, "CONTINUE uninterrupted") {
		t.Errorf("quit modal missing expected guidance:\n%s", modalView)
	}

	// Verify modal is visually centered (has leading top padding and horizontal indentation).
	modalLines := strings.Split(modalView, "\n")
	if len(modalLines) < 20 || strings.TrimSpace(modalLines[0]) != "" {
		t.Errorf("expected centered modal with top blank padding, got first line %q", modalLines[0])
	}

	// Pressing another key dismisses modal without quitting.
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'x'}})
	if m.confirmQuit || m.confirmed {
		t.Fatal("expected non-confirm key to dismiss quit modal")
	}

	// Pressing Esc twice confirms UI detach while leaving daemon running.
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyEsc})
	if !m.confirmQuit {
		t.Fatal("expected Esc to open quit modal")
	}
	m, cmd := sendKey(m, tea.KeyMsg{Type: tea.KeyEsc})
	if !m.confirmed || m.stopDaemonOnEnd || cmd == nil {
		t.Fatalf("expected second Esc to detach UI only, confirmed=%v stopDaemon=%v", m.confirmed, m.stopDaemonOnEnd)
	}
}

func TestPickerLiveModeEndToEndWithDaemon(t *testing.T) {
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

	m := newPickerModel(entries, PickerConfig{OutDir: outDir, SkipExisting: true}, dc, health)

	// Press TAB on first entry -> returns liveActionCmd that submits job to daemon.
	m, cmd := sendKey(m, tea.KeyMsg{Type: tea.KeyTab})
	if cmd == nil {
		t.Fatal("expected TAB in live mode to return submit command")
	}
	msg := cmd()
	updated, pollCmd := m.Update(msg)
	m = updated.(pickerModel)
	if !strings.Contains(m.notice, "Downloading") {
		t.Fatalf("expected Downloading notice, got %q", m.notice)
	}
	if pollCmd != nil {
		updated, _ = m.Update(pollCmd())
		m = updated.(pickerModel)
	}
	if len(m.pinnedOrd) != 1 {
		t.Fatalf("expected 1 pinned live transfer after poll, got %d", len(m.pinnedOrd))
	}

	// Wait until job finishes via daemon polling, then test Ctrl+K clears completed jobs.
	waitDeadline := time.Now().Add(20 * time.Second)
	for {
		updated, _ = m.Update(m.pollDaemonCmd()())
		m = updated.(pickerModel)
		if len(m.jobs) == 1 && m.jobs[0].State == daemon.JobCompleted {
			break
		}
		if time.Now().After(waitDeadline) {
			t.Fatalf("timed out waiting for live TUI job completion: %+v", m.jobs)
		}
		time.Sleep(50 * time.Millisecond)
	}

	view := m.View()
	if !strings.Contains(view, "[✓]") || !strings.Contains(view, "LIVE DAEMON") {
		t.Errorf("expected completed [✓] badge in live view")
	}

	m, clearCmd := sendKey(m, tea.KeyMsg{Type: tea.KeyCtrlK})
	if clearCmd == nil {
		t.Fatal("expected Ctrl+K to return clear command")
	}
	updated, pollCmd = m.Update(clearCmd())
	m = updated.(pickerModel)
	if pollCmd != nil {
		updated, _ = m.Update(pollCmd())
		m = updated.(pickerModel)
	}
	if len(m.jobs) != 0 {
		t.Fatalf("expected 0 jobs after Ctrl+K clear, got %d", len(m.jobs))
	}
}

func TestTruncateFrontAndWrapText(t *testing.T) {
	if got := truncateFront("short", 10); got != "short" {
		t.Errorf("truncateFront short = %q", got)
	}
	if got := truncateFront("very/deep/nested/folder/name", 12); got != "…folder/name" {
		t.Errorf("truncateFront long = %q", got)
	}
	wrapped := wrapText("abcdefghijklmnopqrstuvwxyz", 10, 10)
	if len(wrapped) != 3 || strings.Join(wrapped, "") != "abcdefghijklmnopqrstuvwxyz" {
		t.Errorf("wrapText lossy: %v", wrapped)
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

func typeQuery(m pickerModel, q string) pickerModel {
	for _, r := range q {
		if r == ' ' {
			m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeySpace})
		} else {
			m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		}
	}
	return m
}

// TestPickerPinnedVisibilityAcrossRepeatedSearchAndScrollLoops reproduces the
// workflow of pinning a file, searching another file, scrolling down and up
// repeatedly across multiple loops, and verifies pinned files never disappear
// off the top of the viewport.
func TestPickerPinnedVisibilityAcrossRepeatedSearchAndScrollLoops(t *testing.T) {
	entries := makeCatalogEntries(48)
	m := newPickerModel(entries, PickerConfig{OutDir: "/tmp/out"}, nil, nil)
	m.width = 120
	m.height = 30

	assertInvariants := func(step string, mustSeePinned []string) {
		t.Helper()
		view := m.View()
		if !strings.Contains(view, "▸") {
			t.Fatalf("%s: cursor marker '▸' missing from View() (cursor=%d pinScroll=%d resScroll=%d)",
				step, m.cursor, m.pinnedScroll, m.resultScroll)
		}
		if len(mustSeePinned) > 0 {
			if !strings.Contains(view, "PINNED SELECTED") {
				t.Fatalf("%s: PINNED SELECTED header disappeared!\n%s", step, view)
			}
			for _, name := range mustSeePinned {
				if !strings.Contains(view, name) {
					t.Fatalf("%s: pinned file %q disappeared from View()! (cursor=%d pinScroll=%d resScroll=%d)\n%s",
						step, name, m.cursor, m.pinnedScroll, m.resultScroll, view)
				}
			}
		}
	}

	// Loop 1..4: search -> scroll deep down -> scroll up -> pin -> clear -> search another -> scroll down/up.
	queries := []string{"climate", "ocean", "genomics", "astronomy"}
	var pinnedNames []string

	for round, q := range queries {
		// Clear previous query and type a new query.
		m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyCtrlU})
		m = typeQuery(m, q)
		assertInvariants(fmt.Sprintf("round %d after typing %q", round, q), pinnedNames)

		// Move cursor down 9 times (forces deep scrolling inside RESULTS).
		for step := 0; step < 9; step++ {
			m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyDown})
			assertInvariants(fmt.Sprintf("round %d down #%d", round, step+1), pinnedNames)
		}

		// Move cursor up 4 times.
		for step := 0; step < 4; step++ {
			m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyUp})
			assertInvariants(fmt.Sprintf("round %d up #%d", round, step+1), pinnedNames)
		}

		// Pin the currently highlighted result.
		curEntry := m.entries[m.rows[m.cursor].entryIdx]
		_, fname := index.SplitPath(curEntry.Path)
		m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyTab})
		// Only require all pinned names simultaneously while they fit in the sticky cap (first 3 fit easily at h=30).
		if len(pinnedNames) < 3 {
			pinnedNames = append(pinnedNames, fname)
		}
		assertInvariants(fmt.Sprintf("round %d right after pinning %s", round, fname), pinnedNames)

		// Scroll up all the way to row 0 (entering PINNED section), then back down into RESULTS.
		for step := 0; step < 12; step++ {
			m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyUp})
		}
		if m.cursor != 0 {
			t.Fatalf("round %d: expected cursor 0 after scrolling up, got %d", round, m.cursor)
		}
		view := m.View()
		if !strings.Contains(view, "PINNED SELECTED") || !strings.Contains(view, "▸") {
			t.Fatalf("round %d: top of pinned section broken", round)
		}

		// Edit query using Backspace + Ctrl+W + new characters to verify every edit path keeps pinned visible.
		m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyBackspace})
		assertInvariants(fmt.Sprintf("round %d after backspace", round), pinnedNames)
		m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeySpace})
		m = typeQuery(m, "dataset")
		assertInvariants(fmt.Sprintf("round %d after space+dataset", round), pinnedNames)
		m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyCtrlW})
		assertInvariants(fmt.Sprintf("round %d after Ctrl+W", round), pinnedNames)

		// Search for a query with ZERO unpinned matches -> pinned items MUST stay visible!
		m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyCtrlU})
		m = typeQuery(m, "zzzz_no_match_xyz")
		assertInvariants(fmt.Sprintf("round %d zero-match query", round), pinnedNames)
	}

	// Stress test overflow: pin 8 more items (12 total) and verify sticky cap + pinned scrolling still shows results and cursor.
	m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyCtrlU})
	for i := 0; i < 8; i++ {
		pinCnt := m.pinnedCount()
		m.cursor = pinCnt
		m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyTab})
	}
	m = typeQuery(m, "dataset")
	view := m.View()
	if !strings.Contains(view, "PINNED SELECTED") || !strings.Contains(view, "showing ") || !strings.Contains(view, "RESULTS") {
		t.Fatalf("expected sticky pinned overflow indicator + visible RESULTS section:\n%s", view)
	}
	// Move cursor all the way up through all 12 pinned items and verify cursor stays visible on every single step.
	for step := 0; step < 15; step++ {
		m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyUp})
		if !strings.Contains(m.View(), "▸") {
			t.Fatalf("overflow up step %d: cursor disappeared (cursor=%d pinScroll=%d)", step, m.cursor, m.pinnedScroll)
		}
	}
}

// TestPickerLiveModePinnedNeverHidesOnSearchAndScroll verifies the exact same
// sticky pinned behavior in live daemon mode across periodic daemon poll ticks.
func TestPickerLiveModePinnedNeverHidesOnSearchAndScroll(t *testing.T) {
	entries := makeCatalogEntries(32)
	dc := daemon.NewClient(t.TempDir())
	health := &daemon.HealthStatus{PID: 1001, ListenPort: 51413, ActiveJobs: 2, TotalJobs: 2}
	m := newPickerModel(entries, PickerConfig{OutDir: "/tmp/out"}, dc, health)
	m.width = 120
	m.height = 30

	// Simulate 2 active pinned daemon jobs.
	pinned0 := entries[0]
	pinned1 := entries[5]
	_, name0 := index.SplitPath(pinned0.Path)
	_, name1 := index.SplitPath(pinned1.Path)

	jobs := []daemon.JobStatus{
		{
			ID:            "job-1",
			State:         daemon.JobDownloading,
			OutDir:        "/tmp/out",
			SelectedCount: 1,
			Percent:       35.0,
			RateBytesPerS: 2_500_000,
			ActivePeers:   8,
			Groups: []index.Group{{
				TorrentPath: pinned0.TorrentPath,
				TorrentName: pinned0.TorrentName,
				Indices:     []int{pinned0.Index},
				Files:       []string{pinned0.Path},
			}},
		},
		{
			ID:            "job-2",
			State:         daemon.JobCompleted,
			OutDir:        "/tmp/out",
			SelectedCount: 1,
			Percent:       100.0,
			Groups: []index.Group{{
				TorrentPath: pinned1.TorrentPath,
				TorrentName: pinned1.TorrentName,
				Indices:     []int{pinned1.Index},
				Files:       []string{pinned1.Path},
			}},
		},
	}
	m.applyDaemonSnapshot(health, jobs)

	for round, q := range []string{"astronomy", "genomics", "climate", "ocean"} {
		m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyCtrlU})
		m = typeQuery(m, q)

		// Scroll down past the viewport and simulate periodic daemon poll ticks mid-scroll.
		for step := 0; step < 7; step++ {
			m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyDown})
			if step%2 == 0 {
				jobs[0].Percent += 1.0
				updated, _ := m.Update(livePollMsg{health: health, jobs: jobs})
				m = updated.(pickerModel)
			}
			view := m.View()
			if !strings.Contains(view, "PINNED LIVE TRANSFERS") || !strings.Contains(view, name0) || !strings.Contains(view, name1) {
				t.Fatalf("live round %d down #%d: pinned transfers disappeared!\n%s", round, step+1, view)
			}
			if !strings.Contains(view, "▸") {
				t.Fatalf("live round %d down #%d: cursor disappeared!", round, step+1)
			}
		}

		// Move back up and start a new search.
		for step := 0; step < 5; step++ {
			m, _ = sendKey(m, tea.KeyMsg{Type: tea.KeyUp})
			view := m.View()
			if !strings.Contains(view, name0) || !strings.Contains(view, name1) {
				t.Fatalf("live round %d up #%d: pinned transfers disappeared!\n%s", round, step+1, view)
			}
		}
	}
}
