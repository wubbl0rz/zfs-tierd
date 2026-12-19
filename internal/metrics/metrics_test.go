package metrics

import (
	"bufio"
	"bytes"
	"flag"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite testdata/metrics.golden")

// sample is a scrape with every metric, a pool without an SSD, an
// unread pool, a label value to escape and an SSD that does not fill.
func sampleData() Data {
	t := &Totals{EmergencyRuns: map[string]uint64{"tank": 2},
		Skipped: &Skipped{Kind: "night", Pools: map[string]map[string]int{"tank": {"young": 4, "kept_on_ssd": 1}}}}
	t.Add("tank", ToSSD, 1, 4096)
	t.Add("tank", ToHDD, 10, 1<<30)
	t.Add("tank", ToHDD, 2, 1<<20)
	t.Add("backup", ToHDD, 0, 0) // nothing moved: no series
	return Data{
		Version: "v1.0.0",
		Pools: []Pool{
			{Name: "tank", HasSpace: true, HasSSD: true, SSDUsed: 30 << 30, SSDLimit: 75 << 30, HDDUsed: 200 << 30,
				HDDSize: 1000 << 30, HasFullDays: true, FullDays: 12.5, OpenWindows: 1},
			{Name: "nossd", HasSpace: true, HDDUsed: 1, HDDSize: 2},
			{Name: "gone"},
			{Name: "flat", HasSpace: true, HasSSD: true, SSDUsed: 1, SSDLimit: 2, HDDUsed: 3, HDDSize: 4,
				HasFullDays: true, FullDays: math.Inf(1)},
		},
		Datasets: []Dataset{{Pool: "tank", Name: `tank/my "data"`, SSD: 100, HDD: 900, At: 1766021400}},
		Runs: []Run{{Kind: "night", Ended: 1766025000, Duration: 3600.5, OK: true},
			{Kind: "move", Ended: 1766030000, Duration: 12, OK: false}},
		Totals:   t,
		Problems: &Problems{Warnings: 2, Errors: 1},
		Pinned:   3,
	}
}

// The scrape as served: compared with testdata/metrics.golden
// (go test ./internal/metrics -update rewrites it).
func TestFormatGolden(t *testing.T) {
	got := Format(sampleData())
	path := filepath.Join("testdata", "metrics.golden")
	if *update {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

// The output follows the text format: every metric has HELP and TYPE
// once before its samples, names and label names are valid, counters
// end in _total, and no family is empty.
func TestFormatShape(t *testing.T) {
	name := regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)
	line := regexp.MustCompile(`^([a-zA-Z_:][a-zA-Z0-9_:]*)(\{([a-zA-Z_][a-zA-Z0-9_]*="(\\.|[^"\\])*",?)*\})? (\S+)$`)
	typed := map[string]string{}
	helped := map[string]bool{}
	samples := map[string]int{}
	sc := bufio.NewScanner(bytes.NewReader(Format(sampleData())))
	for sc.Scan() {
		l := sc.Text()
		switch {
		case strings.HasPrefix(l, "# HELP "):
			f := strings.Fields(l)
			if helped[f[2]] || !name.MatchString(f[2]) {
				t.Errorf("HELP: %s", l)
			}
			helped[f[2]] = true
		case strings.HasPrefix(l, "# TYPE "):
			f := strings.Fields(l)
			if len(f) != 4 || !helped[f[2]] || typed[f[2]] != "" {
				t.Errorf("TYPE: %s", l)
			}
			typed[f[2]] = f[3]
			if (f[3] == "counter") != strings.HasSuffix(f[2], "_total") {
				t.Errorf("counter name: %s", l)
			}
		default:
			m := line.FindStringSubmatch(l)
			if m == nil || typed[m[1]] == "" {
				t.Errorf("sample: %s", l)
				continue
			}
			samples[m[1]]++
		}
	}
	for n := range typed {
		if samples[n] == 0 {
			t.Errorf("%s: no sample", n)
		}
	}
	if len(typed) != 18 {
		t.Errorf("%d metrics, want 18", len(typed))
	}
}

// No samples, no family: a scrape before any run shows only what is known.
func TestFormatEmpty(t *testing.T) {
	got := string(Format(Data{Version: "dev"}))
	want := "# HELP zfs_tierd_build_info Version of the running zfs-tierd, always 1.\n# TYPE zfs_tierd_build_info gauge\n" +
		"zfs_tierd_build_info{version=\"dev\"} 1\n" +
		"# HELP zfs_tierd_pinned_entries Entries of the keep list: pins and paths kept by move --to ssd.\n# TYPE zfs_tierd_pinned_entries gauge\n" +
		"zfs_tierd_pinned_entries 0\n"
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestLabel(t *testing.T) {
	for in, want := range map[string]string{"young": "young", "kept on SSD": "kept_on_ssd", "append-only": "append_only",
		"in clone origin": "in_clone_origin", " x  y ": "x_y"} {
		if got := Label(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

// The totals only grow: each update adds to what the file holds. A
// broken file starts again from zero, an unreadable one is left alone.
func TestTotals(t *testing.T) {
	dir := t.TempDir()
	for range 3 {
		err := UpdateTotals(dir, func(tt *Totals) {
			tt.Add("tank", ToHDD, 2, 100)
			if tt.EmergencyRuns == nil {
				tt.EmergencyRuns = map[string]uint64{}
			}
			tt.EmergencyRuns["tank"]++
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	got, err := LoadTotals(dir)
	if err != nil || len(got.Moved) != 1 || got.Moved[0] != (Moved{Pool: "tank", Direction: ToHDD, Files: 6, Bytes: 300}) ||
		got.EmergencyRuns["tank"] != 3 {
		t.Fatalf("%+v, err %v", got, err)
	}
	path := TotalsPath(dir)
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, err %v", fi.Mode(), err)
	}

	if err := os.WriteFile(path, []byte(`{"moved":[{"pool":`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := UpdateTotals(dir, func(tt *Totals) { tt.Add("tank", ToSSD, 1, 1) }); err != nil {
		t.Fatal(err)
	}
	if got, err := LoadTotals(dir); err != nil || len(got.Moved) != 1 || got.Moved[0].Direction != ToSSD {
		t.Errorf("after a broken file: %+v, err %v", got, err)
	}

	// A symlink is not followed and not replaced: the totals are left
	// alone and the update is an error.
	os.Remove(path)
	other := filepath.Join(t.TempDir(), "other.json")
	if err := os.WriteFile(other, []byte(`{"emergency_runs":{"x":7}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, path); err != nil {
		t.Fatal(err)
	}
	if got, err := LoadTotals(dir); err == nil || got.EmergencyRuns["x"] != 0 {
		t.Errorf("symlink followed: %+v, err %v", got, err)
	}
	if err := UpdateTotals(dir, func(*Totals) {}); err == nil {
		t.Error("update through a symlink did not fail")
	}
	if fi, err := os.Lstat(path); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("symlink replaced: %v", err)
	}
	if err := UpdateTotals("", func(*Totals) {}); err != nil {
		t.Errorf("no state directory: %v", err)
	}
}
