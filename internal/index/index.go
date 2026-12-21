// Package index parses .torrent metainfo files concurrently in pure Go and
// provides shared filtering, sorting, grouping, and path-sanitization helpers
// used by the CLI, daemon, and TUI.
package index

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/anacrolix/torrent/metainfo"
)

// Entry represents a single file indexed from a .torrent file.
type Entry struct {
	ID          string `json:"id"`
	TorrentPath string `json:"torrent_path"`
	TorrentName string `json:"torrent_name"`
	Index       int    `json:"index"`
	Path        string `json:"path"`
	SizeLabel   string `json:"size_label"`
	SizeBytes   int64  `json:"size_bytes"`
}

// Group represents a set of selected file indices within one .torrent file.
type Group struct {
	TorrentPath string   `json:"torrent_path"`
	TorrentName string   `json:"torrent_name"`
	Indices     []int    `json:"indices"`
	SelectSpec  string   `json:"select_spec"`
	Files       []string `json:"files"`
	SavedPaths  []string `json:"saved_paths,omitempty"`
}

// ListResult is the structured JSON payload emitted by `torrentpick list --json`.
type ListResult struct {
	TotalIndexed int     `json:"total_indexed"`
	Matched      int     `json:"matched"`
	Returned     int     `json:"returned"`
	TotalBytes   int64   `json:"total_bytes"`
	Entries      []Entry `json:"entries"`
}

// DownloadResult is the structured JSON payload emitted by standalone or dry-run downloads.
type DownloadResult struct {
	DryRun        bool    `json:"dry_run"`
	OutDir        string  `json:"out_dir"`
	SelectedCount int     `json:"selected_count"`
	TotalBytes    int64   `json:"total_bytes"`
	ElapsedSec    float64 `json:"elapsed_sec"`
	Groups        []Group `json:"groups"`
}

// ProgressEvent is a single NDJSON progress event emitted when --progress-ndjson is set.
type ProgressEvent struct {
	Type           string  `json:"type"`
	Torrent        string  `json:"torrent"`
	CompletedBytes int64   `json:"completed_bytes"`
	TotalBytes     int64   `json:"total_bytes"`
	Percent        float64 `json:"percent"`
	RateBytesPerS  float64 `json:"rate_bps"`
	ActivePeers    int     `json:"active_peers"`
}

// ErrorResult is the structured JSON error object emitted on stderr/stdout when --json is set.
type ErrorResult struct {
	Error string `json:"error"`
	Code  int    `json:"code"`
}

// SortOrder controls how indexed entries are ordered.
type SortOrder string

const (
	SortDefault  SortOrder = "default"
	SortName     SortOrder = "name"
	SortSizeDesc SortOrder = "size-desc"
	SortSizeAsc  SortOrder = "size-asc"
)

// ParseSortOrder validates a CLI sort flag value.
func ParseSortOrder(raw string) (SortOrder, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "default":
		return SortDefault, nil
	case "name", "name-asc":
		return SortName, nil
	case "size-desc", "largest":
		return SortSizeDesc, nil
	case "size-asc", "smallest":
		return SortSizeAsc, nil
	default:
		return "", fmt.Errorf("invalid sort order %q (expected default, name, size-desc, or size-asc)", raw)
	}
}

// CollectTorrents resolves individual .torrent files and directories (non-recursive)
// into a deduplicated, lexicographically sorted list of absolute file paths.
func CollectTorrents(inputs []string) ([]string, error) {
	seen := make(map[string]struct{})
	var out []string

	addFile := func(p string) error {
		abs, err := filepath.Abs(p)
		if err != nil {
			return err
		}
		if _, ok := seen[abs]; ok {
			return nil
		}
		seen[abs] = struct{}{}
		out = append(out, abs)
		return nil
	}

	for _, in := range inputs {
		info, err := os.Stat(in)
		if err != nil {
			return nil, fmt.Errorf("stat %s: %w", in, err)
		}
		if info.IsDir() {
			dirEntries, err := os.ReadDir(in)
			if err != nil {
				return nil, fmt.Errorf("read dir %s: %w", in, err)
			}
			for _, de := range dirEntries {
				if !de.IsDir() && strings.EqualFold(filepath.Ext(de.Name()), ".torrent") {
					if err := addFile(filepath.Join(in, de.Name())); err != nil {
						return nil, err
					}
				}
			}
		} else {
			if err := addFile(in); err != nil {
				return nil, err
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

// IndexTorrents parses all provided .torrent files concurrently in pure Go
// while preserving the deterministic order of the input torrent list.
func IndexTorrents(torrents []string) ([]Entry, error) {
	if len(torrents) == 0 {
		return nil, nil
	}
	type result struct {
		pos     int
		entries []Entry
		err     error
	}

	workers := runtime.NumCPU()
	if workers > len(torrents) {
		workers = len(torrents)
	}
	if workers < 1 {
		workers = 1
	}

	jobs := make(chan int, len(torrents))
	results := make(chan result, len(torrents))

	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for pos := range jobs {
				entries, err := ParseTorrentFile(pos, torrents[pos])
				results <- result{pos: pos, entries: entries, err: err}
			}
		}()
	}

	for i := range torrents {
		jobs <- i
	}
	close(jobs)

	go func() {
		wg.Wait()
		close(results)
	}()

	ordered := make([][]Entry, len(torrents))
	for r := range results {
		if r.err != nil {
			return nil, r.err
		}
		ordered[r.pos] = r.entries
	}

	var all []Entry
	for _, slice := range ordered {
		all = append(all, slice...)
	}
	return all, nil
}

// ParseTorrentFile reads one .torrent file and returns 1-based file entries.
func ParseTorrentFile(torrentIdx int, torrentPath string) ([]Entry, error) {
	mi, err := metainfo.LoadFromFile(torrentPath)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", filepath.Base(torrentPath), err)
	}
	info, err := mi.UnmarshalInfo()
	if err != nil {
		return nil, fmt.Errorf("unmarshal info in %s: %w", filepath.Base(torrentPath), err)
	}

	tName := strings.TrimSuffix(filepath.Base(torrentPath), filepath.Ext(torrentPath))
	files := info.UpvertedFiles()
	entries := make([]Entry, 0, len(files))
	for i, fi := range files {
		idx := i + 1
		entries = append(entries, Entry{
			ID:          fmt.Sprintf("%d:%d", torrentIdx, idx),
			TorrentPath: torrentPath,
			TorrentName: tName,
			Index:       idx,
			Path:        fi.DisplayPath(&info),
			SizeLabel:   FormatBytes(fi.Length),
			SizeBytes:   fi.Length,
		})
	}
	return entries, nil
}

// MatchTokens evaluates whitespace-separated query tokens against a lowercased
// haystack string. Every positive token must appear (AND); tokens prefixed with
// "!" exclude matching items.
func MatchTokens(haystackLower string, tokens []string) bool {
	for _, tok := range tokens {
		if tok == "!" {
			continue
		}
		if strings.HasPrefix(tok, "!") && len(tok) > 1 {
			if strings.Contains(haystackLower, tok[1:]) {
				return false
			}
			continue
		}
		if !strings.Contains(haystackLower, tok) {
			return false
		}
	}
	return true
}

// FilterEntries filters entries using multi-token AND / !exclude search against
// "<torrentName> <path>" and an optional Go RE2 regular expression on Path.
func FilterEntries(entries []Entry, query, regexStr string) ([]Entry, error) {
	var re *regexp.Regexp
	if regexStr != "" {
		var err error
		re, err = regexp.Compile(regexStr)
		if err != nil {
			return nil, fmt.Errorf("invalid regex %q: %w", regexStr, err)
		}
	}
	tokens := strings.Fields(strings.ToLower(strings.TrimSpace(query)))

	var out []Entry
	for _, e := range entries {
		if len(tokens) > 0 {
			haystack := strings.ToLower(e.TorrentName + " " + e.Path)
			if !MatchTokens(haystack, tokens) {
				continue
			}
		}
		if re != nil && !re.MatchString(e.Path) {
			continue
		}
		out = append(out, e)
	}
	return out, nil
}

// SortEntries returns a newly sorted copy of entries (or the original slice for SortDefault).
func SortEntries(entries []Entry, order SortOrder) []Entry {
	if order == SortDefault || len(entries) <= 1 {
		return entries
	}
	cp := append([]Entry(nil), entries...)
	switch order {
	case SortName:
		sort.SliceStable(cp, func(i, j int) bool {
			ni := strings.ToLower(path.Base(cp[i].Path))
			nj := strings.ToLower(path.Base(cp[j].Path))
			if ni == nj {
				return cp[i].Path < cp[j].Path
			}
			return ni < nj
		})
	case SortSizeDesc:
		sort.SliceStable(cp, func(i, j int) bool {
			return cp[i].SizeBytes > cp[j].SizeBytes
		})
	case SortSizeAsc:
		sort.SliceStable(cp, func(i, j int) bool {
			return cp[i].SizeBytes < cp[j].SizeBytes
		})
	}
	return cp
}

// SelectByIDs parses a comma-separated list of "<torrentIdx>:<fileIdx>" or
// "<torrentIdx>:<start>-<end>" (defaulting torrentIdx to 0 when omitted) and
// returns matching entries in request order without duplicates.
func SelectByIDs(entries []Entry, spec string) ([]Entry, error) {
	byID := make(map[string]Entry, len(entries))
	for _, e := range entries {
		byID[e.ID] = e
	}

	seen := make(map[string]struct{})
	var out []Entry

	addID := func(tIdx, fIdx int) error {
		id := fmt.Sprintf("%d:%d", tIdx, fIdx)
		e, ok := byID[id]
		if !ok {
			return fmt.Errorf("unknown file id %q", id)
		}
		if _, dup := seen[id]; dup {
			return nil
		}
		seen[id] = struct{}{}
		out = append(out, e)
		return nil
	}

	for _, raw := range strings.Split(spec, ",") {
		part := strings.TrimSpace(raw)
		if part == "" {
			continue
		}
		tIdx := 0
		filePart := part
		if colon := strings.IndexByte(part, ':'); colon >= 0 {
			var err error
			tIdx, err = strconv.Atoi(strings.TrimSpace(part[:colon]))
			if err != nil || tIdx < 0 {
				return nil, fmt.Errorf("invalid torrent index in %q", part)
			}
			filePart = strings.TrimSpace(part[colon+1:])
		}

		if dash := strings.IndexByte(filePart, '-'); dash >= 0 {
			a, err1 := strconv.Atoi(strings.TrimSpace(filePart[:dash]))
			b, err2 := strconv.Atoi(strings.TrimSpace(filePart[dash+1:]))
			if err1 != nil || err2 != nil || a < 1 || b < a {
				return nil, fmt.Errorf("invalid file range in %q", part)
			}
			for f := a; f <= b; f++ {
				if err := addID(tIdx, f); err != nil {
					return nil, err
				}
			}
		} else {
			f, err := strconv.Atoi(filePart)
			if err != nil || f < 1 {
				return nil, fmt.Errorf("invalid file index in %q", part)
			}
			if err := addID(tIdx, f); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// ReadEntriesFromStdin parses a JSON array, a ListResult wrapper object, or
// newline-delimited JSON (NDJSON) Entry objects from r.
func ReadEntriesFromStdin(r io.Reader) ([]Entry, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}

	if trimmed[0] == '[' {
		var arr []Entry
		if err := json.Unmarshal(trimmed, &arr); err != nil {
			return nil, err
		}
		return validateStdinEntries(arr)
	}

	var wrapper struct {
		Entries *[]Entry `json:"entries"`
	}
	if err := json.Unmarshal(trimmed, &wrapper); err == nil && wrapper.Entries != nil {
		return validateStdinEntries(*wrapper.Entries)
	}

	var out []Entry
	sc := bufio.NewScanner(bytes.NewReader(trimmed))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var e Entry
		if err := json.Unmarshal(line, &e); err != nil {
			return nil, fmt.Errorf("parse NDJSON entry: %w", err)
		}
		out = append(out, e)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return validateStdinEntries(out)
}

func validateStdinEntries(entries []Entry) ([]Entry, error) {
	for i, e := range entries {
		if e.TorrentPath == "" || e.Index < 1 {
			return nil, fmt.Errorf("entry %d missing required torrent_path or positive index", i)
		}
	}
	return entries, nil
}

// GroupSelected groups selected entries by TorrentPath with sorted deduplicated file indices.
func GroupSelected(selected []Entry) []Group {
	byPath := make(map[string]map[int]Entry)
	var order []string
	for _, e := range selected {
		if _, ok := byPath[e.TorrentPath]; !ok {
			byPath[e.TorrentPath] = make(map[int]Entry)
			order = append(order, e.TorrentPath)
		}
		byPath[e.TorrentPath][e.Index] = e
	}

	groups := make([]Group, 0, len(order))
	for _, tp := range order {
		idxs := make([]int, 0, len(byPath[tp]))
		for idx := range byPath[tp] {
			idxs = append(idxs, idx)
		}
		sort.Ints(idxs)

		files := make([]string, 0, len(idxs))
		for _, idx := range idxs {
			files = append(files, byPath[tp][idx].Path)
		}
		tName := strings.TrimSuffix(filepath.Base(tp), filepath.Ext(tp))
		groups = append(groups, Group{
			TorrentPath: tp,
			TorrentName: tName,
			Indices:     idxs,
			SelectSpec:  FormatIndexRanges(idxs),
			Files:       files,
		})
	}
	return groups
}

// FormatIndexRanges collapses sorted integer indices into compact range syntax (e.g. "1-3,7,9-10").
func FormatIndexRanges(indices []int) string {
	if len(indices) == 0 {
		return ""
	}
	sorted := append([]int(nil), indices...)
	sort.Ints(sorted)

	var parts []string
	start, prev := sorted[0], sorted[0]
	flush := func() {
		if start == prev {
			parts = append(parts, strconv.Itoa(start))
		} else {
			parts = append(parts, fmt.Sprintf("%d-%d", start, prev))
		}
	}
	for _, idx := range sorted[1:] {
		if idx == prev {
			continue
		}
		if idx == prev+1 {
			prev = idx
			continue
		}
		flush()
		start, prev = idx, idx
	}
	flush()
	return strings.Join(parts, ",")
}

// ParseSelectionList parses 1-based user numbers/ranges (e.g. "1,3-5") bounded by 1..maxVal.
func ParseSelectionList(spec string, maxVal int) ([]int, error) {
	var out []int
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if dash := strings.IndexByte(part, '-'); dash >= 0 {
			a, err1 := strconv.Atoi(strings.TrimSpace(part[:dash]))
			b, err2 := strconv.Atoi(strings.TrimSpace(part[dash+1:]))
			if err1 != nil || err2 != nil || a < 1 || b > maxVal || a > b {
				return nil, fmt.Errorf("bad range %q (1..%d)", part, maxVal)
			}
			for n := a; n <= b; n++ {
				out = append(out, n)
			}
		} else {
			n, err := strconv.Atoi(part)
			if err != nil || n < 1 || n > maxVal {
				return nil, fmt.Errorf("bad number %q (1..%d)", part, maxVal)
			}
			out = append(out, n)
		}
	}
	return out, nil
}

// ResolveDestPath safely maps a torrent display path under outDir, stripping
// absolute prefixes and path-traversal segments.
func ResolveDestPath(outDir, displayPath string, flatten bool) string {
	normalized := strings.ReplaceAll(displayPath, "\\", "/")
	clean := path.Clean(normalized)
	clean = strings.TrimLeft(clean, "/")
	for strings.HasPrefix(clean, "../") || clean == ".." {
		clean = strings.TrimPrefix(clean, "../")
		if clean == ".." {
			clean = ""
		}
	}
	if flatten || clean == "" || clean == "." {
		base := path.Base(clean)
		if base == "" || base == "." || base == ".." || base == "/" {
			base = path.Base(strings.TrimRight(normalized, "/"))
		}
		if base == "" || base == "." || base == ".." || base == "/" {
			base = "file"
		}
		return filepath.Join(outDir, base)
	}
	return filepath.Join(outDir, filepath.FromSlash(clean))
}

// SplitPath separates a torrent file path into its folder prefix and basename.
func SplitPath(p string) (dir string, file string) {
	cleaned := path.Clean(strings.ReplaceAll(p, "\\", "/"))
	cleaned = strings.TrimPrefix(cleaned, "./")
	d := path.Dir(cleaned)
	b := path.Base(cleaned)
	if d == "." || d == "/" {
		return "", b
	}
	return d, b
}

// FormatBytes formats a byte count into binary IEC units (KiB, MiB, GiB, ...).
func FormatBytes(b int64) string {
	if b < 0 {
		return "0 B"
	}
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.2f %ciB", float64(b)/float64(div), "KMGTPE"[exp])
}
