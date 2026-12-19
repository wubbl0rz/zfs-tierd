package config

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// Sizes are read as zfs_nicestrtonum of libzfs 2.4.5 reads them
// (checked against it), without its "MB" and "MiB" spellings.
func TestParseSize(t *testing.T) {
	for in, want := range map[string]Size{
		"0": 0, "4096": 4096, "1M": 1 << 20, "1m": 1 << 20, "512M": 512 << 20, "128K": 128 << 10,
		"1.5G": 3 << 29, "2T": 2 << 40, "1P": 1 << 50, "1E": 1 << 60, "512B": 512, "512b": 512, "0B": 0,
		"1.3K": 1331, ".5K": 512, "1.": 1, "1.5": 1,
	} {
		if got, err := ParseSize(in); err != nil || got != want {
			t.Errorf("%q: got %d, %v", in, got, err)
		}
	}
	for in, want := range map[string]string{
		"512MiB":  "512MiB, write it as 512M",
		"512MB":   "512MB, write it as 512M",
		"512 MB":  "512 MB, write it as 512M",
		"512 M":   "512 M, write it as 512M",
		"1.5 gib": "1.5 gib, write it as 1.5G",
		"2TiB":    "2TiB, write it as 2T",
		"64kb":    "64kb, write it as 64K",
		"512 B":   "512 B, write it as 512",
		"":        `invalid size "", write it as 512M, 1.5G or 4096`,
		"M":       `invalid size "M", write it as 512M, 1.5G or 4096`,
		"-1":      `invalid size "-1", write it as 512M, 1.5G or 4096`,
		"1X":      `invalid size "1X", write it as 512M, 1.5G or 4096`,
		"1e3":     `invalid size "1e3", write it as 512M, 1.5G or 4096`,
		"8E":      `size "8E" too large`,
	} {
		if _, err := ParseSize(in); err == nil || err.Error() != want {
			t.Errorf("%q: %v, want %q", in, err, want)
		}
	}
	if s := Size(512 << 20).String(); s != "512M" {
		t.Error(s)
	}
}

// A size in another spelling names its key and the ZFS form.
func TestParseSizeKey(t *testing.T) {
	base := "schedule: \"02:00-06:00\"\n"
	for in, want := range map[string]string{
		base + "batch:\n  max_bytes: 512MiB\n":                                   "line 3: batch.max_bytes: 512MiB, write it as 512M",
		base + "datasets:\n  - name: tank/a\n    rules:\n      min_size: 1 MB\n": "line 5: datasets[0] (tank/a): rules.min_size: 1 MB, write it as 1M",
		base + "datasets:\n  - ssd_value: lots\n    name: tank/b\n":              `line 3: datasets[0] (tank/b): ssd_value: invalid size "lots", write it as 512M, 1.5G or 4096`,
	} {
		if _, err := Parse([]byte(in)); err == nil || err.Error() != want {
			t.Errorf("%v, want %q", err, want)
		}
	}
}

func TestSizeZFS(t *testing.T) {
	for in, want := range map[Size]string{
		0: "0", 512: "512", 4096: "4K", 512 << 10: "512K", 1 << 20: "1M",
		3 << 19: "1536K", 12345: "12345", 1<<20 + 1: "1048577", 2 << 30: "2G", 1 << 40: "1T", 1 << 50: "1P", 3 << 60: "3E",
	} {
		if got := in.ZFS(); got != want {
			t.Errorf("Size(%d).ZFS() = %q, want %q", uint64(in), got, want)
		}
	}
}

func TestParseDuration(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"0": 0, "24h": 24 * time.Hour, "7d": 7 * 24 * time.Hour, "1d12h": 36 * time.Hour, "90m": 90 * time.Minute,
	} {
		if got, err := ParseDuration(in); err != nil || time.Duration(got) != want {
			t.Errorf("%q: got %v, %v", in, time.Duration(got), err)
		}
	}
	for _, in := range []string{"", "d", "1x", "-1h", "3", "-1d", "1d-1h"} {
		if _, err := ParseDuration(in); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
	// The longest that fits; more must not wrap around to a short or
	// negative duration.
	if got, err := ParseDuration("106751d"); err != nil || time.Duration(got) != 106751*24*time.Hour {
		t.Errorf("106751d: %v, %v", time.Duration(got), err)
	}
	for _, in := range []string{"106752d", "213504d", "100000000d", "106751d24h", "9223372036854775807d"} {
		if got, err := ParseDuration(in); err == nil || err.Error() != fmt.Sprintf("duration %q too long (at most 106751d)", in) {
			t.Errorf("%q: %v, %v", in, time.Duration(got), err)
		}
	}
}

func TestDurationString(t *testing.T) {
	for d, want := range map[time.Duration]string{
		0: "0", 90 * time.Second: "1m30s", 2 * time.Minute: "2m", time.Hour: "1h", 90 * time.Minute: "1h30m",
		24 * time.Hour: "24h", 36 * time.Hour: "36h", 48 * time.Hour: "2d", 7 * 24 * time.Hour: "7d",
		60 * time.Hour: "2d12h", time.Hour + 30*time.Second: "1h0m30s",
	} {
		if got := Duration(d).String(); got != want {
			t.Errorf("%v: %q, want %q", d, got, want)
		}
		if back, err := ParseDuration(want); err != nil || time.Duration(back) != d {
			t.Errorf("%q does not parse back to %v: %v, %v", want, d, time.Duration(back), err)
		}
	}
}

func TestSchedule(t *testing.T) {
	loc := time.UTC
	at := func(h, m int) time.Time { return time.Date(2026, 12, 4, h, m, 0, 0, loc) }
	s, err := ParseSchedule("02:00-06:00")
	if err != nil {
		t.Fatal(err)
	}
	if end, ok := s.EndAfter(at(3, 0)); !ok || !end.Equal(at(6, 0)) {
		t.Errorf("inside: %v %v", end, ok)
	}
	if _, ok := s.EndAfter(at(6, 0)); ok {
		t.Error("end is outside")
	}
	if _, ok := s.EndAfter(at(1, 59)); ok {
		t.Error("before start is outside")
	}
	// Across midnight.
	s, _ = ParseSchedule("23:00-01:30")
	if end, ok := s.EndAfter(at(0, 30)); !ok || !end.Equal(at(1, 30)) {
		t.Errorf("after midnight: %v %v", end, ok)
	}
	if end, ok := s.EndAfter(at(23, 30)); !ok || !end.Equal(at(1, 30).AddDate(0, 0, 1)) {
		t.Errorf("before midnight: %v %v", end, ok)
	}
	for _, in := range []string{"", "02:00", "02:00-02:00", "25:00-06:00", "2-6"} {
		if _, err := ParseSchedule(in); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
}

func TestParseExampleAndDefaults(t *testing.T) {
	c, err := Load("../../deploy/config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if c.Batch.MaxBytes != 512<<20 || c.Batch.OpenRatio() != 0.5 || !c.Off() ||
		c.Path != "../../deploy/config.example.yaml" {
		t.Fatalf("%+v", c)
	}
	c, err = Parse([]byte("schedule: \"02:00-06:00\"\ndatasets:\n  - name: tank/a\n"))
	if err != nil {
		t.Fatal(err)
	}
	d := c.Datasets[0]
	if !d.IsEnabled() || d.SSDValue != 16<<20 || c.Batch.MaxSeconds != 5 || c.RewriteFlags.Physical != "auto" ||
		d.Rules.SnapshotShared != SnapshotMove || d.Rules.CloneShared != CloneMove || d.Rules.SkipClones() || c.Path != "" {
		t.Fatalf("defaults: %+v", c)
	}
}

func TestSnapshotShared(t *testing.T) {
	c, err := Parse([]byte("schedule: \"02:00-06:00\"\ndatasets:\n  - name: tank/a\n    rules:\n      snapshot_shared: skip\n  - name: tank/b\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Datasets[0].Rules.SnapshotShared != SnapshotSkip || c.Datasets[1].Rules.SnapshotShared != SnapshotMove {
		t.Fatalf("%+v", c.Datasets)
	}
}

func TestCloneShared(t *testing.T) {
	c, err := Parse([]byte("schedule: \"02:00-06:00\"\ndatasets:\n  - name: tank/a\n    rules:\n      clone_shared: skip\n  - name: tank/b\n"))
	if err != nil {
		t.Fatal(err)
	}
	if a, b := c.Datasets[0].Rules, c.Datasets[1].Rules; a.CloneShared != CloneSkip || !a.SkipClones() ||
		b.CloneShared != CloneMove || b.SkipClones() {
		t.Fatalf("%+v", c.Datasets)
	}
	_, err = Parse([]byte("schedule: \"02:00-06:00\"\ndatasets:\n  - name: tank/a\n    rules:\n      clone_shared: keep\n"))
	if err == nil || !strings.Contains(err.Error(), `datasets[0] (tank/a): rules.clone_shared: "keep", expected move or skip`) {
		t.Errorf("clone_shared keep: %v", err)
	}
}

func TestParseRejects(t *testing.T) {
	base := "schedule: \"02:00-06:00\"\n"
	for name, in := range map[string]string{
		"unknown key":             base + "io_limit: 300MiB/s\ndatasets:\n  - name: tank/a\n",
		"typo in rules":           base + "datasets:\n  - name: tank/a\n    rules:\n      min_agee: 1d\n",
		"no schedule":             "datasets:\n  - name: tank/a\n",
		"twice":                   base + "datasets:\n  - name: tank/a\n  - name: tank/a\n",
		"snapshot":                base + "datasets:\n  - name: tank/a@snap\n",
		"bad ratio":               base + "batch:\n  max_open_ratio: 0\ndatasets:\n  - name: tank/a\n",
		"bad physical":            base + "rewrite_flags:\n  physical: yes\ndatasets:\n  - name: tank/a\n",
		"skip_cloned (removed)":   base + "rewrite_flags:\n  skip_cloned: on\ndatasets:\n  - name: tank/a\n",
		"bad clone_shared":        base + "datasets:\n  - name: tank/a\n    rules:\n      clone_shared: on\n",
		"skip_snapshot (removed)": base + "rewrite_flags:\n  skip_snapshot: on\ndatasets:\n  - name: tank/a\n",
		"bad snapshot_shared":     base + "datasets:\n  - name: tank/a\n    rules:\n      snapshot_shared: keep\n",
		"abs pattern":             base + "datasets:\n  - name: tank/a\n    rules:\n      pinned: [\"/etc/**\"]\n",
		"./ pattern":              base + "datasets:\n  - name: tank/a\n    rules:\n      pinned: [\"./x/**\"]\n",
		"../ pattern":             base + "datasets:\n  - name: tank/a\n    rules:\n      pinned: [\"x/../y\"]\n",
		"! pattern":               base + "datasets:\n  - name: tank/a\n    rules:\n      pinned: [\"!x\"]\n",
		"// pattern":              base + "datasets:\n  - name: tank/a\n    rules:\n      pinned: [\"a//b\"]\n",
		"empty pattern":           base + "datasets:\n  - name: tank/a\n    rules:\n      pinned: [\"\"]\n",
		"bad glob":                base + "datasets:\n  - name: tank/a\n    rules:\n      pinned: [\"a[b\"]\n",
		"bad size":                base + "batch:\n  max_bytes: lots\ndatasets:\n  - name: tank/a\n",
		"max < min":               base + "datasets:\n  - name: tank/a\n    rules:\n      min_size: 1M\n      max_size: 1K\n",
		"exclude (removed)":       base + "datasets:\n  - name: tank/a\n    rules:\n      exclude: [\"*.tmp\"]\n",
	} {
		if _, err := Parse([]byte(in)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := Load("/nonexistent/config.yaml"); !errors.Is(err, os.ErrNotExist) || err.Error() != "no config yet: /nonexistent/config.yaml" {
		t.Errorf("missing file: %v", err)
	}
}

// No datasets is valid and means off; a schedule is not needed then. The
// default config of the package is such a file.
func TestOff(t *testing.T) {
	for _, in := range []string{"datasets: []\n", "datasets:\n", "# off\ndatasets: []\nschedule: \"02:00-06:00\"\n", Template(nil)} {
		c, err := Parse([]byte(in))
		if err != nil || !c.Off() {
			t.Errorf("%q: off %v, err %v", in, err == nil && c.Off(), err)
		}
	}
}

// The template without datasets plus an added entry is the template
// with that dataset: dataset add on the default config of the package.
func TestTemplateEmptyListAdd(t *testing.T) {
	out, err := EditDatasets([]byte(Template(nil)), nil, []TemplateDataset{{Name: "tank/data"}})
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != Template([]string{"tank/data"}) {
		t.Errorf("got\n%s\nwant\n%s", out, Template([]string{"tank/data"}))
	}
}

func TestTemplate(t *testing.T) {
	c, err := Parse([]byte(Template([]string{"tank/a", "tank/b/c"})))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Datasets) != 2 || c.Datasets[1].Name != "tank/b/c" || c.Batch.MaxBytes != 512<<20 ||
		c.Schedule.String() != "02:00-06:00" || c.Datasets[0].Rules.Pinned[0] != "*.tmp" {
		t.Fatalf("%+v", c)
	}
}

var update = flag.Bool("update", false, "rewrite deploy/config.example.yaml")

func TestExampleIsTemplate(t *testing.T) {
	if *update {
		if err := os.WriteFile("../../deploy/config.example.yaml", []byte(Template(nil)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile("../../deploy/config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != Template(nil) {
		t.Fatal("deploy/config.example.yaml differs from Template(); regenerate it with: go test ./internal/config -run TestExampleIsTemplate -update")
	}
}

func TestTemplateTrees(t *testing.T) {
	text := TemplateTrees([]TemplateDataset{
		{Name: "tank/data", SSDValue: 1 << 20, Members: []string{"tank/data", "tank/data/a", "tank/data/b", "tank/data/c", "tank/data/d"}},
		{Name: "tank/media"},
	})
	c, err := Parse([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	if c.Datasets[0].SSDValue != 1<<20 || c.Datasets[1].SSDValue != 16<<20 {
		t.Errorf("ssd values %v %v", c.Datasets[0].SSDValue, c.Datasets[1].SSDValue)
	}
	want := "  # tree when added: 5 filesystems (tank/data, tank/data/a, tank/data/b, tank/data/c, ...); " +
		"new inheriting children join\n  - name: tank/data\n"
	if !strings.Contains(text, want) || strings.Count(text, "# tree when added") != 1 {
		t.Errorf("tree comment missing:\n%s", text)
	}
}

// Leading "./" is a config error with a clear message; trailing "/"
// (directory patterns) and plain names are fine.
func TestValidPattern(t *testing.T) {
	for _, ok := range []string{"*.tmp", "cache/", "projects/current", "projects/current/", "a/**/b", "**", "[Cc]ache/"} {
		if err := ValidPattern(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	err := ValidPattern("./projects/**")
	if err == nil || err.Error() != `invalid pattern "./projects/**": write "projects/**"` {
		t.Errorf("./: %v", err)
	}
}

// The template written by dataset add parses, its values are the defaults,
// and every option has a comment. Removing and adding its dataset entry
// gives the same text.
func TestTemplateRoundTrip(t *testing.T) {
	text := Template([]string{"tank/data"})
	c, err := Parse([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	def, err := Parse([]byte("schedule: \"02:00-06:00\"\ndatasets:\n  - name: tank/data\n"))
	if err != nil {
		t.Fatal(err)
	}
	d, dd := c.Datasets[0], def.Datasets[0]
	if c.Batch.MaxBytes != def.Batch.MaxBytes || c.Batch.MaxSeconds != def.Batch.MaxSeconds ||
		c.Batch.OpenRatio() != def.Batch.OpenRatio() || c.RewriteFlags != def.RewriteFlags ||
		d.SSDValue != dd.SSDValue || d.IsEnabled() != dd.IsEnabled() || d.Rules.MinAge != dd.Rules.MinAge ||
		d.Rules.MinSize != dd.Rules.MinSize || d.Rules.MaxSize != dd.Rules.MaxSize ||
		d.Rules.SnapshotShared != dd.Rules.SnapshotShared || c.Schedule.String() != def.Schedule.String() ||
		c.Emergency.IsEnabled() != def.Emergency.IsEnabled() || c.Emergency.StartAt != def.Emergency.StartAt ||
		c.Emergency.StopAt != def.Emergency.StopAt || *c.Emergency.MinAge != *def.Emergency.MinAge ||
		*c.Emergency.Cooldown != *def.Emergency.Cooldown {
		t.Errorf("template values differ from the defaults:\n%+v\n%+v", c, def)
	}
	var comments strings.Builder
	for _, l := range strings.Split(text, "\n") {
		if t := strings.TrimSpace(l); strings.HasPrefix(t, "#") {
			comments.WriteString(t + "\n")
		}
	}
	for _, opt := range []string{"When the mover runs", "Data per batch", "Longest time a window", "Share of the run time", "-P:",
		"encrypted", "cp --reflink", "enabled:", "ssd_value:", "min_age:", "min_size, max_size:", "pinned:",
		"snapshot_shared:", "move:", "skip:", "fills up", "Emergency run", "false = no runs", "Start when the SSD",
		"Stop when", "Never move files younger", "At most one emergency run", "systemctl reload zfs-tierd"} {
		if !strings.Contains(comments.String(), opt) {
			t.Errorf("no comment explains %q", opt)
		}
	}
	for _, l := range strings.Split(text, "\n") {
		if len(l) > 80 {
			t.Errorf("line longer than 80 characters: %q", l)
		}
		if i := strings.Index(l, " #"); i > 0 && strings.TrimSpace(l[:i]) != "" {
			t.Errorf("trailing comment (keep comments above the options): %q", l)
		}
	}
	out, err := EditDatasets([]byte(text), []string{"tank/data"}, []TemplateDataset{{Name: "tank/data"}})
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != text {
		t.Errorf("remove + add changed the template:\n%s", out)
	}
}

// min_age defaults to 24h when missing (also without rules:); an
// explicit 0 stays 0.
func TestMinAgeDefault(t *testing.T) {
	c, err := Parse([]byte("schedule: \"02:00-06:00\"\ndatasets:\n  - name: tank/a\n  - name: tank/b\n    rules:\n      min_age: 0\n" +
		"  - name: tank/c\n    rules:\n      min_size: 1M\n  - name: tank/d\n    rules:\n      min_age: 7d\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := []Duration{DefaultMinAge, 0, DefaultMinAge, Duration(7 * 24 * time.Hour)}
	for i, d := range c.Datasets {
		if d.Rules.MinAge != want[i] {
			t.Errorf("%s: min_age %v, want %v", d.Name, time.Duration(d.Rules.MinAge), time.Duration(want[i]))
		}
	}
	if DefaultMinAge != Duration(24*time.Hour) {
		t.Errorf("DefaultMinAge %v", time.Duration(DefaultMinAge))
	}
}

// The emergency options: defaults, explicit values, validation.
func TestEmergencyConfig(t *testing.T) {
	base := "schedule: \"02:00-06:00\"\ndatasets:\n  - name: tank/a\n"
	c, err := Parse([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	e := c.Emergency
	if !e.IsEnabled() || e.StartAt != 90 || e.StopAt != 75 || *e.MinAge != Duration(time.Hour) || *e.Cooldown != Duration(2*time.Hour) {
		t.Errorf("defaults: %+v min_age %v cooldown %v", e, *e.MinAge, *e.Cooldown)
	}
	c, err = Parse([]byte(base + "emergency:\n  enabled: false\n  start_at: 95%\n  stop_at: 80\n  min_age: 0\n  cooldown: 30m\n"))
	if err != nil {
		t.Fatal(err)
	}
	e = c.Emergency
	if e.IsEnabled() || e.StartAt != 95 || e.StopAt != 80 || *e.MinAge != 0 || *e.Cooldown != Duration(30*time.Minute) {
		t.Errorf("explicit: %+v", e)
	}
	if e.StartAt.String() != "95%" {
		t.Errorf("String %q", e.StartAt.String())
	}
	for _, bad := range []struct{ yaml, want string }{
		{"emergency:\n  start_at: 70%\n", "must be below start_at"},
		{"emergency:\n  stop_at: 90%\n", "must be below start_at"},
		{"emergency:\n  start_at: 120%\n", "above 100%"},
		{"emergency:\n  start_at: 0%\n", "above 0"},
		{"emergency:\n  stop_at: -5%\n", "above 0"},
		{"emergency:\n  start_at: lots\n", "invalid percentage"},
		{"emergency:\n  min_age: -1h\n", "negative"},
		{"emergency:\n  cooldown: soon\n", "invalid duration"},
		{"emergency:\n  start: 90%\n", "not found"},
	} {
		_, err := Parse([]byte(base + bad.yaml))
		if err == nil || !strings.Contains(err.Error(), bad.want) {
			t.Errorf("%q: err %v, want %q", bad.yaml, err, bad.want)
		}
	}
}

// hooks: off by default with a 60 s timeout; paths must be absolute,
// the timeout between 1 s and 1 h.
func TestHooks(t *testing.T) {
	base := "schedule: \"02:00-06:00\"\ndatasets: []\n"
	c, err := Parse([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	if c.Hooks.Before != "" || c.Hooks.After != "" || *c.Hooks.Timeout != DefaultHookTimeout {
		t.Errorf("defaults %+v", c.Hooks)
	}
	c, err = Parse([]byte(base + "hooks:\n  before: /usr/local/sbin/a\n  after: /usr/local/sbin/b\n  timeout: 5m\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Hooks.Before != "/usr/local/sbin/a" || c.Hooks.After != "/usr/local/sbin/b" || *c.Hooks.Timeout != Duration(5*time.Minute) {
		t.Errorf("parsed %+v", c.Hooks)
	}
	for in, want := range map[string]string{
		"hooks:\n  before: notify.sh\n": `hooks.before: "notify.sh" is not an absolute path`,
		"hooks:\n  after: ./n\n":        `hooks.after: "./n" is not an absolute path`,
		"hooks:\n  timeout: 0\n":        "hooks.timeout: 0 not between 1s and 1h",
		"hooks:\n  timeout: 2h\n":       "hooks.timeout: 2h not between 1s and 1h",
		"hooks:\n  befor: /x\n":         "field befor not found",
	} {
		if _, err := Parse([]byte(base + in)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err %v, want %q", in, err, want)
		}
	}
}

// metrics.listen: off by default; HOST:PORT with a host and a port, the
// error names the form; config set writes every valid form so that it
// reads back (an IPv6 address starts with "[", a YAML list otherwise).
func TestMetricsListen(t *testing.T) {
	base := "schedule: \"02:00-06:00\"\ndatasets: []\n"
	c, err := Parse([]byte(base))
	if err != nil || c.Metrics.Listen != "" {
		t.Fatalf("default %+v, err %v", c.Metrics, err)
	}
	for _, bad := range []string{":9567", "9567", "127.0.0.1", "127.0.0.1:0", "127.0.0.1:65536", "127.0.0.1:http", "::1:9567"} {
		_, err := Parse([]byte(base + "metrics:\n  listen: \"" + bad + "\"\n"))
		want := `metrics.listen: "` + bad + `" is not HOST:PORT, write e.g. 127.0.0.1:9567`
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %s", bad, err, want)
		}
	}
	k, ok := FindKey("metrics.listen", false)
	if !ok {
		t.Fatal("no key metrics.listen")
	}
	for _, good := range []string{"127.0.0.1:9567", "0.0.0.0:9567", "[::1]:9567", "[::]:9567", "localhost:9567", ""} {
		v, err := FormatValue(k, []string{good})
		if err != nil {
			t.Fatalf("%s: %v", good, err)
		}
		b, err := SetValue([]byte(base), "", k, v)
		if err != nil {
			t.Fatalf("%s: %v", good, err)
		}
		if c, err := Parse(b); err != nil || c.Metrics.Listen != good {
			t.Errorf("%s: set gives %+v, err %v\n%s", good, c, err, b)
		}
	}
}
