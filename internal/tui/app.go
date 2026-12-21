// Package tui provides a single minimal, borderless Bubble Tea interface for
// searching multi-torrent catalogs and managing live daemon transfers.
package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/wjkoh/torrentpick/internal/daemon"
	"github.com/wjkoh/torrentpick/internal/index"
)

// ErrCancelled is returned when a user exits the standalone picker without confirming.
var ErrCancelled = errors.New("cancelled")

// PickerConfig controls initial query and transfer options for the unified TUI.
type PickerConfig struct {
	Query        string
	OutDir       string
	Flatten      bool
	SeedTime     int
	SeedRatio    float64
	SkipExisting bool
}

type sortMode int

const (
	sortDefault sortMode = iota
	sortNameAsc
	sortSizeDesc
	sortSizeAsc
)

func (s sortMode) Label() string {
	switch s {
	case sortNameAsc:
		return "Name"
	case sortSizeDesc:
		return "Largest"
	case sortSizeAsc:
		return "Smallest"
	default:
		return "Default"
	}
}

type rowKind int

const (
	rowTransfer rowKind = iota // live daemon job (pinned on top)
	rowSelected                // standalone pinned catalog entry
	rowFile                    // unpinned catalog search result
)

type viewRow struct {
	kind     rowKind
	jobIdx   int // index into m.jobs when kind == rowTransfer
	entryIdx int // index into m.entries when kind == rowSelected or rowFile
}

type liveTickMsg time.Time

type livePollMsg struct {
	health *daemon.HealthStatus
	jobs   []daemon.JobStatus
	err    error
}

type liveActionMsg struct {
	notice string
	err    error
}

func entryKey(torrentPath string, fileIndex int) string {
	return fmt.Sprintf("%s#%d", torrentPath, fileIndex)
}

type appModel struct {
	entries     []index.Entry
	searchLower []string
	entryByKey  map[string]int

	query        string
	outDir       string
	flatten      bool
	seedTime     int
	seedRatio    float64
	skipExisting bool
	sortBy       sortMode

	// Live daemon mode (when dc != nil). When len(entries) == 0, runs in pure Transfers mode.
	liveMode    bool
	dc          *daemon.Client
	health      *daemon.HealthStatus
	jobs        []daemon.JobStatus
	activeKeys  map[string]bool // entryKeys currently owned by any daemon job
	expandedJob map[string]bool // job.ID -> expanded per-file details
	notice      string

	// Standalone mode selection state (when liveMode == false).
	selectedMap map[int]bool
	selectedOrd []int

	// Derived view state with independent sticky top & scrolling bottom viewports.
	filteredIdx  []int
	rows         []viewRow
	cursor       int
	pinnedScroll int
	resultScroll int
	width        int
	height       int

	confirmed       bool
	cancelled       bool
	confirmQuit     bool
	stopDaemonOnEnd bool
}

func newAppModel(entries []index.Entry, cfg PickerConfig, dc *daemon.Client, initialHealth *daemon.HealthStatus) appModel {
	searchLower := make([]string, len(entries))
	entryByKey := make(map[string]int, len(entries))
	for i, e := range entries {
		searchLower[i] = strings.ToLower(e.TorrentName + " " + e.Path)
		entryByKey[entryKey(e.TorrentPath, e.Index)] = i
	}
	m := appModel{
		entries:      entries,
		searchLower:  searchLower,
		entryByKey:   entryByKey,
		query:        cfg.Query,
		outDir:       cfg.OutDir,
		flatten:      cfg.Flatten,
		seedTime:     cfg.SeedTime,
		seedRatio:    cfg.SeedRatio,
		skipExisting: cfg.SkipExisting,
		liveMode:     dc != nil,
		dc:           dc,
		health:       initialHealth,
		activeKeys:   make(map[string]bool),
		expandedJob:  make(map[string]bool),
		selectedMap:  make(map[int]bool),
		width:        108,
		height:       30,
	}
	m.rebuildList()
	return m
}

func (m appModel) hasCatalog() bool {
	return len(m.entries) > 0
}

func (m appModel) Init() tea.Cmd {
	if !m.liveMode || m.dc == nil {
		return nil
	}
	return tea.Batch(m.pollDaemonCmd(), liveTickCmd())
}

func liveTickCmd() tea.Cmd {
	return tea.Tick(750*time.Millisecond, func(t time.Time) tea.Msg {
		return liveTickMsg(t)
	})
}

func (m appModel) pollDaemonCmd() tea.Cmd {
	dc := m.dc
	return func() tea.Msg {
		h, err := dc.Health()
		if err != nil {
			return livePollMsg{err: err}
		}
		jobs, err := dc.ListJobs()
		return livePollMsg{health: h, jobs: jobs, err: err}
	}
}

func (m *appModel) applyDaemonSnapshot(health *daemon.HealthStatus, jobs []daemon.JobStatus) {
	if health != nil {
		m.health = health
	}
	m.jobs = jobs
	keys := make(map[string]bool)
	for _, j := range jobs {
		for _, g := range j.Groups {
			for _, idx := range g.Indices {
				keys[entryKey(g.TorrentPath, idx)] = true
			}
		}
	}
	m.activeKeys = keys
	m.rebuildList()
}

func (m *appModel) isEntryPinned(idx int) bool {
	if m.liveMode {
		e := m.entries[idx]
		return m.activeKeys[entryKey(e.TorrentPath, e.Index)]
	}
	return m.selectedMap[idx]
}

func (m *appModel) pinnedCount() int {
	n := 0
	for _, r := range m.rows {
		if r.kind == rowFile {
			break
		}
		n++
	}
	return n
}

func (m *appModel) rebuildList() {
	var curJobID string
	curEntry := -1
	if m.cursor >= 0 && m.cursor < len(m.rows) {
		r := m.rows[m.cursor]
		if r.kind == rowTransfer && r.jobIdx >= 0 && r.jobIdx < len(m.jobs) {
			curJobID = m.jobs[r.jobIdx].ID
		} else if r.kind != rowTransfer {
			curEntry = r.entryIdx
		}
	}

	rawTokens := strings.Fields(strings.ToLower(m.query))
	var matches []int
	for i := range m.entries {
		if m.isEntryPinned(i) {
			continue
		}
		if len(rawTokens) == 0 || index.MatchTokens(m.searchLower[i], rawTokens) {
			matches = append(matches, i)
		}
	}

	switch m.sortBy {
	case sortNameAsc:
		sort.Slice(matches, func(a, b int) bool {
			na := strings.ToLower(path.Base(m.entries[matches[a]].Path))
			nb := strings.ToLower(path.Base(m.entries[matches[b]].Path))
			if na == nb {
				return matches[a] < matches[b]
			}
			return na < nb
		})
	case sortSizeDesc:
		sort.Slice(matches, func(a, b int) bool {
			sa, sb := m.entries[matches[a]].SizeBytes, m.entries[matches[b]].SizeBytes
			if sa == sb {
				return matches[a] < matches[b]
			}
			return sa > sb
		})
	case sortSizeAsc:
		sort.Slice(matches, func(a, b int) bool {
			sa, sb := m.entries[matches[a]].SizeBytes, m.entries[matches[b]].SizeBytes
			if sa == sb {
				return matches[a] < matches[b]
			}
			return sa < sb
		})
	}
	m.filteredIdx = matches

	var rows []viewRow
	if m.liveMode {
		for ji := range m.jobs {
			rows = append(rows, viewRow{kind: rowTransfer, jobIdx: ji})
		}
	} else {
		for _, idx := range m.selectedOrd {
			if m.selectedMap[idx] {
				rows = append(rows, viewRow{kind: rowSelected, entryIdx: idx})
			}
		}
	}
	for _, idx := range matches {
		rows = append(rows, viewRow{kind: rowFile, entryIdx: idx})
	}
	m.rows = rows

	// Preserve highlighted item across refreshes.
	if curJobID != "" {
		for i, r := range m.rows {
			if r.kind == rowTransfer && m.jobs[r.jobIdx].ID == curJobID {
				m.cursor = i
				break
			}
		}
	} else if curEntry >= 0 {
		for i, r := range m.rows {
			if r.kind != rowTransfer && r.entryIdx == curEntry {
				m.cursor = i
				break
			}
		}
	}

	if len(m.rows) == 0 {
		m.cursor = 0
		m.pinnedScroll = 0
		m.resultScroll = 0
		return
	}
	if m.cursor >= len(m.rows) {
		m.cursor = len(m.rows) - 1
	}
	if m.cursor < 0 {
		m.cursor = 0
	}
	m.ensureCursorVisible()
}

func (m *appModel) onQueryChanged() {
	m.rebuildList()
	m.resultScroll = 0
	pinCnt := m.pinnedCount()
	if pinCnt < len(m.rows) {
		m.cursor = pinCnt
	} else if len(m.rows) > 0 {
		m.cursor = len(m.rows) - 1
	} else {
		m.cursor = 0
	}
	m.ensureCursorVisible()
}

func (m *appModel) toggleStandalone(idx int) {
	if m.selectedMap[idx] {
		delete(m.selectedMap, idx)
		next := make([]int, 0, len(m.selectedOrd))
		for _, id := range m.selectedOrd {
			if id != idx {
				next = append(next, id)
			}
		}
		m.selectedOrd = next
	} else {
		m.selectedMap[idx] = true
		m.selectedOrd = append(m.selectedOrd, idx)
	}
}

func (m *appModel) selectedEntries() []index.Entry {
	out := make([]index.Entry, 0, len(m.selectedOrd))
	for _, idx := range m.selectedOrd {
		if m.selectedMap[idx] {
			out = append(out, m.entries[idx])
		}
	}
	return out
}

func (m *appModel) selectedTotalBytes() int64 {
	var total int64
	for _, idx := range m.selectedOrd {
		if m.selectedMap[idx] {
			total += m.entries[idx].SizeBytes
		}
	}
	return total
}

func (m appModel) liveStats() (downloadingCount, seedingCount, doneCount, pausedCount, totalPeers int, totalDown, totalUp float64) {
	for _, j := range m.jobs {
		switch j.State {
		case daemon.JobDownloading:
			downloadingCount++
			totalPeers += j.ActivePeers
			totalDown += j.RateBytesPerS
			totalUp += j.UploadRateBPS
		case daemon.JobSeeding:
			seedingCount++
			totalPeers += j.ActivePeers
			totalUp += j.UploadRateBPS
		case daemon.JobCompleted:
			doneCount++
		case daemon.JobPaused:
			pausedCount++
		}
	}
	return
}

func (m appModel) viewportMetrics() (contentW, bodyH int) {
	w := max(54, m.width)
	h := max(16, m.height)
	contentW = max(48, w-2) // 1-char horizontal breathing margin on each side
	chrome := 4             // header + top rule + bottom rule + footer
	if m.hasCatalog() {
		chrome++ // borderless search prompt line
	}
	if m.notice != "" {
		chrome++
	}
	bodyH = max(6, h-chrome)
	return contentW, bodyH
}

func (m appModel) sectionBudgets(contentW, bodyH, pinCnt, resCnt int) (pinBudget, resBudget int) {
	if pinCnt == 0 {
		return 0, bodyH
	}
	if !m.hasCatalog() {
		return bodyH, 0
	}
	if resCnt == 0 {
		if bodyH >= 5 {
			return bodyH - 2, 2
		}
		return bodyH, 0
	}
	neededPin := 1 // section label
	for i := 0; i < pinCnt; i++ {
		neededPin += len(m.renderRow(m.rows[i], i == m.cursor, contentW))
	}
	capRatio := 45
	if m.cursor < pinCnt {
		capRatio = 55
	}
	maxPin := max(3, bodyH*capRatio/100)
	if maxPin > bodyH-4 {
		maxPin = max(3, bodyH-4)
	}
	pinBudget = min(neededPin, maxPin)
	resBudget = max(3, bodyH-pinBudget-1) // 1 blank spacer line between sections
	return pinBudget, resBudget
}

func (m *appModel) pageJump() int {
	_, bodyH := m.viewportMetrics()
	return max(3, (bodyH-2)/2)
}

func (m *appModel) ensureCursorVisible() {
	pinCnt := m.pinnedCount()
	resCnt := len(m.rows) - pinCnt
	contentW, bodyH := m.viewportMetrics()
	pinBudget, resBudget := m.sectionBudgets(contentW, bodyH, pinCnt, resCnt)

	if pinCnt == 0 {
		m.pinnedScroll = 0
	} else {
		m.pinnedScroll = max(0, min(m.pinnedScroll, pinCnt-1))
		if m.cursor < pinCnt {
			availLines := max(2, pinBudget-1)
			if m.cursor < m.pinnedScroll {
				m.pinnedScroll = m.cursor
			}
			for m.pinnedScroll < m.cursor {
				used := 0
				for i := m.pinnedScroll; i <= m.cursor; i++ {
					used += len(m.renderRow(m.rows[i], i == m.cursor, contentW))
				}
				if used <= availLines {
					break
				}
				m.pinnedScroll++
			}
		} else {
			totalPinLines := 0
			for i := 0; i < pinCnt; i++ {
				totalPinLines += len(m.renderRow(m.rows[i], false, contentW))
			}
			if totalPinLines <= max(2, pinBudget-1) {
				m.pinnedScroll = 0
			}
		}
	}

	if resCnt == 0 {
		m.resultScroll = 0
	} else {
		m.resultScroll = max(0, min(m.resultScroll, resCnt-1))
		if m.cursor >= pinCnt {
			resIdx := m.cursor - pinCnt
			availLines := max(2, resBudget-1)
			if resIdx < m.resultScroll {
				m.resultScroll = resIdx
			}
			for m.resultScroll < resIdx {
				used := 0
				for i := m.resultScroll; i <= resIdx; i++ {
					rowIdx := pinCnt + i
					used += len(m.renderRow(m.rows[rowIdx], rowIdx == m.cursor, contentW))
				}
				if used <= availLines {
					break
				}
				m.resultScroll++
			}
		}
	}
}

func jobDisplayName(j daemon.JobStatus) string {
	if len(j.Groups) > 0 && len(j.Groups[0].Files) > 0 {
		_, base := index.SplitPath(j.Groups[0].Files[0])
		if j.SelectedCount > 1 {
			return fmt.Sprintf("%s (+%d)", base, j.SelectedCount-1)
		}
		return base
	}
	return j.ID
}

func (m *appModel) liveStartEntry(e index.Entry) tea.Cmd {
	dc := m.dc
	_, fname := index.SplitPath(e.Path)
	req := daemon.SubmitJobRequest{
		OutDir:       m.outDir,
		Flatten:      m.flatten,
		SeedTime:     m.seedTime,
		SeedRatio:    m.seedRatio,
		SkipExisting: m.skipExisting,
		Groups:       index.GroupSelected([]index.Entry{e}),
	}
	return func() tea.Msg {
		job, err := dc.SubmitJob(req)
		if err != nil {
			return liveActionMsg{err: err}
		}
		return liveActionMsg{notice: fmt.Sprintf("Started %s (%s)", fname, job.ID)}
	}
}

func (m *appModel) liveToggleJob(j daemon.JobStatus) tea.Cmd {
	dc := m.dc
	label := jobDisplayName(j)
	switch j.State {
	case daemon.JobDownloading, daemon.JobSeeding:
		return func() tea.Msg {
			if _, err := dc.PauseJob(j.ID); err != nil {
				return liveActionMsg{err: err}
			}
			return liveActionMsg{notice: fmt.Sprintf("Paused %s", label)}
		}
	case daemon.JobPaused, daemon.JobFailed:
		return func() tea.Msg {
			if _, err := dc.ResumeJob(j.ID); err != nil {
				return liveActionMsg{err: err}
			}
			return liveActionMsg{notice: fmt.Sprintf("Resumed %s", label)}
		}
	case daemon.JobCompleted:
		m.notice = fmt.Sprintf("Already saved: %s", label)
		return nil
	}
	return nil
}

func (m *appModel) liveRemoveJob(j daemon.JobStatus) tea.Cmd {
	dc := m.dc
	label := jobDisplayName(j)
	return func() tea.Msg {
		if err := dc.DeleteJob(j.ID); err != nil {
			return liveActionMsg{err: err}
		}
		return liveActionMsg{notice: fmt.Sprintf("Removed %s (%s)", label, j.ID)}
	}
}

func (m *appModel) liveClearCompleted() tea.Cmd {
	dc := m.dc
	hasCompleted := false
	for _, j := range m.jobs {
		if j.State == daemon.JobCompleted {
			hasCompleted = true
			break
		}
	}
	if !hasCompleted {
		m.notice = "No completed transfers to clear"
		return nil
	}
	return func() tea.Msg {
		deleted, err := dc.DeleteJobsByState("completed")
		if err != nil {
			return liveActionMsg{err: err}
		}
		return liveActionMsg{notice: fmt.Sprintf("Cleared %d completed transfer(s)", len(deleted))}
	}
}

func (m *appModel) toggleExpandHighlightedJob() {
	if len(m.rows) == 0 || m.cursor >= len(m.rows) {
		return
	}
	row := m.rows[m.cursor]
	if row.kind != rowTransfer {
		return
	}
	j := m.jobs[row.jobIdx]
	if len(j.Torrents) == 0 {
		return
	}
	m.expandedJob[j.ID] = !m.expandedJob[j.ID]
	m.ensureCursorVisible()
}

func (m appModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.ensureCursorVisible()
		return m, nil

	case liveTickMsg:
		if m.liveMode && m.dc != nil {
			return m, tea.Batch(m.pollDaemonCmd(), liveTickCmd())
		}
		return m, nil

	case livePollMsg:
		if msg.err != nil {
			m.notice = "daemon poll error: " + msg.err.Error()
			return m, nil
		}
		m.applyDaemonSnapshot(msg.health, msg.jobs)
		return m, nil

	case liveActionMsg:
		if msg.err != nil {
			m.notice = "error: " + msg.err.Error()
			return m, nil
		}
		m.notice = msg.notice
		if m.liveMode && m.dc != nil {
			return m, m.pollDaemonCmd()
		}
		return m, nil

	case tea.MouseMsg:
		switch msg.Button {
		case tea.MouseButtonWheelUp:
			if m.cursor > 0 {
				m.cursor--
				m.ensureCursorVisible()
			}
		case tea.MouseButtonWheelDown:
			if m.cursor < len(m.rows)-1 {
				m.cursor++
				m.ensureCursorVisible()
			}
		}
		return m, nil

	case tea.KeyMsg:
		if m.liveMode && m.confirmQuit {
			switch {
			case msg.Type == tea.KeyCtrlC || msg.Type == tea.KeyEsc || (msg.Type == tea.KeyRunes && strings.EqualFold(string(msg.Runes), "q")):
				m.confirmed = true
				return m, tea.Quit
			case msg.Type == tea.KeyRunes && strings.EqualFold(string(msg.Runes), "k"):
				m.stopDaemonOnEnd = true
				m.confirmed = true
				if m.dc != nil {
					_ = m.dc.Shutdown()
				}
				return m, tea.Quit
			default:
				m.confirmQuit = false
				m.notice = "Quit cancelled."
				return m, nil
			}
		}

		// In pure Transfers mode (no search bar), single-letter shortcuts work directly.
		if !m.hasCatalog() && msg.Type == tea.KeyRunes {
			switch strings.ToLower(string(msg.Runes)) {
			case "q":
				m.confirmQuit = true
				return m, nil
			case "j":
				if m.cursor < len(m.rows)-1 {
					m.cursor++
					m.ensureCursorVisible()
				}
				return m, nil
			case "k":
				if m.cursor > 0 {
					m.cursor--
					m.ensureCursorVisible()
				}
				return m, nil
			case "v":
				m.toggleExpandHighlightedJob()
				return m, nil
			case "p", "r":
				if len(m.rows) > 0 && m.cursor < len(m.rows) && m.rows[m.cursor].kind == rowTransfer {
					return m, m.liveToggleJob(m.jobs[m.rows[m.cursor].jobIdx])
				}
				return m, nil
			case "d", "x":
				if len(m.rows) > 0 && m.cursor < len(m.rows) && m.rows[m.cursor].kind == rowTransfer {
					return m, m.liveRemoveJob(m.jobs[m.rows[m.cursor].jobIdx])
				}
				return m, nil
			case "c":
				return m, m.liveClearCompleted()
			}
		}

		switch msg.Type {
		case tea.KeyCtrlC, tea.KeyEsc:
			if m.liveMode {
				m.confirmQuit = true
				return m, nil
			}
			m.cancelled = true
			return m, tea.Quit

		case tea.KeyUp, tea.KeyCtrlP:
			if m.cursor > 0 {
				m.cursor--
				m.ensureCursorVisible()
			}
			return m, nil

		case tea.KeyDown, tea.KeyCtrlN:
			if m.cursor < len(m.rows)-1 {
				m.cursor++
				m.ensureCursorVisible()
			}
			return m, nil

		case tea.KeyRight:
			m.toggleExpandHighlightedJob()
			return m, nil

		case tea.KeyLeft:
			if len(m.rows) > 0 && m.cursor < len(m.rows) && m.rows[m.cursor].kind == rowTransfer {
				j := m.jobs[m.rows[m.cursor].jobIdx]
				if m.expandedJob[j.ID] {
					delete(m.expandedJob, j.ID)
					m.ensureCursorVisible()
				}
			}
			return m, nil

		case tea.KeyPgUp:
			m.cursor = max(0, m.cursor-m.pageJump())
			m.ensureCursorVisible()
			return m, nil

		case tea.KeyPgDown:
			if len(m.rows) > 0 {
				m.cursor = min(len(m.rows)-1, m.cursor+m.pageJump())
				m.ensureCursorVisible()
			}
			return m, nil

		case tea.KeyHome:
			m.cursor = 0
			m.ensureCursorVisible()
			return m, nil

		case tea.KeyEnd:
			if len(m.rows) > 0 {
				m.cursor = len(m.rows) - 1
				m.ensureCursorVisible()
			}
			return m, nil

		case tea.KeyTab:
			if len(m.rows) == 0 || m.cursor >= len(m.rows) {
				return m, nil
			}
			row := m.rows[m.cursor]
			if m.liveMode {
				if row.kind == rowTransfer {
					return m, m.liveToggleJob(m.jobs[row.jobIdx])
				}
				return m, m.liveStartEntry(m.entries[row.entryIdx])
			}
			prevCursor := m.cursor
			wasSelected := row.kind == rowSelected
			m.toggleStandalone(row.entryIdx)
			m.rebuildList()
			if !wasSelected {
				if prevCursor+1 < len(m.rows) {
					m.cursor = prevCursor + 1
				} else if len(m.rows) > 0 {
					m.cursor = len(m.rows) - 1
				}
			} else if prevCursor < len(m.rows) {
				m.cursor = prevCursor
			}
			m.ensureCursorVisible()
			return m, nil

		case tea.KeyEnter:
			if m.liveMode {
				if len(m.rows) > 0 && m.cursor < len(m.rows) {
					row := m.rows[m.cursor]
					if row.kind == rowTransfer {
						return m, m.liveToggleJob(m.jobs[row.jobIdx])
					}
					return m, m.liveStartEntry(m.entries[row.entryIdx])
				}
				return m, nil
			}
			if len(m.selectedOrd) == 0 && len(m.rows) > 0 && m.cursor < len(m.rows) {
				m.toggleStandalone(m.rows[m.cursor].entryIdx)
			}
			m.confirmed = true
			return m, tea.Quit

		case tea.KeyCtrlD, tea.KeyDelete:
			if m.liveMode && len(m.rows) > 0 && m.cursor < len(m.rows) {
				row := m.rows[m.cursor]
				if row.kind == rowTransfer {
					return m, m.liveRemoveJob(m.jobs[row.jobIdx])
				}
			}
			return m, nil

		case tea.KeyCtrlK:
			if m.liveMode {
				return m, m.liveClearCompleted()
			}
			return m, nil

		case tea.KeyCtrlA:
			if !m.hasCatalog() {
				return m, nil
			}
			if m.liveMode {
				limit := min(len(m.filteredIdx), 25)
				if limit == 0 {
					return m, nil
				}
				picked := make([]index.Entry, 0, limit)
				for i := 0; i < limit; i++ {
					picked = append(picked, m.entries[m.filteredIdx[i]])
				}
				dc := m.dc
				req := daemon.SubmitJobRequest{
					OutDir:       m.outDir,
					Flatten:      m.flatten,
					SeedTime:     m.seedTime,
					SeedRatio:    m.seedRatio,
					SkipExisting: m.skipExisting,
					Groups:       index.GroupSelected(picked),
				}
				return m, func() tea.Msg {
					job, err := dc.SubmitJob(req)
					if err != nil {
						return liveActionMsg{err: err}
					}
					return liveActionMsg{notice: fmt.Sprintf("Started %d file(s) (%s)", limit, job.ID)}
				}
			}
			limit := min(len(m.filteredIdx), 500)
			for i := 0; i < limit; i++ {
				idx := m.filteredIdx[i]
				if !m.selectedMap[idx] {
					m.selectedMap[idx] = true
					m.selectedOrd = append(m.selectedOrd, idx)
				}
			}
			m.rebuildList()
			return m, nil

		case tea.KeyCtrlX:
			if !m.liveMode {
				m.selectedMap = make(map[int]bool)
				m.selectedOrd = nil
				m.rebuildList()
			}
			return m, nil

		case tea.KeyCtrlU:
			if m.hasCatalog() && m.query != "" {
				m.query = ""
				m.onQueryChanged()
			}
			return m, nil

		case tea.KeyCtrlW:
			if !m.hasCatalog() {
				return m, nil
			}
			trimmed := strings.TrimRight(m.query, " ")
			if lastSpace := strings.LastIndexByte(trimmed, ' '); lastSpace >= 0 {
				m.query = trimmed[:lastSpace+1]
			} else {
				m.query = ""
			}
			m.onQueryChanged()
			return m, nil

		case tea.KeyCtrlS:
			if m.hasCatalog() {
				m.sortBy = (m.sortBy + 1) % 4
				m.rebuildList()
			}
			return m, nil

		case tea.KeyBackspace:
			if m.hasCatalog() && len(m.query) > 0 {
				_, size := utf8.DecodeLastRuneInString(m.query)
				m.query = m.query[:len(m.query)-size]
				m.onQueryChanged()
			}
			return m, nil

		case tea.KeySpace:
			if !m.hasCatalog() {
				m.toggleExpandHighlightedJob()
				return m, nil
			}
			m.query += " "
			m.onQueryChanged()
			return m, nil

		case tea.KeyRunes:
			if !m.hasCatalog() {
				return m, nil
			}
			if m.liveMode && m.query == "" && string(msg.Runes) == "q" {
				m.confirmQuit = true
				return m, nil
			}
			m.query += string(msg.Runes)
			m.onQueryChanged()
			return m, nil
		}
	}
	return m, nil
}

// Restrained, high-contrast 256-color palette (borderless, typography-first).
var (
	styleBrand      = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("86"))
	styleLiveDot    = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("42"))
	styleMuted      = lipgloss.NewStyle().Foreground(lipgloss.Color("244"))
	styleDim        = lipgloss.NewStyle().Foreground(lipgloss.Color("240"))
	styleRule       = lipgloss.NewStyle().Foreground(lipgloss.Color("238"))
	styleSection    = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("246"))
	styleSectionPin = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("42"))
	styleCursor     = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("86"))
	stylePrompt     = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("86"))
	styleCheckDone  = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("42"))
	styleCheckDown  = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("51"))
	styleCheckPause = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("214"))
	styleCheckErr   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("196"))
	styleCheckOff   = lipgloss.NewStyle().Foreground(lipgloss.Color("242"))
	styleFileHi     = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("231"))
	styleFilePin    = lipgloss.NewStyle().Foreground(lipgloss.Color("157"))
	styleFileNorm   = lipgloss.NewStyle().Foreground(lipgloss.Color("252"))
	styleSize       = lipgloss.NewStyle().Foreground(lipgloss.Color("245"))
	styleSizeHi     = lipgloss.NewStyle().Foreground(lipgloss.Color("221"))
	styleRowBg      = lipgloss.NewStyle().Background(lipgloss.Color("236"))
	styleKey        = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("252"))
	styleNotice     = lipgloss.NewStyle().Foreground(lipgloss.Color("220"))
)

func (m appModel) View() string {
	w := max(54, m.width)
	h := max(16, m.height)

	if m.confirmQuit {
		return m.renderQuitModal(w, h)
	}

	contentW, bodyH := m.viewportMetrics()
	rule := " " + styleRule.Render(strings.Repeat("─", contentW))

	// 1. Clean 1-line header.
	leftHdr := styleBrand.Render("torrentpick")
	var rightHdr string
	if m.liveMode {
		downloading, seeding, done, paused, peers, down, up := m.liveStats()
		parts := []string{}
		if downloading > 0 || seeding > 0 {
			rateParts := []string{}
			if downloading > 0 {
				rateParts = append(rateParts, fmt.Sprintf("↓ %s/s", index.FormatBytes(int64(down))))
			}
			if up > 0 || seeding > 0 {
				rateParts = append(rateParts, fmt.Sprintf("↑ %s/s", index.FormatBytes(int64(up))))
			}
			if len(rateParts) > 0 {
				parts = append(parts, strings.Join(rateParts, " "))
			}
			parts = append(parts, fmt.Sprintf("%d peers", peers))
			if downloading > 0 {
				parts = append(parts, fmt.Sprintf("%d downloading", downloading))
			}
			if seeding > 0 {
				parts = append(parts, fmt.Sprintf("%d seeding", seeding))
			}
		}
		if paused > 0 {
			parts = append(parts, fmt.Sprintf("%d paused", paused))
		}
		if done > 0 {
			parts = append(parts, fmt.Sprintf("%d done", done))
		}
		if len(parts) == 0 {
			parts = append(parts, "idle")
		}
		if m.hasCatalog() && m.sortBy != sortDefault {
			parts = append(parts, "sort:"+m.sortBy.Label())
		}
		dot := styleLiveDot.Render("● ")
		summary := strings.Join(parts, " · ")
		avail := max(10, contentW-lipgloss.Width(leftHdr)-4)
		rightHdr = dot + styleMuted.Render(truncateRight(summary, avail))
	} else {
		summary := fmt.Sprintf("%d selected (%s)", len(m.selectedOrd), index.FormatBytes(m.selectedTotalBytes()))
		if m.sortBy != sortDefault {
			summary += " · sort:" + m.sortBy.Label()
		}
		avail := max(10, contentW-lipgloss.Width(leftHdr)-2)
		rightHdr = styleMuted.Render(truncateRight(summary, avail))
	}
	headerGap := max(2, contentW-lipgloss.Width(leftHdr)-lipgloss.Width(rightHdr))
	header := " " + leftHdr + strings.Repeat(" ", headerGap) + rightHdr

	// 2. Optional borderless search bar (catalog mode only).
	var searchLine string
	if m.hasCatalog() {
		countStr := fmt.Sprintf("%d / %d", len(m.filteredIdx), len(m.entries))
		prompt := stylePrompt.Render("> ") + m.query + styleCursor.Render("█")
		maxPrompt := max(12, contentW-len(countStr)-2)
		if lipgloss.Width(prompt) > maxPrompt {
			prompt = stylePrompt.Render("> ") + truncateFront(m.query, max(6, maxPrompt-4)) + styleCursor.Render("█")
		}
		sGap := max(2, contentW-lipgloss.Width(prompt)-len(countStr))
		searchLine = " " + prompt + strings.Repeat(" ", sGap) + styleMuted.Render(countStr)
	}

	// 3. Unified body (sticky TRANSFERS/SELECTED + scrolling FILES).
	bodyLines := m.renderBody(contentW, bodyH)
	for len(bodyLines) < bodyH {
		bodyLines = append(bodyLines, "")
	}
	if len(bodyLines) > bodyH {
		bodyLines = bodyLines[:bodyH]
	}

	// 4. Restrained 1-line footer clamped to contentW.
	footer := " " + m.renderFooter(contentW)

	out := []string{header}
	if m.hasCatalog() {
		out = append(out, searchLine)
	}
	out = append(out, rule)
	for _, l := range bodyLines {
		out = append(out, " "+l)
	}
	if m.notice != "" {
		out = append(out, " "+styleNotice.Render(truncateRight("» "+m.notice, contentW)))
	}
	out = append(out, rule, footer)
	return strings.Join(out, "\n")
}

func (m appModel) renderQuitModal(w, h int) string {
	downloading, seeding, done, paused, _, _, _ := m.liveStats()
	dialogW := min(max(50, w-12), 74)
	titleLine := styleCheckPause.Render("Detach from torrentpick?")
	bodyLine := styleFileHi.Render(fmt.Sprintf(
		"Background transfers continue uninterrupted in the daemon\n(%d downloading · %d seeding · %d paused · %d done).",
		downloading, seeding, paused, done,
	))
	actions := strings.Join([]string{
		fmt.Sprintf("  %s  Detach UI (daemon keeps running)", styleKey.Render("ESC / Ctrl+C / q")),
		fmt.Sprintf("  %s                 Stop daemon now", styleCheckErr.Render("k")),
		fmt.Sprintf("  %s     Cancel and return", styleKey.Render("Any other key")),
	}, "\n")
	cliHint := styleMuted.Render("Stop later from CLI: ") + styleBrand.Render("torrentpick daemon --stop")
	content := strings.Join([]string{titleLine, "", bodyLine, "", actions, "", cliHint}, "\n")
	box := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(lipgloss.Color("214")).
		Padding(1, 3).
		Width(dialogW).
		Render(content)
	return lipgloss.Place(w, h, lipgloss.Center, lipgloss.Center, box)
}

func (m appModel) renderFooter(contentW int) string {
	var parts []string
	switch {
	case !m.hasCatalog():
		parts = []string{
			styleKey.Render("↑/↓") + " move",
			styleKey.Render("enter/p") + " pause/resume",
			styleKey.Render("space/v") + " files",
			styleKey.Render("d") + " remove",
			styleKey.Render("c") + " clean done",
			styleKey.Render("q") + " detach",
		}
	case m.liveMode:
		parts = []string{
			styleKey.Render("tab/enter") + " start or pause",
			styleKey.Render("→") + " files",
			styleKey.Render("ctrl+d") + " remove",
			styleKey.Render("ctrl+k") + " clean done",
			styleKey.Render("ctrl+s") + " sort",
			styleKey.Render("esc/q") + " detach",
		}
	default:
		parts = []string{
			styleKey.Render("tab") + " toggle",
			styleKey.Render("enter") + " download",
			styleKey.Render("ctrl+a") + " all",
			styleKey.Render("ctrl+x") + " none",
			styleKey.Render("ctrl+s") + " sort",
			styleKey.Render("esc") + " quit",
		}
	}
	joined := strings.Join(parts, "  ")
	if lipgloss.Width(joined) > contentW {
		// Compact fallback for narrow terminals (< 78 cols).
		short := []string{
			styleKey.Render("enter") + " toggle",
			styleKey.Render("ctrl+d") + " del",
			styleKey.Render("ctrl+s") + " sort",
			styleKey.Render("esc") + " quit",
		}
		joined = strings.Join(short, "  ")
	}
	return styleMuted.Render(joined)
}

func (m appModel) renderBody(contentW, bodyH int) []string {
	var lines []string
	pinCnt := m.pinnedCount()
	resCnt := len(m.rows) - pinCnt

	if len(m.rows) == 0 {
		if !m.hasCatalog() {
			lines = append(lines, styleMuted.Render("No transfers in daemon. Run 'torrentpick -o ./out ~/torrents/*.torrent' to pick files."))
		} else {
			lines = append(lines, styleMuted.Render("No matching files. Press Ctrl+U to clear search."))
		}
		return lines
	}

	pinBudget, _ := m.sectionBudgets(contentW, bodyH, pinCnt, resCnt)

	// 1. Sticky TRANSFERS / SELECTED section.
	if pinCnt > 0 && pinBudget > 0 {
		var pinLines []string
		startPin := max(0, min(m.pinnedScroll, pinCnt-1))
		shownPin := 0
		for i := startPin; i < pinCnt && len(pinLines) < pinBudget-1; i++ {
			rowLines := m.renderRow(m.rows[i], i == m.cursor, contentW)
			if len(pinLines)+len(rowLines) > pinBudget-1 && len(pinLines) > 0 {
				break
			}
			for _, l := range rowLines {
				if len(pinLines) < pinBudget-1 {
					pinLines = append(pinLines, l)
				}
			}
			shownPin++
		}

		label := "TRANSFERS"
		if !m.liveMode {
			label = fmt.Sprintf("SELECTED (%d)", pinCnt)
		} else if shownPin < pinCnt {
			label = fmt.Sprintf("TRANSFERS (%d-%d of %d)", startPin+1, startPin+shownPin, pinCnt)
		} else {
			label = fmt.Sprintf("TRANSFERS (%d)", pinCnt)
		}
		lines = append(lines, styleSectionPin.Render(label))
		lines = append(lines, pinLines...)
	}

	if !m.hasCatalog() {
		return lines
	}

	// 2. Independent scrolling FILES section.
	if pinCnt > 0 && len(lines) < bodyH {
		lines = append(lines, "")
	}
	if len(lines) < bodyH {
		if resCnt == 0 {
			lines = append(lines, styleSection.Render("FILES (0 matches)"))
			if len(lines) < bodyH {
				lines = append(lines, styleMuted.Render("  No unpinned matches. Press Ctrl+U to clear search."))
			}
		} else {
			lines = append(lines, styleSection.Render(fmt.Sprintf("FILES (%d)", resCnt)))
			startRes := max(0, min(m.resultScroll, resCnt-1))
			for i := startRes; i < resCnt && len(lines) < bodyH; i++ {
				rowIdx := pinCnt + i
				for _, l := range m.renderRow(m.rows[rowIdx], rowIdx == m.cursor, contentW) {
					if len(lines) >= bodyH {
						break
					}
					lines = append(lines, l)
				}
			}
		}
	}
	return lines
}

func (m appModel) renderRow(row viewRow, active bool, contentW int) []string {
	if row.kind == rowTransfer {
		return m.renderTransferRow(m.jobs[row.jobIdx], active, contentW)
	}
	return m.renderEntryRow(m.entries[row.entryIdx], row.kind == rowSelected, active, contentW)
}

func formatBadgeCol(styled string, plainWidth int) string {
	const badgeColW = 7 // fits "[↓ 39%]" and aligns "[✓]" / "[ ]" cleanly
	if plainWidth < badgeColW {
		return styled + strings.Repeat(" ", badgeColW-plainWidth)
	}
	return styled
}

func (m appModel) renderTransferRow(j daemon.JobStatus, active bool, contentW int) []string {
	ptr := "  "
	if active {
		ptr = styleCursor.Render("▸ ")
	}

	var badgeStyled string
	var badgePlainW int
	switch j.State {
	case daemon.JobCompleted:
		badgeStyled, badgePlainW = styleCheckDone.Render("[✓]"), 3
	case daemon.JobDownloading:
		txt := fmt.Sprintf("[↓%3.0f%%]", j.Percent)
		badgeStyled, badgePlainW = styleCheckDown.Render(txt), lipgloss.Width(txt)
	case daemon.JobSeeding:
		txt := fmt.Sprintf("[↑%.1fx]", j.Ratio)
		badgeStyled, badgePlainW = styleCheckDone.Render(txt), lipgloss.Width(txt)
	case daemon.JobPaused:
		txt := fmt.Sprintf("[⏸%3.0f%%]", j.Percent)
		badgeStyled, badgePlainW = styleCheckPause.Render(txt), lipgloss.Width(txt)
	default:
		badgeStyled, badgePlainW = styleCheckErr.Render("[!]"), 3
	}

	const prefixW = 2 + 7 + 1 // "▸ " + 7-col badge + " "
	actualPrefixW := 2 + max(7, badgePlainW) + 1
	indent := strings.Repeat(" ", prefixW)
	name := jobDisplayName(j)
	sizeStr := index.FormatBytes(j.TotalBytes)

	nameStyle := styleFilePin
	sizeStyle := styleSize
	if active {
		nameStyle = styleFileHi
		sizeStyle = styleSizeHi
	}

	nameBudget := max(16, contentW-actualPrefixW-len(sizeStr)-2)
	dispName := truncateFront(name, nameBudget)
	gap := max(2, contentW-actualPrefixW-lipgloss.Width(dispName)-len(sizeStr))
	line1 := fmt.Sprintf("%s%s %s%s%s", ptr, formatBadgeCol(badgeStyled, badgePlainW), nameStyle.Render(dispName), strings.Repeat(" ", gap), sizeStyle.Render(sizeStr))
	if active {
		line1 = styleRowBg.Width(contentW).Render(line1)
	}

	out := []string{line1}

	switch j.State {
	case daemon.JobDownloading:
		bar := renderProgressBar(j.Percent, 14)
		stats := fmt.Sprintf("  %s/%s · ↓ %s/s · %d peers",
			index.FormatBytes(j.CompletedBytes),
			index.FormatBytes(j.TotalBytes),
			index.FormatBytes(int64(j.RateBytesPerS)),
			j.ActivePeers,
		)
		if j.ConnectedSeeders > 0 {
			stats += fmt.Sprintf(" (%d seed)", j.ConnectedSeeders)
		}
		statsBudget := max(10, contentW-prefixW-14)
		l2 := indent + bar + styleMuted.Render(truncateRight(stats, statsBudget))
		if active {
			l2 = styleRowBg.Width(contentW).Render(l2)
		}
		out = append(out, l2)

	case daemon.JobSeeding:
		targetPart := fmt.Sprintf("%.2fx", j.Ratio)
		if j.SeedRatio > 0 {
			targetPart = fmt.Sprintf("%.2fx / %.1fx", j.Ratio, j.SeedRatio)
		}
		stats := fmt.Sprintf(" · %s · ↑ %s/s · %d peers", targetPart, index.FormatBytes(int64(j.UploadRateBPS)), j.ActivePeers)
		if j.SeedTime > 0 {
			rem := max(0, int64(j.SeedTime)*60-j.SeedElapsedSec)
			stats += fmt.Sprintf(" · %s left", formatDurationShort(time.Duration(rem)*time.Second))
		}
		l2 := indent + styleCheckDone.Render("saved · seeding") + styleMuted.Render(truncateRight(stats, max(10, contentW-prefixW-15)))
		if active {
			l2 = styleRowBg.Width(contentW).Render(l2)
		}
		out = append(out, l2)

	case daemon.JobPaused:
		l2 := indent + styleCheckPause.Render("paused") + styleMuted.Render(truncateRight(" · enter to resume · ctrl+d to remove", max(10, contentW-prefixW-6)))
		if active {
			l2 = styleRowBg.Width(contentW).Render(l2)
		}
		out = append(out, l2)

	case daemon.JobFailed:
		l2 := indent + styleCheckErr.Render(truncateRight("error: "+j.Error, max(10, contentW-prefixW)))
		if active {
			l2 = styleRowBg.Width(contentW).Render(l2)
		}
		out = append(out, l2)
	}

	// Optional inline per-file breakdown when expanded via → / v / Space.
	if m.expandedJob[j.ID] && len(j.Torrents) > 0 {
		for _, tp := range j.Torrents {
			if tp.SharedJobs > 1 {
				note := fmt.Sprintf("%s%s (shared x%d)", indent, truncateFront(tp.TorrentName, 30), tp.SharedJobs)
				out = append(out, styleMuted.Render(truncateRight(note, contentW)))
			}
			for _, fp := range tp.Files {
				mark := styleCheckOff.Render("[ ]")
				if fp.Saved {
					mark = styleCheckDone.Render("[✓]")
				} else if fp.CompletedBytes > 0 {
					mark = styleCheckDown.Render("[↓]")
				}
				_, base := index.SplitPath(fp.Path)
				meta := fmt.Sprintf(" %5.1f%%  %s/%s  ", fp.Percent, index.FormatBytes(fp.CompletedBytes), index.FormatBytes(fp.TotalBytes))
				budget := max(12, contentW-prefixW-4-len(meta))
				out = append(out, fmt.Sprintf("%s%s%s%s",
					indent, mark, styleMuted.Render(meta), styleFileNorm.Render(truncateFront(base, budget))))
			}
		}
	}
	return out
}

func (m appModel) renderEntryRow(e index.Entry, pinned, active bool, contentW int) []string {
	dirPart, filePart := index.SplitPath(e.Path)
	ptr := "  "
	if active {
		ptr = styleCursor.Render("▸ ")
	}
	badgeStyled, badgePlainW := styleCheckOff.Render("[ ]"), 3
	if pinned {
		badgeStyled, badgePlainW = styleCheckDone.Render("[x]"), 3
	}

	const prefixW = 2 + 7 + 1
	indent := strings.Repeat(" ", prefixW)
	sizeStr := e.SizeLabel

	nameStyle := styleFileNorm
	sizeStyle := styleSize
	if active {
		nameStyle = styleFileHi
		sizeStyle = styleSizeHi
	} else if pinned {
		nameStyle = styleFilePin
	}

	availFirst := max(16, contentW-prefixW-len(sizeStr)-2)
	wrapped := wrapText(filePart, availFirst, max(16, contentW-prefixW))

	var out []string
	for idx, seg := range wrapped {
		var line string
		if idx == 0 {
			gap := max(2, contentW-prefixW-lipgloss.Width(seg)-len(sizeStr))
			line = fmt.Sprintf("%s%s %s%s%s", ptr, formatBadgeCol(badgeStyled, badgePlainW), nameStyle.Render(seg), strings.Repeat(" ", gap), sizeStyle.Render(sizeStr))
		} else {
			line = indent + nameStyle.Render(seg)
		}
		if active {
			line = styleRowBg.Width(contentW).Render(line)
		}
		out = append(out, line)
	}

	// Clean deduplicated subtitle: avoid repeating torrent name when folder already begins with it.
	loc := dirPart
	if loc == "" {
		loc = e.TorrentName
	} else if !strings.HasPrefix(strings.ToLower(loc), strings.ToLower(e.TorrentName)) {
		loc = e.TorrentName + " / " + loc
	}
	line2 := indent + styleDim.Render(truncateFront(loc, max(16, contentW-prefixW)))
	if active {
		line2 = styleRowBg.Width(contentW).Render(line2)
	}
	out = append(out, line2)
	return out
}

func renderProgressBar(pct float64, width int) string {
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	filled := int((pct / 100.0) * float64(width))
	if filled > width {
		filled = width
	}
	return lipgloss.NewStyle().Foreground(lipgloss.Color("42")).Render(strings.Repeat("█", filled)) +
		lipgloss.NewStyle().Foreground(lipgloss.Color("238")).Render(strings.Repeat("░", width-filled))
}

func truncateFront(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	if maxRunes <= 2 {
		return string(runes[len(runes)-maxRunes:])
	}
	return "…" + string(runes[len(runes)-(maxRunes-1):])
}

func truncateRight(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	if maxRunes == 1 {
		return string(runes[:1])
	}
	return string(runes[:maxRunes-1]) + "…"
}

func wrapText(s string, firstWidth, contWidth int) []string {
	if firstWidth < 8 {
		firstWidth = 8
	}
	if contWidth < 8 {
		contWidth = 8
	}
	runes := []rune(s)
	if len(runes) <= firstWidth {
		return []string{s}
	}
	var out []string
	out = append(out, string(runes[:firstWidth]))
	rest := runes[firstWidth:]
	for len(rest) > 0 {
		if len(rest) <= contWidth {
			out = append(out, string(rest))
			break
		}
		out = append(out, string(rest[:contWidth]))
		rest = rest[contWidth:]
	}
	return out
}

func formatDurationShort(d time.Duration) string {
	if d <= 0 {
		return "0m"
	}
	h := int(d.Hours())
	m := int(d.Minutes()) % 60
	if h >= 24 {
		days := h / 24
		remH := h % 24
		if remH == 0 {
			return fmt.Sprintf("%dd", days)
		}
		return fmt.Sprintf("%dd%dh", days, remH)
	}
	if h > 0 {
		if m == 0 {
			return fmt.Sprintf("%dh", h)
		}
		return fmt.Sprintf("%dh%dm", h, m)
	}
	return fmt.Sprintf("%dm", max(1, m))
}

func printDetachSummary(stderr io.Writer, m appModel) {
	if m.stopDaemonOnEnd {
		fmt.Fprintf(stderr, "Stopped torrentpick daemon and closed UI.\n")
		return
	}
	downloading, seeding, done, paused, _, _, _ := m.liveStats()
	fmt.Fprintf(stderr, "Detached from torrentpick daemon (%d downloading, %d seeding, %d paused, %d done).\n",
		downloading, seeding, paused, done)
	fmt.Fprintf(stderr, "Background transfers continue running.\n")
	fmt.Fprintf(stderr, "  Reattach UI:   torrentpick\n")
	fmt.Fprintf(stderr, "  Check status:  torrentpick status\n")
	fmt.Fprintf(stderr, "  Stop daemon:   torrentpick daemon --stop\n")
}

// RunLivePicker launches the unified borderless TUI with catalog search and live daemon transfers.
func RunLivePicker(ctx context.Context, entries []index.Entry, cfg PickerConfig, dc *daemon.Client, health *daemon.HealthStatus, stdin io.Reader, stderr io.Writer) error {
	m := newAppModel(entries, cfg, dc, health)
	if jobs, err := dc.ListJobs(); err == nil {
		m.applyDaemonSnapshot(health, jobs)
	}
	p := tea.NewProgram(
		m,
		tea.WithInput(stdin),
		tea.WithOutput(stderr),
		tea.WithAltScreen(),
		tea.WithMouseCellMotion(),
		tea.WithContext(ctx),
	)
	finalModel, err := p.Run()
	if err != nil {
		return fmt.Errorf("tui failed: %w", err)
	}
	if am, ok := finalModel.(appModel); ok {
		printDetachSummary(stderr, am)
	}
	return nil
}

// RunTransfers launches the exact same unified TUI in transfers-only mode (no torrent args).
func RunTransfers(ctx context.Context, dc *daemon.Client, health *daemon.HealthStatus, stdin io.Reader, stderr io.Writer) error {
	return RunLivePicker(ctx, nil, PickerConfig{}, dc, health, stdin, stderr)
}

// RunStandalonePicker launches the unified TUI in standalone selection mode.
func RunStandalonePicker(ctx context.Context, entries []index.Entry, cfg PickerConfig, stdin io.Reader, stderr io.Writer) ([]index.Entry, error) {
	m := newAppModel(entries, cfg, nil, nil)
	p := tea.NewProgram(
		m,
		tea.WithInput(stdin),
		tea.WithOutput(stderr),
		tea.WithAltScreen(),
		tea.WithMouseCellMotion(),
		tea.WithContext(ctx),
	)
	finalModel, err := p.Run()
	if err != nil {
		return nil, fmt.Errorf("tui failed: %w", err)
	}
	am, ok := finalModel.(appModel)
	if !ok || am.cancelled || !am.confirmed {
		return nil, ErrCancelled
	}
	return am.selectedEntries(), nil
}
