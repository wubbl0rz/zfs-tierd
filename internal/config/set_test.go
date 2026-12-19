package config

import (
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func mustSet(t *testing.T, data, dataset, key string, values ...string) string {
	t.Helper()
	k, ok := FindKey(key, dataset != "")
	if !ok {
		t.Fatalf("unknown key %s", key)
	}
	v, err := FormatValue(k, values)
	if err != nil {
		t.Fatal(err)
	}
	b, err := SetValue([]byte(data), dataset, k, v)
	if err != nil {
		t.Fatalf("%s: %v", key, err)
	}
	if _, err := Parse(b); err != nil {
		t.Fatalf("result invalid: %v\n%s", err, b)
	}
	return string(b)
}

// Each case changes one line of the hand-edited config; everything else
// stays byte for byte.
func TestSetValueReplaces(t *testing.T) {
	for _, tc := range []struct {
		dataset, key string
		values       []string
		old, new     string
	}{
		{"", "schedule", []string{"22:00-04:00"}, `schedule: "01:00-05:00"    # nights only`, `schedule: 22:00-04:00    # nights only`},
		{"", "batch.max_bytes", []string{"1G"}, "  max_bytes: 256M", "  max_bytes: 1G"},
		{"", "batch.max_seconds", []string{"10"}, "  max_seconds: 3", "  max_seconds: 10"},
		{"", "rewrite_flags.physical", []string{"on"}, "  physical: auto           # keep", `  physical: "on"           # keep`},
		{"tank/a", "ssd_value", []string{"16M"}, "    ssd_value: 1M          # matches", "    ssd_value: 16M          # matches"},
		{"tank/a", "rules.min_age", []string{"0"}, "      min_age: 7d", "      min_age: 0"},
		{"tank/b", "enabled", []string{"true"}, "    enabled: false", "    enabled: true"},
		{"tank/b", "rules.pinned", []string{"a/", "*.iso"}, `      pinned: ["keep/**"]`, `      pinned: ["a/", "*.iso"]`},
		{"tank/b", "rules.pinned", nil, `      pinned: ["keep/**"]`, `      pinned: []`},
		{"tank/c", "rules.max_size", []string{"2G"}, "      max_size: 1G", "      max_size: 2G"},
	} {
		got := mustSet(t, commented, tc.dataset, tc.key, tc.values...)
		if !strings.Contains(commented, tc.old) {
			t.Fatalf("%s: %q not in the test config", tc.key, tc.old)
		}
		if want := strings.Replace(commented, tc.old, tc.new, 1); got != want {
			t.Errorf("%s %s:\n%s", tc.dataset, tc.key, lineDiffT(got, want))
		}
	}
}

// A block list becomes a flow list; its items go, the rest stays.
func TestSetValueBlockList(t *testing.T) {
	got := mustSet(t, commented, "tank/a", "rules.pinned", "x")
	want := strings.Replace(commented, "      pinned:\n        - \"*.iso\"          # keep ISOs on the SSD\n",
		"      pinned: [\"x\"]\n", 1)
	if got != want {
		t.Errorf("\n%s", lineDiffT(got, want))
	}
}

// A missing key goes to its place in the template order, at the
// indentation of its neighbours; a missing block is created.
func TestSetValueInserts(t *testing.T) {
	for _, tc := range []struct {
		dataset, key, value string
		after, insert       string
	}{
		// After the last key before it.
		{"", "batch.max_open_ratio", "1", "  max_seconds: 3\n", "  max_open_ratio: 1\n"},
		{"tank/a", "enabled", "false", "  - name: tank/a\n", "    enabled: false\n"},
		{"tank/a", "rules.max_size", "4G", "      min_age: 7d\n", "      max_size: 4G\n"},
		{"tank/c", "rules.min_size", "1M", "tank/c           # last one\n    rules:\n", "      min_size: 1M\n"},
		{"tank/c", "rules.snapshot_shared", "skip", "      max_size: 1G\n", "      snapshot_shared: skip\n"},
		{"tank/c", "rules.clone_shared", "skip", "      max_size: 1G\n", "      clone_shared: skip\n"},
		// A new block after the block before it.
		{"", "emergency.enabled", "false", "  max_seconds: 3\n", "emergency:\n  enabled: false\n"},
		// The last key of an entry, with trailing comment lines.
		{"tank/b", "ssd_value", "4M", "    enabled: false\n", "    ssd_value: 4M\n"},
	} {
		got := mustSet(t, commented, tc.dataset, tc.key, tc.value)
		if want := strings.Replace(commented, tc.after, tc.after+tc.insert, 1); got != want {
			t.Errorf("%s %s:\n%s", tc.dataset, tc.key, lineDiffT(got, want))
		}
	}
	// Before the first key after it, above its comment lines.
	tmpl := Template([]string{"tank/a"})
	noSchedule := strings.Replace(tmpl, "# When the mover runs, daily, local time. Pick a time without backups\n# and scrubs, before the snapshot jobs.\nschedule: \"02:00-06:00\"\n", "", 1)
	got := mustSetRaw(t, noSchedule, "", "schedule", "01:00-02:00")
	if want := strings.Replace(noSchedule, "# The mover moves files", "schedule: 01:00-02:00\n# The mover moves files", 1); got != want {
		t.Errorf("schedule:\n%s", lineDiffT(got, want))
	}
	// Below a key without value; at the end of the file.
	got = mustSet(t, "schedule: 01:00-02:00\nbatch:\n# x\n", "", "batch.max_seconds", "9")
	if want := "schedule: 01:00-02:00\nbatch:\n  max_seconds: 9\n# x\n"; got != want {
		t.Errorf("empty block: %q", got)
	}
	got = mustSet(t, "schedule: 01:00-02:00", "", "batch.max_seconds", "9")
	if want := "schedule: 01:00-02:00\nbatch:\n  max_seconds: 9\n"; got != want {
		t.Errorf("end of file: %q", got)
	}
}

// mustSetRaw is mustSet without validation (the input lacks schedule).
func mustSetRaw(t *testing.T, data, dataset, key string, values ...string) string {
	t.Helper()
	k, _ := FindKey(key, dataset != "")
	v, err := FormatValue(k, values)
	if err != nil {
		t.Fatal(err)
	}
	b, err := SetValue([]byte(data), dataset, k, v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSetValueTemplate(t *testing.T) {
	tmpl := Template([]string{"tank/a", "tank/b"})
	got := mustSet(t, tmpl, "tank/b", "rules.pinned")
	old := "      pinned: [\"*.tmp\", \"*.part\"]\n      snapshot_shared: move\n      clone_shared: move\n"
	if i := strings.LastIndex(tmpl, old); i < 0 || got != tmpl[:i]+"      pinned: []\n      snapshot_shared: move\n      clone_shared: move\n" {
		t.Errorf("\n%s", got)
	}
	c, _ := Parse([]byte(got))
	if !slices.Equal(c.Datasets[0].Rules.Pinned, []string{"*.tmp", "*.part"}) || len(c.Datasets[1].Rules.Pinned) != 0 {
		t.Errorf("pinned %v %v", c.Datasets[0].Rules.Pinned, c.Datasets[1].Rules.Pinned)
	}
	// Odd patterns read back as given.
	odd := []string{`a"b`, `c\d`, "e f", "ü*", "x, y]"}
	c, _ = Parse([]byte(mustSet(t, tmpl, "tank/a", "rules.pinned", odd...)))
	if !slices.Equal(c.Datasets[0].Rules.Pinned, odd) {
		t.Errorf("pinned %q", c.Datasets[0].Rules.Pinned)
	}
}

func TestSetValueErrors(t *testing.T) {
	k, _ := FindKey("enabled", true)
	if _, err := SetValue([]byte(commented), "tank/x", k, "true"); !errors.Is(err, ErrNoDataset) {
		t.Errorf("unknown dataset: %v", err)
	}
	if _, err := SetValue([]byte("schedule: 01:00-02:00\n"), "tank/x", k, "true"); !errors.Is(err, ErrNoDataset) {
		t.Errorf("no datasets: %v", err)
	}
	for _, tc := range []struct {
		key    string
		values []string
	}{
		{"emergency.enabled", []string{"maybe"}},
		{"batch.max_seconds", []string{"5s"}},
		{"batch.max_open_ratio", []string{"half"}},
		{"batch.max_open_ratio", []string{"NaN"}},
		{"schedule", []string{"01:00-\n02:00"}},
		{"batch.max_bytes", []string{"lots"}},
	} {
		k, _ := FindKey(tc.key, false)
		var ve *ValueError
		if _, err := FormatValue(k, tc.values); !errors.As(err, &ve) || !strings.Contains(err.Error(), k.Form) {
			t.Errorf("%s %q: %v", tc.key, tc.values, err)
		}
	}
	k, _ = FindKey("schedule", false)
	if _, err := FormatValue(k, []string{"a", "b"}); err == nil {
		t.Error("two values for a scalar accepted")
	}
	// A block scalar is left to the user.
	if _, err := SetValue([]byte("schedule: |\n  01:00-02:00\n"), "", k, "x"); !errors.Is(err, ErrInPlace) {
		t.Errorf("block scalar: %v", err)
	}
}

// Keys names every option of Config and Dataset, and nothing else: a
// new option fails here until it has its line in Keys.
func TestKeysComplete(t *testing.T) {
	var global, dataset []string
	leaves(reflect.TypeFor[Config](), "", &global)
	leaves(reflect.TypeFor[Dataset](), "", &dataset)
	global = slices.DeleteFunc(global, func(s string) bool { return s == "datasets" })
	dataset = slices.DeleteFunc(dataset, func(s string) bool { return s == "name" })
	slices.Sort(global)
	slices.Sort(dataset)
	if g := slices.Sorted(slices.Values(KeyNames(false))); !slices.Equal(g, global) {
		t.Errorf("global keys %v, want %v", g, global)
	}
	if d := slices.Sorted(slices.Values(KeyNames(true))); !slices.Equal(d, dataset) {
		t.Errorf("dataset keys %v, want %v", d, dataset)
	}
}

// leaves lists the yaml keys of the options of struct t, dotted.
func leaves(t reflect.Type, prefix string, out *[]string) {
	for f := range t.Fields() {
		name, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
		if name == "" || name == "-" {
			continue
		}
		ft := f.Type
		if ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		if ft.Kind() == reflect.Struct && ft.NumField() > 0 && ft.Field(0).Tag.Get("yaml") != "" {
			leaves(ft, prefix+name+".", out)
			continue
		}
		*out = append(*out, prefix+name)
	}
}

func TestNearKeys(t *testing.T) {
	for in, want := range map[string]string{
		"min_age":          "emergency.min_age rules.min_age",
		"batch.max_second": "batch.max_seconds",
		"pined":            "rules.pinned",
		"batch.max_secs":   "batch.max_seconds",
	} {
		if got := strings.Join(NearKeys(in), " "); got != want {
			t.Errorf("%s: %q, want %q", in, got, want)
		}
	}
}

// lineDiffT shows the lines that differ.
func lineDiffT(got, want string) string {
	g, w := strings.Split(got, "\n"), strings.Split(want, "\n")
	var b strings.Builder
	for i := range max(len(g), len(w)) {
		var gl, wl string
		if i < len(g) {
			gl = g[i]
		}
		if i < len(w) {
			wl = w[i]
		}
		if gl != wl {
			b.WriteString("got:  " + gl + "\nwant: " + wl + "\n")
		}
	}
	return b.String()
}

// Value finds every key and shows set values, defaults and unset
// options as config shows them.
func TestConfigValue(t *testing.T) {
	c, err := Parse([]byte(`schedule: "02:00-06:00"
batch:
  max_bytes: 1G
hooks:
  before: /usr/local/bin/x
datasets:
  - name: tank/data
    rules:
      min_age: 7d
      pinned: ["*.iso", "cache/"]
  - name: tank/b
`))
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range Keys {
		if _, ok := c.Value("tank/data", k); !ok {
			t.Errorf("%s: not found", k.Name)
		}
	}
	for _, tc := range []struct{ dataset, key, want string }{
		{"", "schedule", "02:00-06:00"},
		{"", "batch.max_bytes", "1G"},
		{"", "batch.max_seconds", strconv.Itoa(DefaultMaxSeconds)},
		{"", "emergency.enabled", "true"},
		{"", "emergency.start_at", "90%"},
		{"", "hooks.before", "/usr/local/bin/x"},
		{"", "hooks.after", "(unset)"},
		{"tank/data", "rules.min_age", "7d"},
		{"tank/b", "rules.min_age", DefaultMinAge.String()},
		{"tank/data", "rules.pinned", `["*.iso", "cache/"]`},
		{"tank/b", "rules.pinned", "(unset)"},
		{"tank/b", "enabled", "true"},
		{"tank/b", "rules.max_size", "0"},
		{"tank/b", "rules.snapshot_shared", "move"},
	} {
		k, _ := FindKey(tc.key, tc.dataset != "")
		if got, ok := c.Value(tc.dataset, k); !ok || got != tc.want {
			t.Errorf("%s %s: %q %v, want %q", tc.dataset, tc.key, got, ok, tc.want)
		}
	}
	if _, ok := c.Value("tank/none", Keys[len(Keys)-1]); ok {
		t.Error("unknown dataset found")
	}
}

// Values gives the items of a list and nothing for an unset option.
func TestConfigValues(t *testing.T) {
	c, err := Parse([]byte(`schedule: "02:00-06:00"
datasets:
  - name: tank/data
    rules:
      min_age: 7d
      pinned: ["*.iso", "a \"b\""]
  - name: tank/b
`))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		dataset, key string
		want         []string
	}{
		{"", "schedule", []string{"02:00-06:00"}},
		{"", "hooks.after", nil},
		{"tank/data", "rules.min_age", []string{"7d"}},
		{"tank/data", "rules.pinned", []string{"*.iso", `a "b"`}},
		{"tank/b", "rules.pinned", nil},
	} {
		k, _ := FindKey(tc.key, tc.dataset != "")
		if got, ok := c.Values(tc.dataset, k); !ok || !slices.Equal(got, tc.want) {
			t.Errorf("%s %s: %q %v, want %q", tc.dataset, tc.key, got, ok, tc.want)
		}
	}
	if _, ok := c.Values("tank/none", Keys[len(Keys)-1]); ok {
		t.Error("unknown dataset found")
	}
}

// A switch takes yes/no and on/off as the overviews show it; the file
// gets true or false.
func TestFormatValueBool(t *testing.T) {
	k, _ := FindKey("enabled", true)
	for in, want := range map[string]string{"true": "true", "yes": "true", "on": "true", "Yes": "true",
		"false": "false", "no": "false", "off": "false", "OFF": "false"} {
		if got, err := FormatValue(k, []string{in}); err != nil || got != want {
			t.Errorf("%s: %q %v, want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"1", "y", "enabled", ""} {
		if got, err := FormatValue(k, []string{in}); err == nil {
			t.Errorf("%q accepted as %q", in, got)
		}
	}
}

// A size takes the ZFS form only; another spelling names it.
func TestFormatValueSize(t *testing.T) {
	k, _ := FindKey("batch.max_bytes", false)
	for in, want := range map[string]string{"512M": "512M", "1.5G": "1.5G", "4096": "4096", "0": "0", "1g": "1g", ".5K": ".5K"} {
		if got, err := FormatValue(k, []string{in}); err != nil || got != want {
			t.Errorf("%s: %q %v, want %q", in, got, err, want)
		}
	}
	for in, want := range map[string]string{
		"512MiB": "batch.max_bytes: 512MiB, write it as 512M",
		"1 GB":   "batch.max_bytes: 1 GB, write it as 1G",
		"lots":   `batch.max_bytes: invalid value "lots", expected a size (e.g. 512M)`,
	} {
		if got, err := FormatValue(k, []string{in}); err == nil || err.Error() != want {
			t.Errorf("%q: %q %v, want %q", in, got, err, want)
		}
	}
}
