package index

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
)

func writeTestTorrent(t *testing.T, dir, name string, files []metainfo.FileInfo, singleLen int64) string {
	t.Helper()
	info := metainfo.Info{
		Name:        strings.TrimSuffix(name, ".torrent"),
		PieceLength: 16384,
		Pieces:      make([]byte, 20),
	}
	if len(files) > 0 {
		info.Files = files
	} else {
		info.Length = singleLen
	}
	infoBytes, err := bencode.Marshal(info)
	if err != nil {
		t.Fatalf("marshal info: %v", err)
	}
	mi := metainfo.MetaInfo{
		Announce:  "http://127.0.0.1:6969/announce",
		InfoBytes: infoBytes,
	}
	p := filepath.Join(dir, name)
	f, err := os.Create(p)
	if err != nil {
		t.Fatalf("create torrent: %v", err)
	}
	defer f.Close()
	if err := mi.Write(f); err != nil {
		t.Fatalf("write torrent: %v", err)
	}
	return p
}

func TestCollectAndIndexTorrents(t *testing.T) {
	dir := t.TempDir()
	t1 := writeTestTorrent(t, dir, "01_Climate.torrent", []metainfo.FileInfo{
		{Path: []string{"datasets", "global_temp.csv"}, Length: 150000},
		{Path: []string{"datasets", "ocean_salinity.parquet"}, Length: 520000},
		{Path: []string{"docs", "methodology.md"}, Length: 4096},
	}, 0)
	t2 := writeTestTorrent(t, dir, "02_License.torrent", nil, 2048)
	// Non-torrent file in directory should be ignored.
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("ignore"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Pass directory + duplicate explicit file to test deduplication and sorting.
	got, err := CollectTorrents([]string{dir, t1})
	if err != nil {
		t.Fatalf("CollectTorrents: %v", err)
	}
	if len(got) != 2 || got[0] != t1 || got[1] != t2 {
		t.Fatalf("unexpected collected torrents: %v", got)
	}

	entries, err := IndexTorrents(got)
	if err != nil {
		t.Fatalf("IndexTorrents: %v", err)
	}
	if len(entries) != 4 {
		t.Fatalf("expected 4 entries, got %d", len(entries))
	}
	if entries[0].ID != "0:1" || entries[0].Path != "datasets/global_temp.csv" || entries[0].SizeBytes != 150000 {
		t.Errorf("unexpected entry[0]: %+v", entries[0])
	}
	if entries[3].ID != "1:1" || entries[3].Path != "02_License" || entries[3].SizeBytes != 2048 {
		t.Errorf("unexpected entry[3]: %+v", entries[3])
	}
}

func TestCollectTorrentsErrors(t *testing.T) {
	if _, err := CollectTorrents([]string{"/nonexistent/path/missing.torrent"}); err == nil {
		t.Fatal("expected error for missing path")
	}
	badFile := filepath.Join(t.TempDir(), "corrupt.torrent")
	if err := os.WriteFile(badFile, []byte("not bencode"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := IndexTorrents([]string{badFile}); err == nil {
		t.Fatal("expected error for corrupt torrent file")
	}
}

func TestFilterEntriesMultiTokenAndRegex(t *testing.T) {
	entries := []Entry{
		{ID: "0:1", TorrentName: "OpenClimate", Path: "2026/global_temp_daily.csv", SizeBytes: 100},
		{ID: "0:2", TorrentName: "OpenClimate", Path: "2026/global_temp_demo.csv", SizeBytes: 200},
		{ID: "0:3", TorrentName: "OpenOcean", Path: "2025/buoy_readings.parquet", SizeBytes: 300},
	}

	// Multi-token AND + !exclude.
	got, err := FilterEntries(entries, "climate global !demo", "")
	if err != nil {
		t.Fatalf("FilterEntries: %v", err)
	}
	if len(got) != 1 || got[0].ID != "0:1" {
		t.Fatalf("expected only 0:1, got %+v", got)
	}

	// Bare "!" token while user is mid-typing must not hide matching entries.
	got, err = FilterEntries(entries, "climate !", "")
	if err != nil {
		t.Fatalf("FilterEntries bare bang: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 climate entries with bare '!', got %d", len(got))
	}

	// Regex filter.
	got, err = FilterEntries(entries, "", `\.parquet$`)
	if err != nil {
		t.Fatalf("FilterEntries regex: %v", err)
	}
	if len(got) != 1 || got[0].ID != "0:3" {
		t.Fatalf("expected only 0:3, got %+v", got)
	}

	// Invalid regex returns error.
	if _, err := FilterEntries(entries, "", "[invalid"); err == nil {
		t.Fatal("expected invalid regex error")
	}
}

func TestSortEntries(t *testing.T) {
	entries := []Entry{
		{ID: "0:1", Path: "dir/zeta.bin", SizeBytes: 300},
		{ID: "0:2", Path: "dir/alpha.bin", SizeBytes: 100},
		{ID: "0:3", Path: "dir/mid.bin", SizeBytes: 500},
	}

	byName := SortEntries(entries, SortName)
	if byName[0].ID != "0:2" || byName[1].ID != "0:3" || byName[2].ID != "0:1" {
		t.Errorf("unexpected SortName order: %+v", byName)
	}
	byDesc := SortEntries(entries, SortSizeDesc)
	if byDesc[0].ID != "0:3" || byDesc[1].ID != "0:1" || byDesc[2].ID != "0:2" {
		t.Errorf("unexpected SortSizeDesc order: %+v", byDesc)
	}
	byAsc := SortEntries(entries, SortSizeAsc)
	if byAsc[0].ID != "0:2" || byAsc[1].ID != "0:1" || byAsc[2].ID != "0:3" {
		t.Errorf("unexpected SortSizeAsc order: %+v", byAsc)
	}
	for tcName, want := range map[string]SortOrder{
		"":          SortDefault,
		"default":   SortDefault,
		"name":      SortName,
		"size-desc": SortSizeDesc,
		"size-asc":  SortSizeAsc,
	} {
		got, err := ParseSortOrder(tcName)
		if err != nil || got != want {
			t.Errorf("ParseSortOrder(%q) = (%v, %v), want (%v, nil)", tcName, got, err, want)
		}
	}
	if _, err := ParseSortOrder("bogus"); err == nil {
		t.Error("expected error for bogus sort order")
	}
	if got, err := IndexTorrents(nil); err != nil || got != nil {
		t.Errorf("IndexTorrents(nil) = (%v, %v), want (nil, nil)", got, err)
	}
}

func TestSelectByIDs(t *testing.T) {
	entries := []Entry{
		{ID: "0:1", Path: "a"},
		{ID: "0:2", Path: "b"},
		{ID: "0:3", Path: "c"},
		{ID: "1:1", Path: "d"},
	}

	got, err := SelectByIDs(entries, "1-2, 0:2, 1:1")
	if err != nil {
		t.Fatalf("SelectByIDs: %v", err)
	}
	wantIDs := []string{"0:1", "0:2", "1:1"}
	var gotIDs []string
	for _, e := range got {
		gotIDs = append(gotIDs, e.ID)
	}
	if !reflect.DeepEqual(gotIDs, wantIDs) {
		t.Fatalf("got IDs %v, want %v", gotIDs, wantIDs)
	}

	for _, bad := range []string{"9:1", "0:5-2", "0:abc", "x:1", "0:0"} {
		if _, err := SelectByIDs(entries, bad); err == nil {
			t.Errorf("expected error for invalid spec %q", bad)
		}
	}
}

func TestReadEntriesFromStdin(t *testing.T) {
	ndjson := `{"id":"0:1","torrent_path":"/tmp/a.torrent","torrent_name":"a","index":1,"path":"a.txt","size_bytes":10}
{"id":"0:2","torrent_path":"/tmp/a.torrent","torrent_name":"a","index":2,"path":"b.txt","size_bytes":20}
`
	got, err := ReadEntriesFromStdin(strings.NewReader(ndjson))
	if err != nil || len(got) != 2 {
		t.Fatalf("NDJSON parse failed: len=%d err=%v", len(got), err)
	}

	jsonArr := `[{"id":"0:1","torrent_path":"/tmp/a.torrent","index":1,"path":"a.txt"}]`
	got, err = ReadEntriesFromStdin(strings.NewReader(jsonArr))
	if err != nil || len(got) != 1 {
		t.Fatalf("JSON array parse failed: len=%d err=%v", len(got), err)
	}

	listWrapper := `{"total_indexed":1,"matched":1,"returned":1,"entries":[{"id":"0:1","torrent_path":"/tmp/a.torrent","index":1,"path":"a.txt"}]}`
	got, err = ReadEntriesFromStdin(strings.NewReader(listWrapper))
	if err != nil || len(got) != 1 {
		t.Fatalf("ListResult wrapper parse failed: len=%d err=%v", len(got), err)
	}

	// ListResult wrapper with zero matches must succeed cleanly with 0 entries.
	emptyListWrapper := "{\n  \"total_indexed\": 4,\n  \"matched\": 0,\n  \"returned\": 0,\n  \"total_bytes\": 0,\n  \"entries\": []\n}\n"
	got, err = ReadEntriesFromStdin(strings.NewReader(emptyListWrapper))
	if err != nil || len(got) != 0 {
		t.Fatalf("empty ListResult wrapper failed: len=%d err=%v", len(got), err)
	}

	// Malformed JSON array and malformed NDJSON must fail.
	if _, err := ReadEntriesFromStdin(strings.NewReader(`[not json`)); err == nil {
		t.Fatal("expected error for malformed JSON array")
	}
	if _, err := ReadEntriesFromStdin(strings.NewReader(`{not json`)); err == nil {
		t.Fatal("expected error for malformed NDJSON")
	}

	// Empty stdin returns nil, nil.
	got, err = ReadEntriesFromStdin(strings.NewReader("   \n"))
	if err != nil || len(got) != 0 {
		t.Fatalf("empty stdin failed: len=%d err=%v", len(got), err)
	}

	// Missing required torrent_path fails validation.
	if _, err := ReadEntriesFromStdin(strings.NewReader(`{"id":"0:1","index":1}`)); err == nil {
		t.Fatal("expected error for missing torrent_path")
	}
}

func TestGroupSelectedAndFormatRanges(t *testing.T) {
	selected := []Entry{
		{TorrentPath: "/t/b.torrent", Index: 5, Path: "e"},
		{TorrentPath: "/t/a.torrent", Index: 3, Path: "c"},
		{TorrentPath: "/t/a.torrent", Index: 1, Path: "a"},
		{TorrentPath: "/t/a.torrent", Index: 2, Path: "b"},
		{TorrentPath: "/t/a.torrent", Index: 2, Path: "b"},
		{TorrentPath: "/t/a.torrent", Index: 8, Path: "h"},
	}
	groups := GroupSelected(selected)
	if len(groups) != 2 {
		t.Fatalf("expected 2 groups, got %d", len(groups))
	}
	if groups[0].TorrentName != "b" || groups[0].SelectSpec != "5" {
		t.Errorf("unexpected group 0: %+v", groups[0])
	}
	if groups[1].TorrentName != "a" || groups[1].SelectSpec != "1-3,8" {
		t.Errorf("unexpected group 1: %+v", groups[1])
	}
	if FormatIndexRanges(nil) != "" {
		t.Error("expected empty range for nil slice")
	}
}

func TestResolveDestPathSanitization(t *testing.T) {
	outDir := "/tmp/out"
	cases := []struct {
		in      string
		flatten bool
		want    string
	}{
		{"datasets/climate.csv", false, filepath.Join(outDir, "datasets", "climate.csv")},
		{"datasets/climate.csv", true, filepath.Join(outDir, "climate.csv")},
		{"../../../etc/passwd", false, filepath.Join(outDir, "etc", "passwd")},
		{"/leading/slash/file.bin", false, filepath.Join(outDir, "leading", "slash", "file.bin")},
		{`win\dir\file.dat`, false, filepath.Join(outDir, "win", "dir", "file.dat")},
		{"/", false, filepath.Join(outDir, "file")},
		{".", false, filepath.Join(outDir, "file")},
		{"..", false, filepath.Join(outDir, "file")},
		{"../../../", true, filepath.Join(outDir, "file")},
	}
	for _, tc := range cases {
		got := ResolveDestPath(outDir, tc.in, tc.flatten)
		if got != tc.want {
			t.Errorf("ResolveDestPath(%q, %v) = %q, want %q", tc.in, tc.flatten, got, tc.want)
		}
	}
}

func TestSplitPathAndFormatBytes(t *testing.T) {
	d, f := SplitPath("a/b/c.zip")
	if d != "a/b" || f != "c.zip" {
		t.Errorf("SplitPath nested = (%q, %q)", d, f)
	}
	d, f = SplitPath("solo.txt")
	if d != "" || f != "solo.txt" {
		t.Errorf("SplitPath root = (%q, %q)", d, f)
	}

	if FormatBytes(512) != "512 B" {
		t.Errorf("FormatBytes(512) = %q", FormatBytes(512))
	}
	if FormatBytes(1024*1024) != "1.00 MiB" {
		t.Errorf("FormatBytes(1MiB) = %q", FormatBytes(1024*1024))
	}
	if FormatBytes(-5) != "0 B" {
		t.Errorf("FormatBytes(-5) = %q", FormatBytes(-5))
	}
}

func TestParseSelectionList(t *testing.T) {
	nums, err := ParseSelectionList("1, 3-5, 2", 6)
	if err != nil {
		t.Fatalf("ParseSelectionList: %v", err)
	}
	want := []int{1, 3, 4, 5, 2}
	if !reflect.DeepEqual(nums, want) {
		t.Fatalf("got %v, want %v", nums, want)
	}
	if _, err := ParseSelectionList("7", 6); err == nil {
		t.Error("expected out-of-range error")
	}
	if _, err := ParseSelectionList("5-3", 6); err == nil {
		t.Error("expected inverted range error")
	}
}
