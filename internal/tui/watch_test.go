package tui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/wjkoh/torrentpick/internal/daemon"
	"github.com/wjkoh/torrentpick/internal/index"
)

func TestWatchModelRenderToggleAndWidthClamping(t *testing.T) {
	m := newWatchModel(nil)
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 96, Height: 26})
	m = updated.(watchModel)

	updated, _ = m.Update(watchDataMsg{
		health: &daemon.HealthStatus{
			Status:     "ok",
			PID:        9999,
			ListenPort: 54321,
			ActiveJobs: 1,
			TotalJobs:  2,
			UptimeSec:  120,
			FDLimit:    10240,
		},
		jobs: []daemon.JobStatus{
			{
				ID:               "job-1",
				State:            daemon.JobDownloading,
				OutDir:           "/Users/you/downloads/open-datasets",
				SelectedCount:    2,
				CompletedBytes:   150 * 1024 * 1024,
				TotalBytes:       500 * 1024 * 1024,
				Percent:          30.0,
				RateBytesPerS:    6_200_000,
				UploadRateBPS:    420_000,
				ActivePeers:      18,
				ConnectedSeeders: 4,
				Groups: []index.Group{{
					TorrentName: "OpenClimate_2026_Extremely_Long_Archive_Bundle_Name",
					Files: []string{
						"datasets/global_surface_temperature_daily_1950_2026_v3.parquet",
						"datasets/ocean_salinity_profiles_1980_2026_v2.parquet",
					},
				}},
				Torrents: []daemon.TorrentProgress{{
					TorrentName:      "OpenClimate_2026_Extremely_Long_Archive_Bundle_Name",
					SharedJobs:       2,
					Percent:          30.0,
					DownloadRateBPS:  6_200_000,
					UploadRateBPS:    420_000,
					ActivePeers:      18,
					ConnectedSeeders: 4,
					PendingPeers:     5,
					Files: []daemon.FileProgress{
						{
							Index:          1,
							Path:           "datasets/global_surface_temperature_daily_1950_2026_v3.parquet",
							CompletedBytes: 150 * 1024 * 1024,
							TotalBytes:     300 * 1024 * 1024,
							Percent:        50.0,
						},
						{
							Index:          2,
							Path:           "datasets/ocean_salinity_profiles_1980_2026_v2.parquet",
							CompletedBytes: 0,
							TotalBytes:     200 * 1024 * 1024,
							Percent:        0,
						},
					},
				}},
			},
			{
				ID:            "job-2",
				State:         daemon.JobCompleted,
				OutDir:        "/Users/you/downloads/sintel",
				SelectedCount: 1,
				Percent:       100,
				Groups: []index.Group{{
					TorrentName: "Sintel_archive",
					Files:       []string{"Sintel_meta.xml"},
				}},
			},
		},
	})
	m = updated.(watchModel)

	viewExpanded := m.View()
	if !strings.Contains(viewExpanded, "(shared x2)") {
		t.Errorf("expected shared swarm annotation in expanded watch view:\n%s", viewExpanded)
	}
	if !strings.Contains(viewExpanded, "[↓]") {
		t.Errorf("expected per-file [↓] badge in expanded watch view")
	}

	// Verify no rendered line exceeds terminal width (prevents macOS box border clipping).
	for idx, line := range strings.Split(viewExpanded, "\n") {
		if w := lipgloss.Width(line); w > m.width {
			t.Errorf("expanded watch line %d width %d exceeds terminal width %d: %q", idx, w, m.width, line)
		}
	}

	// Press 'v' to collapse file breakdown, 'j' to move to job-2, 'q' to quit.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'v'}})
	m = updated.(watchModel)
	if m.showDetails {
		t.Fatal("expected 'v' to collapse details")
	}
	viewCollapsed := m.View()
	if strings.Contains(viewCollapsed, "(shared x2)") {
		t.Error("expected collapsed view to hide per-torrent breakdown")
	}

	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}})
	m = updated.(watchModel)
	if m.cursor != 1 {
		t.Fatalf("expected cursor 1 after 'j', got %d", m.cursor)
	}

	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'q'}})
	if cmd == nil {
		t.Fatal("expected 'q' to return tea.Quit cmd")
	}
}
