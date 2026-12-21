package tui

import (
	"fmt"
	"html"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"

	"github.com/wjkoh/torrentpick/internal/daemon"
	"github.com/wjkoh/torrentpick/internal/index"
)

func demoEntries() []index.Entry {
	return []index.Entry{
		{
			ID:          "0:1",
			TorrentPath: "/Users/you/torrents/OpenClimate_2026.torrent",
			TorrentName: "OpenClimate_2026",
			Index:       1,
			Path:        "OpenClimate_2026/global/surface_temperature_daily_1950_2026_v3.parquet",
			SizeLabel:   "412.50 MiB",
			SizeBytes:   432_537_600,
		},
		{
			ID:          "0:2",
			TorrentPath: "/Users/you/torrents/OpenClimate_2026.torrent",
			TorrentName: "OpenClimate_2026",
			Index:       2,
			Path:        "OpenClimate_2026/global/ocean_salinity_profiles_1980_2026_v2.parquet",
			SizeLabel:   "286.40 MiB",
			SizeBytes:   300_312_166,
		},
		{
			ID:          "0:3",
			TorrentPath: "/Users/you/torrents/OpenClimate_2026.torrent",
			TorrentName: "OpenClimate_2026",
			Index:       3,
			Path:        "OpenClimate_2026/docs/station_metadata_schema.json",
			SizeLabel:   "184.00 KiB",
			SizeBytes:   188_416,
		},
		{
			ID:          "1:1",
			TorrentPath: "/Users/you/torrents/Sintel_archive.torrent",
			TorrentName: "Sintel_archive",
			Index:       1,
			Path:        "Sintel_meta.xml",
			SizeLabel:   "1.32 KiB",
			SizeBytes:   1_352,
		},
		{
			ID:          "1:2",
			TorrentPath: "/Users/you/torrents/Sintel_archive.torrent",
			TorrentName: "Sintel_archive",
			Index:       2,
			Path:        "Sintel.2010.1080p.mkv",
			SizeLabel:   "980.25 MiB",
			SizeBytes:   1_027_866_624,
		},
		{
			ID:          "1:3",
			TorrentPath: "/Users/you/torrents/Sintel_archive.torrent",
			TorrentName: "Sintel_archive",
			Index:       3,
			Path:        "Poster_thumb.jpg",
			SizeLabel:   "5.70 KiB",
			SizeBytes:   5_836,
		},
		{
			ID:          "2:1",
			TorrentPath: "/Users/you/torrents/WikiDump_2026.torrent",
			TorrentName: "WikiDump_2026",
			Index:       1,
			Path:        "enwiki-20261201-abstract.xml.gz",
			SizeLabel:   "824.10 MiB",
			SizeBytes:   864_131_481,
		},
	}
}

func demoDaemonJobs(entries []index.Entry) (*daemon.HealthStatus, []daemon.JobStatus) {
	health := &daemon.HealthStatus{
		Status:     "ok",
		PID:        48210,
		ListenPort: 51413,
		ActiveJobs: 1,
		TotalJobs:  3,
		UptimeSec:  642,
		FDLimit:    10240,
	}
	jobs := []daemon.JobStatus{
		{
			ID:               "job-1",
			State:            daemon.JobDownloading,
			OutDir:           "/Users/you/downloads/open-archives",
			SelectedCount:    2,
			CompletedBytes:   285_000_000,
			TotalBytes:       732_849_766,
			Percent:          38.9,
			RateBytesPerS:    11_420_000,
			UploadRateBPS:    640_000,
			ActivePeers:      24,
			ConnectedSeeders: 6,
			Groups: []index.Group{{
				TorrentPath: entries[0].TorrentPath,
				TorrentName: entries[0].TorrentName,
				Indices:     []int{1, 2},
				Files:       []string{entries[0].Path, entries[1].Path},
			}},
			Torrents: []daemon.TorrentProgress{{
				TorrentName:      entries[0].TorrentName,
				Percent:          38.9,
				DownloadRateBPS:  11_420_000,
				UploadRateBPS:    640_000,
				ActivePeers:      24,
				ConnectedSeeders: 6,
				PendingPeers:     4,
				Files: []daemon.FileProgress{
					{
						Index:          1,
						Path:           entries[0].Path,
						CompletedBytes: 285_000_000,
						TotalBytes:     entries[0].SizeBytes,
						Percent:        65.9,
					},
					{
						Index:          2,
						Path:           entries[1].Path,
						CompletedBytes: 0,
						TotalBytes:     entries[1].SizeBytes,
						Percent:        0,
					},
				},
			}},
		},
		{
			ID:             "job-2",
			State:          daemon.JobSeeding,
			OutDir:         "/Users/you/downloads/open-archives",
			SelectedCount:  1,
			CompletedBytes: entries[3].SizeBytes,
			TotalBytes:     entries[3].SizeBytes,
			UploadedBytes:  int64(float64(entries[3].SizeBytes) * 1.42),
			Ratio:          1.42,
			SeedRatio:      2.0,
			SeedTime:       4320,
			SeedElapsedSec: 7200,
			UploadRateBPS:  2_520_000,
			ActivePeers:    6,
			Percent:        100,
			Groups: []index.Group{{
				TorrentPath: entries[3].TorrentPath,
				TorrentName: entries[3].TorrentName,
				Indices:     []int{1},
				Files:       []string{entries[3].Path},
			}},
			Torrents: []daemon.TorrentProgress{{
				TorrentName: entries[3].TorrentName,
				Percent:     100,
				Files: []daemon.FileProgress{{
					Index:          1,
					Path:           entries[3].Path,
					CompletedBytes: entries[3].SizeBytes,
					TotalBytes:     entries[3].SizeBytes,
					Percent:        100,
					Saved:          true,
				}},
			}},
		},
		{
			ID:             "job-3",
			State:          daemon.JobPaused,
			OutDir:         "/Users/you/downloads/open-archives",
			SelectedCount:  1,
			CompletedBytes: 185_000_000,
			TotalBytes:     entries[6].SizeBytes,
			Percent:        21.4,
			Groups: []index.Group{{
				TorrentPath: entries[6].TorrentPath,
				TorrentName: entries[6].TorrentName,
				Indices:     []int{1},
				Files:       []string{entries[6].Path},
			}},
		},
	}
	return health, jobs
}

// TestRenderScreenshotSVGs validates that all three flagship TUI views render
// cleanly to ANSI-styled SVG screenshots. When TORRENTPICK_GEN_SCREENSHOTS=1 is
// set, it writes docs/screenshots/*.svg for README.md.
func TestRenderScreenshotSVGs(t *testing.T) {
	prev := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.ANSI256)
	defer lipgloss.SetColorProfile(prev)

	entries := demoEntries()
	health, jobs := demoDaemonJobs(entries)
	dc := daemon.NewClient(t.TempDir())

	// 1. Unified borderless live TUI (catalog search + sticky live transfers)
	liveModel := newAppModel(entries, PickerConfig{
		OutDir:       "/Users/you/downloads/open-archives",
		SkipExisting: true,
	}, dc, health)
	liveModel.width = 104
	liveModel.height = 24
	liveModel.applyDaemonSnapshot(health, jobs)
	liveModel.cursor = 0
	liveSVG := renderANSIToSVG("torrentpick -o ~/downloads/open-archives ~/torrents/*.torrent", liveModel.View(), 104)

	// 2. Centered two-step detach confirmation modal
	modalModel := liveModel
	modalModel.confirmQuit = true
	modalSVG := renderANSIToSVG("torrentpick - Detach UI Confirmation", modalModel.View(), 104)

	// 3. Same unified TUI reattached in transfers-only mode (`torrentpick` with no args)
	transfersModel := newAppModel(nil, PickerConfig{}, dc, health)
	transfersModel.width = 104
	transfersModel.height = 19
	transfersModel.applyDaemonSnapshot(health, jobs)
	transfersModel.expandedJob["job-1"] = true
	transfersModel.cursor = 0
	watchSVG := renderANSIToSVG("torrentpick", transfersModel.View(), 104)

	for name, content := range map[string]string{
		"tui-live.svg":       liveSVG,
		"tui-transfers.svg":  watchSVG,
		"tui-quit-modal.svg": modalSVG,
	} {
		if !strings.HasPrefix(content, "<svg ") || !strings.HasSuffix(strings.TrimSpace(content), "</svg>") {
			t.Fatalf("%s is not valid SVG", name)
		}
		if os.Getenv("TORRENTPICK_GEN_SCREENSHOTS") == "1" {
			outPath := filepath.Join("..", "..", "docs", "screenshots", name)
			if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(outPath, []byte(content), 0o644); err != nil {
				t.Fatalf("write %s: %v", outPath, err)
			}
		}
	}
}

type ansiSpan struct {
	text string
	fg   string
	bg   string
	bold bool
}

func xterm256ToHex(n int) string {
	standard := []string{
		"#0d1117", "#ff7b72", "#3fb950", "#d29922", "#58a6ff", "#bc8cff", "#39c5cf", "#c9d1d9",
		"#484f58", "#ffa198", "#56d364", "#e3b341", "#79c0ff", "#d2a8ff", "#56d4dd", "#f0f6fc",
	}
	if n >= 0 && n < 16 {
		return standard[n]
	}
	if n >= 16 && n <= 231 {
		idx := n - 16
		r := idx / 36
		g := (idx % 36) / 6
		b := idx % 6
		levels := []int{0, 95, 135, 175, 215, 255}
		return fmt.Sprintf("#%02x%02x%02x", levels[r], levels[g], levels[b])
	}
	if n >= 232 && n <= 255 {
		v := 8 + (n-232)*10
		return fmt.Sprintf("#%02x%02x%02x", v, v, v)
	}
	return "#e6edf3"
}

func parseANSILine(line string) []ansiSpan {
	const defaultFG = "#e6edf3"
	var spans []ansiSpan
	fg, bg, bold := defaultFG, "", false
	var cur strings.Builder

	flush := func() {
		if cur.Len() > 0 {
			spans = append(spans, ansiSpan{text: cur.String(), fg: fg, bg: bg, bold: bold})
			cur.Reset()
		}
	}

	for i := 0; i < len(line); {
		if line[i] == 0x1b && i+1 < len(line) && line[i+1] == '[' {
			end := i + 2
			for end < len(line) && line[end] != 'm' {
				end++
			}
			if end < len(line) && line[end] == 'm' {
				flush()
				codes := strings.Split(line[i+2:end], ";")
				for ci := 0; ci < len(codes); ci++ {
					c, _ := strconv.Atoi(codes[ci])
					switch {
					case c == 0:
						fg, bg, bold = defaultFG, "", false
					case c == 1:
						bold = true
					case c == 22:
						bold = false
					case c == 39:
						fg = defaultFG
					case c == 49:
						bg = ""
					case c >= 30 && c <= 37:
						fg = xterm256ToHex(c - 30)
					case c >= 90 && c <= 97:
						fg = xterm256ToHex(c - 90 + 8)
					case c == 38 && ci+2 < len(codes) && codes[ci+1] == "5":
						idx, _ := strconv.Atoi(codes[ci+2])
						fg = xterm256ToHex(idx)
						ci += 2
					case c == 48 && ci+2 < len(codes) && codes[ci+1] == "5":
						idx, _ := strconv.Atoi(codes[ci+2])
						bg = xterm256ToHex(idx)
						ci += 2
					}
				}
				i = end + 1
				continue
			}
		}
		cur.WriteByte(line[i])
		i++
	}
	flush()
	return spans
}

func renderANSIToSVG(windowTitle, ansiText string, cols int) string {
	lines := strings.Split(ansiText, "\n")
	const (
		charW    = 7.8
		lineH    = 18.0
		padX     = 18.0
		padTop   = 44.0
		padBot   = 16.0
		fontSize = 13.0
	)
	svgW := int(float64(cols)*charW + padX*2)
	svgH := int(padTop + float64(len(lines))*lineH + padBot)

	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="%d" viewBox="0 0 %d %d">`+"\n", svgW, svgH, svgW, svgH)
	b.WriteString(`<defs><style>text { font-family: "JetBrains Mono", ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace; font-size: 13px; white-space: pre; }</style></defs>` + "\n")
	// Outer rounded terminal frame
	fmt.Fprintf(&b, `<rect x="0" y="0" width="%d" height="%d" rx="10" fill="#0d1117" stroke="#30363d" stroke-width="1"/>`+"\n", svgW, svgH)
	// Title bar
	fmt.Fprintf(&b, `<path d="M 1 10 Q 1 1 10 1 L %d 1 Q %d 1 %d 10 L %d 34 L 1 34 Z" fill="#161b22"/>`+"\n", svgW-10, svgW-1, svgW-1, svgW-1)
	fmt.Fprintf(&b, `<line x1="1" y1="34" x2="%d" y2="34" stroke="#30363d" stroke-width="1"/>`+"\n", svgW-1)
	b.WriteString(`<circle cx="20" cy="17" r="5.5" fill="#ff5f56"/>` + "\n")
	b.WriteString(`<circle cx="38" cy="17" r="5.5" fill="#ffbd2e"/>` + "\n")
	b.WriteString(`<circle cx="56" cy="17" r="5.5" fill="#27c93f"/>` + "\n")
	fmt.Fprintf(&b, `<text x="%d" y="21" text-anchor="middle" fill="#8b949e" font-weight="600">%s</text>`+"\n", svgW/2, html.EscapeString(windowTitle))

	for rowIdx, line := range lines {
		y := padTop + float64(rowIdx)*lineH + fontSize
		spans := parseANSILine(line)
		// Pass 1: background highlight rectangles
		col := 0
		for _, sp := range spans {
			w := lipgloss.Width(sp.text)
			if sp.bg != "" && w > 0 {
				rx := padX + float64(col)*charW
				ry := padTop + float64(rowIdx)*lineH
				rw := float64(w) * charW
				fmt.Fprintf(&b, `<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" fill="%s"/>`+"\n", rx, ry, rw, lineH, sp.bg)
			}
			col += w
		}
		// Pass 2: text spans
		if len(spans) > 0 {
			fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" xml:space="preserve">`, padX, y)
			for _, sp := range spans {
				weight := ""
				if sp.bold {
					weight = ` font-weight="700"`
				}
				fmt.Fprintf(&b, `<tspan fill="%s"%s>%s</tspan>`, sp.fg, weight, html.EscapeString(sp.text))
			}
			b.WriteString("</text>\n")
		}
	}

	b.WriteString("</svg>\n")
	return b.String()
}
