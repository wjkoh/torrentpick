package tui

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/wjkoh/torrentpick/internal/daemon"
	"github.com/wjkoh/torrentpick/internal/index"
)

type watchTickMsg time.Time

type watchDataMsg struct {
	health *daemon.HealthStatus
	jobs   []daemon.JobStatus
	err    error
}

type watchModel struct {
	client      *daemon.Client
	health      *daemon.HealthStatus
	jobs        []daemon.JobStatus
	cursor      int
	showDetails bool
	width       int
	height      int
	notice      string
	errMsg      string
}

func newWatchModel(c *daemon.Client) watchModel {
	return watchModel{
		client:      c,
		showDetails: true,
		width:       120,
		height:      34,
	}
}

func (m watchModel) fetchCmd() tea.Cmd {
	return func() tea.Msg {
		if m.client == nil {
			return watchDataMsg{}
		}
		h, err := m.client.Health()
		if err != nil {
			return watchDataMsg{err: err}
		}
		jobs, err := m.client.ListJobs()
		return watchDataMsg{health: h, jobs: jobs, err: err}
	}
}

func watchTickCmd() tea.Cmd {
	return tea.Tick(1*time.Second, func(t time.Time) tea.Msg {
		return watchTickMsg(t)
	})
}

func (m watchModel) Init() tea.Cmd {
	return tea.Batch(m.fetchCmd(), watchTickCmd())
}

func (m watchModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		return m, nil
	case watchTickMsg:
		return m, tea.Batch(m.fetchCmd(), watchTickCmd())
	case watchDataMsg:
		if msg.err != nil {
			m.errMsg = msg.err.Error()
			return m, nil
		}
		m.errMsg = ""
		m.health = msg.health
		m.jobs = msg.jobs
		if len(m.jobs) == 0 {
			m.cursor = 0
		} else if m.cursor >= len(m.jobs) {
			m.cursor = len(m.jobs) - 1
		}
		return m, nil
	case tea.KeyMsg:
		switch msg.String() {
		case "q", "esc", "ctrl+c":
			return m, tea.Quit
		case "up", "k":
			if m.cursor > 0 {
				m.cursor--
			}
			return m, nil
		case "down", "j":
			if m.cursor < len(m.jobs)-1 {
				m.cursor++
			}
			return m, nil
		case "v":
			m.showDetails = !m.showDetails
			return m, nil
		case "p":
			if m.client != nil && m.cursor >= 0 && m.cursor < len(m.jobs) {
				id := m.jobs[m.cursor].ID
				if _, err := m.client.PauseJob(id); err != nil {
					m.notice = "pause error: " + err.Error()
				} else {
					m.notice = "paused " + id
				}
				return m, m.fetchCmd()
			}
		case "r":
			if m.client != nil && m.cursor >= 0 && m.cursor < len(m.jobs) {
				id := m.jobs[m.cursor].ID
				if _, err := m.client.ResumeJob(id); err != nil {
					m.notice = "resume error: " + err.Error()
				} else {
					m.notice = "resumed " + id
				}
				return m, m.fetchCmd()
			}
		case "d", "x":
			if m.client != nil && m.cursor >= 0 && m.cursor < len(m.jobs) {
				id := m.jobs[m.cursor].ID
				if err := m.client.DeleteJob(id); err != nil {
					m.notice = "remove error: " + err.Error()
				} else {
					m.notice = "removed " + id
				}
				return m, m.fetchCmd()
			}
		case "c":
			if m.client != nil {
				deleted, err := m.client.DeleteJobsByState("completed")
				if err != nil {
					m.notice = "clear error: " + err.Error()
				} else {
					m.notice = fmt.Sprintf("cleared %d completed job(s)", len(deleted))
				}
				return m, m.fetchCmd()
			}
		}
	}
	return m, nil
}

func (m watchModel) View() string {
	w := max(64, m.width)
	innerW := max(40, w-6)
	innerH := max(10, m.height-5)

	header := styleHeaderTitle.Render("torrentpick watch")
	if m.health != nil {
		header += styleHeaderMeta.Render(fmt.Sprintf("  PID %d  |  Port %d  |  Active %d/%d  |  Uptime %ds  |  FD %d",
			m.health.PID, m.health.ListenPort, m.health.ActiveJobs, m.health.TotalJobs, m.health.UptimeSec, m.health.FDLimit))
	}

	var lines []string
	if m.errMsg != "" {
		lines = append(lines, styleLabel.Render("Daemon disconnected: ")+truncateRight(m.errMsg, innerW-22))
	} else if len(m.jobs) == 0 {
		lines = append(lines, stylePathDim.Render("No jobs in daemon queue. Run 'torrentpick -o ./out ~/torrents/*.torrent' to start."))
	} else {
		for i, j := range m.jobs {
			if len(lines) >= innerH-2 {
				break
			}
			ptr := "  "
			if i == m.cursor {
				ptr = styleCursorMark.Render("▸ ")
			}
			bar := renderProgressBar(j.Percent, 18)
			stateStyle := styleFileNormal
			switch j.State {
			case daemon.JobCompleted:
				stateStyle = styleCheckOn
			case daemon.JobDownloading, daemon.JobSeeding:
				stateStyle = styleHeaderTitle
			case daemon.JobPaused:
				stateStyle = styleSizeBadge
			case daemon.JobFailed:
				stateStyle = styleCheckErr
			}
			statsText := fmt.Sprintf(" %5.1f%%  %s/%s  ↓%s/s  ↑%s/s  peers:%d (seed:%d)",
				j.Percent,
				index.FormatBytes(j.CompletedBytes),
				index.FormatBytes(j.TotalBytes),
				index.FormatBytes(int64(j.RateBytesPerS)),
				index.FormatBytes(int64(j.UploadRateBPS)),
				j.ActivePeers,
				j.ConnectedSeeders,
			)
			maxStats := max(10, innerW-42)
			line1 := fmt.Sprintf("%s%-7s %s %s%s",
				ptr,
				j.ID,
				stateStyle.Render(fmt.Sprintf("%-11s", j.State)),
				bar,
				truncateRight(statsText, maxStats),
			)
			if i == m.cursor {
				line1 = styleActiveRowBg.Width(innerW).Render(line1)
			}
			lines = append(lines, line1)

			if m.showDetails && i == m.cursor && len(j.Torrents) > 0 {
				for _, tp := range j.Torrents {
					if len(lines) >= innerH-2 {
						break
					}
					sharedNote := ""
					if tp.SharedJobs > 1 {
						sharedNote = fmt.Sprintf(" (shared x%d)", tp.SharedJobs)
					}
					torLine := fmt.Sprintf("   [%s]%s %5.1f%%  ↓%s/s ↑%s/s  peers:%d seed:%d",
						truncateFront(tp.TorrentName, 24),
						sharedNote,
						tp.Percent,
						index.FormatBytes(int64(tp.DownloadRateBPS)),
						index.FormatBytes(int64(tp.UploadRateBPS)),
						tp.ActivePeers,
						tp.ConnectedSeeders,
					)
					lines = append(lines, styleSectionRes.Render(truncateRight(torLine, innerW)))
					for _, fp := range tp.Files {
						if len(lines) >= innerH-2 {
							break
						}
						badge := styleCheckOff.Render("[ ]")
						if fp.Saved {
							badge = styleCheckOn.Render("[✓]")
						} else if fp.CompletedBytes > 0 {
							badge = styleCheckDown.Render("[↓]")
						}
						_, base := index.SplitPath(fp.Path)
						meta := fmt.Sprintf(" %5.1f%% %s/%s  ", fp.Percent, index.FormatBytes(fp.CompletedBytes), index.FormatBytes(fp.TotalBytes))
						nameBudget := max(12, innerW-len(meta)-10)
						lines = append(lines, fmt.Sprintf("     %s%s%s",
							badge,
							styleHeaderMeta.Render(meta),
							styleFileNormal.Render(truncateFront(base, nameBudget))))
					}
				}
			} else {
				var fileNames []string
				for _, g := range j.Groups {
					for _, f := range g.Files {
						_, base := index.SplitPath(f)
						fileNames = append(fileNames, base)
					}
				}
				destStr := truncateFront(j.OutDir, 24)
				prefix := fmt.Sprintf("         %d file(s) -> %s  ", j.SelectedCount, destStr)
				budget := max(10, innerW-len(prefix))
				summary := prefix + truncateRight("["+strings.Join(fileNames, ", ")+"]", budget)
				lines = append(lines, stylePathDim.Render(truncateRight(summary, innerW)))
			}

			if j.Error != "" && len(lines) < innerH-1 {
				lines = append(lines, styleCheckErr.Render(truncateRight("         error: "+j.Error, innerW)))
			}
		}
	}

	if m.notice != "" && len(lines) < innerH {
		lines = append(lines, "", styleSectionPin.Render(truncateRight("» "+m.notice, innerW)))
	}

	box := stylePaneBorder.Width(w - 2).Height(innerH).Render(strings.Join(lines, "\n"))
	footerRaw := styleKeyHint.Render("↑/↓") + " select  " +
		styleKeyHint.Render("v") + " files  " +
		styleKeyHint.Render("p") + " pause  " +
		styleKeyHint.Render("r") + " resume  " +
		styleKeyHint.Render("d") + " remove  " +
		styleKeyHint.Render("c") + " clear  " +
		styleKeyHint.Render("q") + " quit (daemon keeps running)"
	if lipgloss.Width(footerRaw) > w {
		footerRaw = styleKeyHint.Render("↑/↓") + " " +
			styleKeyHint.Render("v") + ":files " +
			styleKeyHint.Render("p") + ":pause " +
			styleKeyHint.Render("r") + ":resume " +
			styleKeyHint.Render("d") + ":del " +
			styleKeyHint.Render("c") + ":clear " +
			styleKeyHint.Render("q") + ":quit"
	}
	footer := styleFooter.Render(footerRaw)
	return strings.Join([]string{header, box, footer}, "\n")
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

func truncateRight(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes || maxRunes <= 1 {
		return s
	}
	return string(runes[:maxRunes-1]) + "…"
}

// RunWatch launches the interactive live daemon job dashboard TUI.
func RunWatch(ctx context.Context, client *daemon.Client, stdin io.Reader, stderr io.Writer) error {
	p := tea.NewProgram(
		newWatchModel(client),
		tea.WithInput(stdin),
		tea.WithOutput(stderr),
		tea.WithAltScreen(),
		tea.WithContext(ctx),
	)
	_, err := p.Run()
	return err
}
