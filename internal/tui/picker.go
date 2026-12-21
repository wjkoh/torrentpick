// Package tui provides the Bubble Tea interactive split-pane file picker and
// live daemon monitoring dashboard for torrentpick.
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

// PickerConfig controls initial state and transfer options for the picker TUI.
type PickerConfig struct {
	Query        string
	OutDir       string
	Flatten      bool
	SeedTime     int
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
		return "Name A-Z"
	case sortSizeDesc:
		return "Largest"
	case sortSizeAsc:
		return "Smallest"
	default:
		return "Default"
	}
}

type listRow struct {
	entryIdx int
	pinned   bool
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

// entryKey uniquely identifies a file across torrents for matching against live daemon jobs.
func entryKey(torrentPath string, fileIndex int) string {
	return fmt.Sprintf("%s#%d", torrentPath, fileIndex)
}

type pickerModel struct {
	entries     []index.Entry
	searchLower []string
	entryByKey  map[string]int

	query        string
	outDir       string
	flatten      bool
	seedTime     int
	skipExisting bool
	sortBy       sortMode

	// Live unified daemon mode (when dc != nil): selecting starts downloading immediately.
	liveMode bool
	dc       *daemon.Client
	health   *daemon.HealthStatus
	jobs     []daemon.JobStatus
	jobByKey map[string]daemon.JobStatus
	notice   string

	// Standalone fallback mode selection state (when liveMode == false).
	selectedMap map[int]bool
	selectedOrd []int

	// Derived display state.
	pinnedOrd    []int
	filteredIdx  []int
	rows         []listRow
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

func newPickerModel(entries []index.Entry, cfg PickerConfig, dc *daemon.Client, initialHealth *daemon.HealthStatus) pickerModel {
	searchLower := make([]string, len(entries))
	entryByKey := make(map[string]int, len(entries))
	for i, e := range entries {
		searchLower[i] = strings.ToLower(e.TorrentName + " " + e.Path)
		entryByKey[entryKey(e.TorrentPath, e.Index)] = i
	}
	m := pickerModel{
		entries:      entries,
		searchLower:  searchLower,
		entryByKey:   entryByKey,
		query:        cfg.Query,
		outDir:       cfg.OutDir,
		flatten:      cfg.Flatten,
		seedTime:     cfg.SeedTime,
		skipExisting: cfg.SkipExisting,
		liveMode:     dc != nil,
		dc:           dc,
		health:       initialHealth,
		jobByKey:     make(map[string]daemon.JobStatus),
		selectedMap:  make(map[int]bool),
		width:        128,
		height:       36,
	}
	m.rebuildList()
	return m
}

func (m pickerModel) Init() tea.Cmd {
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

func (m pickerModel) pollDaemonCmd() tea.Cmd {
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

func (m *pickerModel) applyDaemonSnapshot(health *daemon.HealthStatus, jobs []daemon.JobStatus) {
	if health != nil {
		m.health = health
	}
	m.jobs = jobs
	jobByKey := make(map[string]daemon.JobStatus)
	var pinned []int
	seenPinned := make(map[int]bool)

	for _, j := range jobs {
		for _, g := range j.Groups {
			for _, idx := range g.Indices {
				k := entryKey(g.TorrentPath, idx)
				jobByKey[k] = j
				if eIdx, ok := m.entryByKey[k]; ok && !seenPinned[eIdx] {
					seenPinned[eIdx] = true
					pinned = append(pinned, eIdx)
				}
			}
		}
	}
	m.jobByKey = jobByKey
	m.pinnedOrd = pinned
	m.rebuildList()
}

func (m *pickerModel) isEntryPinned(idx int) bool {
	if m.liveMode {
		e := m.entries[idx]
		_, ok := m.jobByKey[entryKey(e.TorrentPath, e.Index)]
		return ok
	}
	return m.selectedMap[idx]
}

func (m *pickerModel) currentPinnedOrder() []int {
	if m.liveMode {
		return m.pinnedOrd
	}
	return m.selectedOrd
}

func (m *pickerModel) rebuildList() {
	curEntry := -1
	if m.cursor >= 0 && m.cursor < len(m.rows) {
		curEntry = m.rows[m.cursor].entryIdx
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

	pinnedOrder := m.currentPinnedOrder()
	rows := make([]listRow, 0, len(pinnedOrder)+len(matches))
	for _, idx := range pinnedOrder {
		if m.isEntryPinned(idx) {
			rows = append(rows, listRow{entryIdx: idx, pinned: true})
		}
	}
	for _, idx := range matches {
		rows = append(rows, listRow{entryIdx: idx, pinned: false})
	}
	m.rows = rows

	if curEntry >= 0 {
		for i, r := range m.rows {
			if r.entryIdx == curEntry {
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

func (m *pickerModel) pinnedCount() int {
	n := 0
	for _, r := range m.rows {
		if !r.pinned {
			break
		}
		n++
	}
	return n
}

func (m *pickerModel) onQueryChanged() {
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

func (m *pickerModel) toggleStandalone(idx int) {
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

func (m *pickerModel) selectedEntries() []index.Entry {
	out := make([]index.Entry, 0, len(m.selectedOrd))
	for _, idx := range m.selectedOrd {
		if m.selectedMap[idx] {
			out = append(out, m.entries[idx])
		}
	}
	return out
}

func (m *pickerModel) selectedTotalBytes() int64 {
	var total int64
	for _, idx := range m.selectedOrd {
		if m.selectedMap[idx] {
			total += m.entries[idx].SizeBytes
		}
	}
	return total
}

func (m pickerModel) liveStats() (activeCount, doneCount, pausedCount, totalPeers int, totalRate float64) {
	for _, j := range m.jobs {
		switch j.State {
		case daemon.JobDownloading, daemon.JobSeeding:
			activeCount++
			totalPeers += j.ActivePeers
			totalRate += j.RateBytesPerS
		case daemon.JobCompleted:
			doneCount++
		case daemon.JobPaused:
			pausedCount++
		}
	}
	return
}

func (m pickerModel) leftPaneMetrics() (innerW, innerH int) {
	w := max(54, m.width)
	h := max(20, m.height)
	showRight := w >= 92
	extraLines := 0
	if m.notice != "" {
		extraLines = 1
	}
	bodyHeight := max(8, h-7-extraLines)
	leftWidth := w
	if showRight {
		rightWidth := max(38, w*40/100)
		leftWidth = w - rightWidth - 1
	}
	return max(24, leftWidth-4), max(6, bodyHeight-2)
}

func (m pickerModel) sectionBudgets(innerW, innerH, pinCnt, resCnt int) (pinBudget, resBudget int) {
	if pinCnt == 0 {
		return 0, innerH
	}
	if resCnt == 0 {
		// Leave room for the 1-line divider + empty results notice if pane is tall enough.
		if innerH >= 6 {
			return innerH - 2, 2
		}
		return innerH, 0
	}
	// Compute exact rendered lines required by all pinned rows + 1 header line.
	neededPin := 1
	for i := 0; i < pinCnt; i++ {
		neededPin += len(m.renderRow(m.rows[i], i == m.cursor, innerW))
	}
	capRatio := 45
	if m.cursor < pinCnt {
		capRatio = 55
	}
	maxPin := max(3, innerH*capRatio/100)
	// Always keep at least 3 lines for RESULTS (1 header + 1 two-line row) plus 1 divider line.
	if maxPin > innerH-4 {
		maxPin = max(3, innerH-4)
	}
	pinBudget = min(neededPin, maxPin)
	resBudget = max(3, innerH-pinBudget-1)
	return pinBudget, resBudget
}

func (m *pickerModel) visibleItemSlots() int {
	_, innerH := m.leftPaneMetrics()
	slots := max(3, (innerH-2)/2)
	return slots
}

func (m *pickerModel) ensureCursorVisible() {
	pinCnt := m.pinnedCount()
	resCnt := len(m.rows) - pinCnt
	innerW, innerH := m.leftPaneMetrics()
	pinBudget, resBudget := m.sectionBudgets(innerW, innerH, pinCnt, resCnt)

	// Clamp pinnedScroll to valid range.
	if pinCnt == 0 {
		m.pinnedScroll = 0
	} else {
		if m.pinnedScroll < 0 {
			m.pinnedScroll = 0
		}
		if m.pinnedScroll >= pinCnt {
			m.pinnedScroll = pinCnt - 1
		}
		if m.cursor < pinCnt {
			availLines := max(2, pinBudget-1)
			if m.cursor < m.pinnedScroll {
				m.pinnedScroll = m.cursor
			}
			for m.pinnedScroll < m.cursor {
				used := 0
				for i := m.pinnedScroll; i <= m.cursor; i++ {
					used += len(m.renderRow(m.rows[i], i == m.cursor, innerW))
				}
				if used <= availLines {
					break
				}
				m.pinnedScroll++
			}
		} else {
			// When browsing results, pull pinnedScroll back to 0 if all pinned rows fit in pinBudget.
			totalPinLines := 0
			for i := 0; i < pinCnt; i++ {
				totalPinLines += len(m.renderRow(m.rows[i], false, innerW))
			}
			if totalPinLines <= max(2, pinBudget-1) {
				m.pinnedScroll = 0
			}
		}
	}

	// Clamp and adjust resultScroll when cursor is in the results section.
	if resCnt == 0 {
		m.resultScroll = 0
	} else {
		if m.resultScroll < 0 {
			m.resultScroll = 0
		}
		if m.resultScroll >= resCnt {
			m.resultScroll = resCnt - 1
		}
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
					used += len(m.renderRow(m.rows[rowIdx], rowIdx == m.cursor, innerW))
				}
				if used <= availLines {
					break
				}
				m.resultScroll++
			}
		}
	}
}

func (m *pickerModel) liveTriggerEntry(e index.Entry) tea.Cmd {
	k := entryKey(e.TorrentPath, e.Index)
	dc := m.dc
	_, fname := index.SplitPath(e.Path)

	if existing, ok := m.jobByKey[k]; ok {
		switch existing.State {
		case daemon.JobDownloading, daemon.JobSeeding:
			return func() tea.Msg {
				if _, err := dc.PauseJob(existing.ID); err != nil {
					return liveActionMsg{err: err}
				}
				return liveActionMsg{notice: fmt.Sprintf("Paused %s (%s)", fname, existing.ID)}
			}
		case daemon.JobPaused, daemon.JobFailed:
			return func() tea.Msg {
				if _, err := dc.ResumeJob(existing.ID); err != nil {
					return liveActionMsg{err: err}
				}
				return liveActionMsg{notice: fmt.Sprintf("Resumed %s (%s)", fname, existing.ID)}
			}
		case daemon.JobCompleted:
			m.notice = fmt.Sprintf("Already completed: %s", fname)
			return nil
		}
	}

	req := daemon.SubmitJobRequest{
		OutDir:       m.outDir,
		Flatten:      m.flatten,
		SeedTime:     m.seedTime,
		SkipExisting: m.skipExisting,
		Groups:       index.GroupSelected([]index.Entry{e}),
	}
	return func() tea.Msg {
		job, err := dc.SubmitJob(req)
		if err != nil {
			return liveActionMsg{err: err}
		}
		return liveActionMsg{notice: fmt.Sprintf("Downloading %s (%s)", fname, job.ID)}
	}
}

func (m *pickerModel) liveCancelEntry(e index.Entry) tea.Cmd {
	k := entryKey(e.TorrentPath, e.Index)
	existing, ok := m.jobByKey[k]
	if !ok {
		return nil
	}
	dc := m.dc
	_, fname := index.SplitPath(e.Path)
	return func() tea.Msg {
		if err := dc.DeleteJob(existing.ID); err != nil {
			return liveActionMsg{err: err}
		}
		return liveActionMsg{notice: fmt.Sprintf("Cancelled and removed %s (%s)", fname, existing.ID)}
	}
}

func (m *pickerModel) liveClearCompleted() tea.Cmd {
	dc := m.dc
	hasCompleted := false
	for _, j := range m.jobs {
		if j.State == daemon.JobCompleted {
			hasCompleted = true
			break
		}
	}
	if !hasCompleted {
		m.notice = "No completed jobs to clear"
		return nil
	}
	return func() tea.Msg {
		deleted, err := dc.DeleteJobsByState("completed")
		if err != nil {
			return liveActionMsg{err: err}
		}
		return liveActionMsg{notice: fmt.Sprintf("Cleared %d completed job(s)", len(deleted))}
	}
}

func (m pickerModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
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
				m.notice = "Quit cancelled. Still attached to live daemon."
				return m, nil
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

		case tea.KeyPgUp:
			m.cursor = max(0, m.cursor-m.visibleItemSlots())
			m.ensureCursorVisible()
			return m, nil

		case tea.KeyPgDown:
			if len(m.rows) > 0 {
				m.cursor = min(len(m.rows)-1, m.cursor+m.visibleItemSlots())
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
				return m, m.liveTriggerEntry(m.entries[row.entryIdx])
			}
			prevCursor := m.cursor
			m.toggleStandalone(row.entryIdx)
			m.rebuildList()
			if !row.pinned {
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
					return m, m.liveTriggerEntry(m.entries[row.entryIdx])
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
				if row.pinned {
					return m, m.liveCancelEntry(m.entries[row.entryIdx])
				}
			}
			return m, nil

		case tea.KeyCtrlK:
			if m.liveMode {
				return m, m.liveClearCompleted()
			}
			return m, nil

		case tea.KeyCtrlA:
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
					SkipExisting: m.skipExisting,
					Groups:       index.GroupSelected(picked),
				}
				return m, func() tea.Msg {
					job, err := dc.SubmitJob(req)
					if err != nil {
						return liveActionMsg{err: err}
					}
					return liveActionMsg{notice: fmt.Sprintf("Started %d visible file(s) (%s)", limit, job.ID)}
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
			if m.query != "" {
				m.query = ""
				m.onQueryChanged()
			}
			return m, nil

		case tea.KeyCtrlW:
			trimmed := strings.TrimRight(m.query, " ")
			if lastSpace := strings.LastIndexByte(trimmed, ' '); lastSpace >= 0 {
				m.query = trimmed[:lastSpace+1]
			} else {
				m.query = ""
			}
			m.onQueryChanged()
			return m, nil

		case tea.KeyCtrlS:
			m.sortBy = (m.sortBy + 1) % 4
			m.rebuildList()
			return m, nil

		case tea.KeyBackspace:
			if len(m.query) > 0 {
				_, size := utf8.DecodeLastRuneInString(m.query)
				m.query = m.query[:len(m.query)-size]
				m.onQueryChanged()
			}
			return m, nil

		case tea.KeySpace:
			m.query += " "
			m.onQueryChanged()
			return m, nil

		case tea.KeyRunes:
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

// High-contrast 256-color palette tuned for dark and light terminals.
var (
	styleHeaderTitle = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("86"))
	styleHeaderLive  = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("42"))
	styleHeaderMeta  = lipgloss.NewStyle().Foreground(lipgloss.Color("245"))
	styleSearchBox   = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color("86")).Padding(0, 1)
	stylePaneBorder  = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color("240")).Padding(0, 1)
	styleRightBorder = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color("63")).Padding(0, 1)
	styleSectionPin  = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("42"))
	styleSectionRes  = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("250"))
	styleCheckOn     = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("42"))
	styleCheckDown   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("51"))
	styleCheckPause  = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("214"))
	styleCheckErr    = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("196"))
	styleCheckOff    = lipgloss.NewStyle().Foreground(lipgloss.Color("244"))
	styleCursorMark  = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("86"))
	styleFileActive  = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("231"))
	styleFilePinned  = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("120"))
	styleFileNormal  = lipgloss.NewStyle().Foreground(lipgloss.Color("252"))
	stylePathDim     = lipgloss.NewStyle().Foreground(lipgloss.Color("243"))
	styleSizeBadge   = lipgloss.NewStyle().Foreground(lipgloss.Color("221"))
	styleActiveRowBg = lipgloss.NewStyle().Background(lipgloss.Color("236"))
	styleLabel       = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("111"))
	styleFooter      = lipgloss.NewStyle().Foreground(lipgloss.Color("245"))
	styleKeyHint     = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("252"))
	styleNotice      = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("220"))
)

func (m pickerModel) View() string {
	w := max(54, m.width)
	h := max(20, m.height)

	if m.confirmQuit {
		active, done, paused, _, _ := m.liveStats()
		dialogW := min(max(54, w-12), 82)
		titleLine := styleCheckPause.Render("Quit torrentpick UI?")
		bodyLine := styleFileActive.Render(fmt.Sprintf(
			"Background downloading and seeding CONTINUE uninterrupted in daemon\n(%d active · %d paused · %d completed).",
			active, paused, done,
		))
		actions := strings.Join([]string{
			fmt.Sprintf("  %s  Detach UI only (daemon keeps running)", styleKeyHint.Render("ESC / Ctrl+C / q")),
			fmt.Sprintf("  %s                 Stop daemon completely now", styleCheckErr.Render("k")),
			fmt.Sprintf("  %s     Cancel and return to TUI", styleKeyHint.Render("Any other key")),
		}, "\n")
		cliHint := stylePathDim.Render("Stop daemon later from CLI: ") + styleHeaderTitle.Render("torrentpick daemon --stop")
		dialogContent := strings.Join([]string{titleLine, "", bodyLine, "", actions, "", cliHint}, "\n")
		dialogBox := lipgloss.NewStyle().
			Border(lipgloss.DoubleBorder()).
			BorderForeground(lipgloss.Color("214")).
			Padding(1, 3).
			Width(dialogW).
			Render(dialogContent)
		return lipgloss.Place(w, h, lipgloss.Center, lipgloss.Center, dialogBox)
	}

	title := styleHeaderTitle.Render("torrentpick")
	var meta string
	if m.liveMode {
		active, done, paused, peers, rate := m.liveStats()
		portStr := ""
		if m.health != nil && m.health.ListenPort > 0 {
			portStr = fmt.Sprintf(" :%d", m.health.ListenPort)
		}
		liveBadge := styleHeaderLive.Render("  ● LIVE DAEMON" + portStr)
		baseMeta := fmt.Sprintf(
			"  |  ↓ %s/s  |  Active:%d Done:%d Paused:%d Peers:%d  |  Sort:%s",
			index.FormatBytes(int64(rate)), active, done, paused, peers, m.sortBy.Label(),
		)
		outBudget := w - lipgloss.Width(title) - lipgloss.Width(liveBadge) - len(baseMeta) - 9
		if outBudget >= 10 {
			baseMeta += "  |  Out:" + truncateFront(m.outDir, outBudget)
		}
		meta = liveBadge + styleHeaderMeta.Render(truncateRight(baseMeta, max(10, w-lipgloss.Width(title)-lipgloss.Width(liveBadge))))
	} else {
		baseMeta := fmt.Sprintf(
			"  %d files  |  Selected: %d (%s)  |  Sort: %s",
			len(m.entries), len(m.selectedOrd), index.FormatBytes(m.selectedTotalBytes()), m.sortBy.Label(),
		)
		outBudget := w - lipgloss.Width(title) - len(baseMeta) - 9
		if outBudget >= 10 {
			baseMeta += "  |  Out:" + truncateFront(m.outDir, outBudget)
		}
		meta = styleHeaderMeta.Render(truncateRight(baseMeta, max(10, w-lipgloss.Width(title))))
	}
	header := title + meta

	matchSummary := fmt.Sprintf("%d / %d files · multi-word & !exclude", len(m.filteredIdx), len(m.entries))
	searchLeft := fmt.Sprintf("%s %s█", styleCursorMark.Render("Search >"), m.query)
	gap := max(2, (w-6)-lipgloss.Width(searchLeft)-len(matchSummary))
	searchBox := styleSearchBox.Width(w - 2).Render(searchLeft + strings.Repeat(" ", gap) + styleHeaderMeta.Render(matchSummary))

	showRight := w >= 92
	extraLines := 0
	if m.notice != "" {
		extraLines = 1
	}
	bodyHeight := max(8, h-7-extraLines)

	var leftWidth, rightWidth int
	if showRight {
		rightWidth = max(38, w*40/100)
		leftWidth = w - rightWidth - 1
	} else {
		leftWidth = w
	}

	leftPane := m.renderLeftPane(leftWidth, bodyHeight)
	var body string
	if showRight {
		rightPane := m.renderRightPane(rightWidth, bodyHeight)
		body = lipgloss.JoinHorizontal(lipgloss.Top, leftPane, " ", rightPane)
	} else {
		body = leftPane
	}

	var footerParts []string
	if m.liveMode {
		footerParts = []string{
			styleKeyHint.Render("TAB/ENTER") + " download/pause",
			styleKeyHint.Render("↑/↓") + " move",
			styleKeyHint.Render("Ctrl+D") + " cancel",
			styleKeyHint.Render("Ctrl+U") + " clear",
			styleKeyHint.Render("Ctrl+S") + " sort",
			styleKeyHint.Render("Ctrl+K") + " clean done",
			styleKeyHint.Render("ESC/q") + " detach UI (daemon stays running)",
		}
		if lipgloss.Width(strings.Join(footerParts, "  ")) > w {
			footerParts = []string{
				styleKeyHint.Render("TAB/ENTER") + " start/pause",
				styleKeyHint.Render("↑/↓") + " move",
				styleKeyHint.Render("Ctrl+D") + " cancel",
				styleKeyHint.Render("Ctrl+U") + " clear",
				styleKeyHint.Render("Ctrl+S") + " sort",
				styleKeyHint.Render("ESC/q") + " detach",
			}
		}
	} else {
		footerParts = []string{
			styleKeyHint.Render("TAB") + " toggle [x]",
			styleKeyHint.Render("↑/↓") + " move",
			styleKeyHint.Render("Ctrl+U") + " clear",
			styleKeyHint.Render("Ctrl+S") + " sort",
			styleKeyHint.Render("Ctrl+A") + " all",
			styleKeyHint.Render("Ctrl+X") + " none",
			styleKeyHint.Render("ENTER") + " download",
			styleKeyHint.Render("ESC") + " quit",
		}
	}
	footer := styleFooter.Render(strings.Join(footerParts, "  "))

	sections := []string{header, searchBox, body}
	if m.notice != "" {
		sections = append(sections, styleNotice.Render("» "+m.notice))
	}
	sections = append(sections, footer)
	return strings.Join(sections, "\n")
}

func (m pickerModel) renderLeftPane(paneWidth, paneHeight int) string {
	innerW := max(24, paneWidth-4)
	innerH := max(6, paneHeight-2)

	var lines []string
	pinCnt := m.pinnedCount()
	resCnt := len(m.rows) - pinCnt

	if len(m.rows) == 0 {
		lines = append(lines, stylePathDim.Render("No matching files. Press Ctrl+U to clear search."))
		return stylePaneBorder.Width(paneWidth - 2).Height(innerH).Render(strings.Join(lines, "\n"))
	}

	pinBudget, _ := m.sectionBudgets(innerW, innerH, pinCnt, resCnt)

	// Sticky pinned section: stays visibly anchored at the top regardless of search
	// query changes or scrolling inside the RESULTS section below.
	if pinCnt > 0 && pinBudget > 0 {
		var pinLines []string
		startPin := max(0, min(m.pinnedScroll, pinCnt-1))
		shownPin := 0
		for i := startPin; i < pinCnt && len(pinLines) < pinBudget-1; i++ {
			rowLines := m.renderRow(m.rows[i], i == m.cursor, innerW)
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

		scrollHint := ""
		if shownPin < pinCnt {
			scrollHint = fmt.Sprintf(" · showing %d-%d/%d", startPin+1, startPin+shownPin, pinCnt)
		}
		var pinHeader string
		if m.liveMode {
			active, done, _, _, rate := m.liveStats()
			pinHeader = styleSectionPin.Render(fmt.Sprintf("★ PINNED LIVE TRANSFERS (%d · %d active · %d done · ↓ %s/s%s)",
				pinCnt, active, done, index.FormatBytes(int64(rate)), scrollHint))
		} else {
			pinHeader = styleSectionPin.Render(fmt.Sprintf("★ PINNED SELECTED (%d · %s%s)",
				pinCnt, index.FormatBytes(m.selectedTotalBytes()), scrollHint))
		}
		lines = append(lines, pinHeader)
		lines = append(lines, pinLines...)
	}

	// Independent scrolling RESULTS section below the sticky pinned block.
	if pinCnt > 0 && len(lines) < innerH {
		lines = append(lines, stylePathDim.Render(strings.Repeat("─", min(innerW, 56))))
	}
	if len(lines) < innerH {
		if resCnt == 0 {
			lines = append(lines, styleSectionRes.Render("RESULTS (0 matches)"))
			if len(lines) < innerH {
				lines = append(lines, stylePathDim.Render("No unpinned matches. Press Ctrl+U to clear search."))
			}
		} else {
			lines = append(lines, styleSectionRes.Render(fmt.Sprintf("RESULTS (%d matches)", resCnt)))
			startRes := max(0, min(m.resultScroll, resCnt-1))
			for i := startRes; i < resCnt && len(lines) < innerH; i++ {
				rowIdx := pinCnt + i
				for _, l := range m.renderRow(m.rows[rowIdx], rowIdx == m.cursor, innerW) {
					if len(lines) >= innerH {
						break
					}
					lines = append(lines, l)
				}
			}
		}
	}

	return stylePaneBorder.Width(paneWidth - 2).Height(innerH).Render(strings.Join(lines, "\n"))
}

func (m pickerModel) renderBadge(e index.Entry, pinned bool) (styled string, plainWidth int, job *daemon.JobStatus) {
	if m.liveMode {
		if j, ok := m.jobByKey[entryKey(e.TorrentPath, e.Index)]; ok {
			switch j.State {
			case daemon.JobCompleted:
				return styleCheckOn.Render("[✓]"), 3, &j
			case daemon.JobDownloading, daemon.JobSeeding:
				txt := fmt.Sprintf("[↓%3.0f%%]", j.Percent)
				return styleCheckDown.Render(txt), lipgloss.Width(txt), &j
			case daemon.JobPaused:
				txt := fmt.Sprintf("[⏸%3.0f%%]", j.Percent)
				return styleCheckPause.Render(txt), lipgloss.Width(txt), &j
			case daemon.JobFailed:
				return styleCheckErr.Render("[!]"), 3, &j
			}
		}
		return styleCheckOff.Render("[ ]"), 3, nil
	}
	if pinned || m.selectedMap[m.entryByKey[entryKey(e.TorrentPath, e.Index)]] {
		return styleCheckOn.Render("[x]"), 3, nil
	}
	return styleCheckOff.Render("[ ]"), 3, nil
}

func (m pickerModel) renderRow(row listRow, active bool, innerW int) []string {
	e := m.entries[row.entryIdx]
	dirPart, filePart := index.SplitPath(e.Path)

	pointer := "  "
	if active {
		pointer = styleCursorMark.Render("▸ ")
	}
	badge, badgeW, job := m.renderBadge(e, row.pinned)

	prefixWidth := 2 + badgeW + 1
	indent := strings.Repeat(" ", prefixWidth)
	sizeStr := e.SizeLabel
	availFirst := innerW - prefixWidth - len(sizeStr) - 2
	if availFirst < 16 {
		availFirst = max(12, innerW-prefixWidth)
	}
	wrappedName := wrapText(filePart, availFirst, max(16, innerW-prefixWidth))

	nameStyle := styleFileNormal
	if active {
		nameStyle = styleFileActive
	} else if row.pinned {
		nameStyle = styleFilePinned
	}

	var out []string
	for idx, seg := range wrappedName {
		var line string
		if idx == 0 {
			line = fmt.Sprintf("%s%s %s  %s", pointer, badge, nameStyle.Render(seg), styleSizeBadge.Render(sizeStr))
		} else {
			line = indent + nameStyle.Render(seg)
		}
		if active {
			line = styleActiveRowBg.Width(innerW).Render(line)
		}
		out = append(out, line)
	}

	var secondLine string
	if job != nil && (job.State == daemon.JobDownloading || job.State == daemon.JobSeeding) {
		bar := renderProgressBar(job.Percent, 14)
		stats := fmt.Sprintf(" %s/s · %d peers", index.FormatBytes(int64(job.RateBytesPerS)), job.ActivePeers)
		secondLine = indent + bar + styleHeaderMeta.Render(stats)
	} else if job != nil && job.State == daemon.JobCompleted {
		secondLine = indent + styleCheckOn.Render("Saved") + stylePathDim.Render(" · "+truncateFront(job.OutDir, max(14, innerW-prefixWidth-10)))
	} else if job != nil && job.State == daemon.JobPaused {
		secondLine = indent + styleCheckPause.Render("Paused") + stylePathDim.Render(" · press TAB/ENTER to resume · Ctrl+D to cancel")
	} else {
		loc := "[" + e.TorrentName + "]"
		if dirPart != "" {
			loc += " " + dirPart
		}
		secondLine = indent + stylePathDim.Render(truncateFront(loc, max(16, innerW-prefixWidth)))
	}
	if active {
		secondLine = styleActiveRowBg.Width(innerW).Render(secondLine)
	}
	out = append(out, secondLine)
	return out
}

func (m pickerModel) renderRightPane(paneWidth, paneHeight int) string {
	innerW := max(24, paneWidth-4)
	innerH := max(6, paneHeight-2)

	var lines []string
	lines = append(lines, styleSectionRes.Render("FILE INSPECTOR"))
	if len(m.rows) > 0 && m.cursor >= 0 && m.cursor < len(m.rows) {
		row := m.rows[m.cursor]
		e := m.entries[row.entryIdx]
		dirPart, filePart := index.SplitPath(e.Path)

		if m.liveMode {
			if j, ok := m.jobByKey[entryKey(e.TorrentPath, e.Index)]; ok {
				switch j.State {
				case daemon.JobDownloading, daemon.JobSeeding:
					lines = append(lines, styleCheckDown.Render(fmt.Sprintf("[↓ %.1f%%] %s · %s/s · %d peers",
						j.Percent, j.State, index.FormatBytes(int64(j.RateBytesPerS)), j.ActivePeers)))
					lines = append(lines, renderProgressBar(j.Percent, min(28, innerW)))
				case daemon.JobCompleted:
					lines = append(lines, styleCheckOn.Render("[✓] Completed ("+j.ID+")"))
				case daemon.JobPaused:
					lines = append(lines, styleCheckPause.Render(fmt.Sprintf("[⏸ %.1f%%] Paused (%s)", j.Percent, j.ID)))
				case daemon.JobFailed:
					lines = append(lines, styleCheckErr.Render("[!] Failed: "+truncateRight(j.Error, max(12, innerW-12))))
				}
			} else {
				lines = append(lines, styleCheckOff.Render("[ ] Press TAB or ENTER to start downloading"))
			}
		} else {
			if m.selectedMap[row.entryIdx] {
				lines = append(lines, styleCheckOn.Render("[x] Pinned for download"))
			} else {
				lines = append(lines, styleCheckOff.Render("[ ] Not selected"))
			}
		}

		lines = append(lines, styleLabel.Render("Filename:"))
		for _, seg := range wrapText(filePart, innerW, innerW) {
			lines = append(lines, styleFileActive.Render(seg))
		}
		lines = append(lines, styleLabel.Render("Folder:"))
		if dirPart == "" {
			lines = append(lines, stylePathDim.Render("(torrent root)"))
		} else {
			for _, seg := range wrapText(dirPart, innerW, innerW) {
				lines = append(lines, stylePathDim.Render(seg))
			}
		}
		lines = append(lines, fmt.Sprintf("%s %s",
			styleLabel.Render("Torrent:"),
			styleFileNormal.Render(truncateFront(e.TorrentName, max(10, innerW-9)))))
		lines = append(lines, fmt.Sprintf("%s %s (%d B)  %s %s",
			styleLabel.Render("Size:"),
			styleSizeBadge.Render(e.SizeLabel),
			e.SizeBytes,
			styleLabel.Render("ID:"),
			stylePathDim.Render(e.ID)))
	} else {
		lines = append(lines, stylePathDim.Render("No file highlighted."))
	}

	lines = append(lines, "")
	lines = append(lines, stylePathDim.Render(strings.Repeat("─", innerW)))

	if m.liveMode {
		active, done, _, _, rate := m.liveStats()
		lines = append(lines, styleSectionPin.Render(fmt.Sprintf("LIVE TRANSFERS (%d active · %d done · ↓ %s/s)",
			active, done, index.FormatBytes(int64(rate)))))
		destMode := "nested"
		if m.flatten {
			destMode = "flat"
		}
		lines = append(lines, stylePathDim.Render(fmt.Sprintf("Dest (%s): %s", destMode, truncateFront(m.outDir, max(12, innerW-16)))))

		if len(m.jobs) == 0 {
			lines = append(lines, stylePathDim.Render("Press TAB/ENTER on any file to start immediately."))
			lines = append(lines, stylePathDim.Render("Press ESC anytime to quit UI while downloads run."))
		} else {
			remaining := innerH - len(lines)
			for i, j := range m.jobs {
				if remaining <= 1 && i < len(m.jobs)-1 {
					lines = append(lines, stylePathDim.Render(fmt.Sprintf("... +%d more job(s)", len(m.jobs)-i)))
					break
				}
				label := j.ID
				if len(j.Groups) > 0 && len(j.Groups[0].Files) > 0 {
					_, base := index.SplitPath(j.Groups[0].Files[0])
					if j.SelectedCount > 1 {
						label = fmt.Sprintf("%s (+%d)", base, j.SelectedCount-1)
					} else {
						label = base
					}
				}
				var statusBadge string
				switch j.State {
				case daemon.JobCompleted:
					statusBadge = styleCheckOn.Render("[✓]")
				case daemon.JobDownloading, daemon.JobSeeding:
					statusBadge = styleCheckDown.Render(fmt.Sprintf("[%3.0f%%]", j.Percent))
				case daemon.JobPaused:
					statusBadge = styleCheckPause.Render("[⏸]")
				default:
					statusBadge = styleCheckErr.Render("[!]")
				}
				rateTag := ""
				if j.State == daemon.JobDownloading || j.State == daemon.JobSeeding {
					rateTag = " " + index.FormatBytes(int64(j.RateBytesPerS)) + "/s"
				}
				nameBudget := max(10, innerW-lipgloss.Width(statusBadge)-len(rateTag)-2)
				lines = append(lines, fmt.Sprintf("%s %s%s",
					statusBadge,
					styleFilePinned.Render(truncateFront(label, nameBudget)),
					styleSizeBadge.Render(rateTag)))
				remaining--
			}
		}
	} else {
		lines = append(lines, styleSectionPin.Render(fmt.Sprintf("DOWNLOAD QUEUE (%d · %s)",
			len(m.selectedOrd), index.FormatBytes(m.selectedTotalBytes()))))
		destMode := "nested"
		if m.flatten {
			destMode = "flat"
		}
		lines = append(lines, stylePathDim.Render(fmt.Sprintf("Dest (%s): %s", destMode, truncateFront(m.outDir, max(12, innerW-16)))))
		if len(m.selectedOrd) == 0 {
			lines = append(lines, stylePathDim.Render("Press TAB to pin files here."))
			lines = append(lines, stylePathDim.Render("Pinned files stay visible across searches."))
		} else {
			remaining := innerH - len(lines)
			for i, idx := range m.selectedOrd {
				if remaining <= 1 && i < len(m.selectedOrd)-1 {
					lines = append(lines, stylePathDim.Render(fmt.Sprintf("... +%d more pinned file(s)", len(m.selectedOrd)-i)))
					break
				}
				e := m.entries[idx]
				_, fname := index.SplitPath(e.Path)
				entryText := fmt.Sprintf("%s %s (%s)",
					styleCheckOn.Render("[x]"),
					styleFilePinned.Render(truncateFront(fname, max(12, innerW-len(e.SizeLabel)-8))),
					styleSizeBadge.Render(e.SizeLabel))
				lines = append(lines, entryText)
				remaining--
			}
		}
	}

	if len(lines) > innerH {
		lines = lines[:innerH]
	}

	return styleRightBorder.Width(paneWidth - 2).Height(innerH).Render(strings.Join(lines, "\n"))
}

// truncateFront preserves the trailing end of long paths with a leading ellipsis.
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

// wrapText splits a filename cleanly across lines so every character remains visible.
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

// RunLivePicker launches the unified live daemon split-pane TUI.
func RunLivePicker(ctx context.Context, entries []index.Entry, cfg PickerConfig, dc *daemon.Client, health *daemon.HealthStatus, stdin io.Reader, stderr io.Writer) error {
	m := newPickerModel(entries, cfg, dc, health)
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
	if pm, ok := finalModel.(pickerModel); ok {
		if pm.stopDaemonOnEnd {
			fmt.Fprintf(stderr, "Stopped torrentpick daemon and closed UI.\n")
			return nil
		}
		active, done, paused, _, _ := pm.liveStats()
		fmt.Fprintf(stderr, "Detached from torrentpick daemon (%d active, %d paused, %d completed).\n", active, paused, done)
		fmt.Fprintf(stderr, "Background downloads and seeding are still running.\n")
		fmt.Fprintf(stderr, "  Monitor live:  torrentpick watch\n")
		fmt.Fprintf(stderr, "  Check status:  torrentpick status\n")
		fmt.Fprintf(stderr, "  Stop daemon:   torrentpick daemon --stop\n")
	}
	return nil
}

// RunStandalonePicker launches the split-pane TUI in standalone selection mode.
func RunStandalonePicker(ctx context.Context, entries []index.Entry, cfg PickerConfig, stdin io.Reader, stderr io.Writer) ([]index.Entry, error) {
	m := newPickerModel(entries, cfg, nil, nil)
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
	pm, ok := finalModel.(pickerModel)
	if !ok || pm.cancelled || !pm.confirmed {
		return nil, ErrCancelled
	}
	return pm.selectedEntries(), nil
}
