package config

import (
	"slices"
	"strings"
	"testing"
)

// A hand-edited config: comments everywhere, own alignment, a flow list
// and a block list inside the entries, blank lines between entries.
const commented = `# my tiering config
# (hand-edited)

schedule: "01:00-05:00"    # nights only

batch:                     # tuned
  max_bytes: 256MiB
  max_seconds: 3

datasets:
  # the main share
  - name: tank/a
    ssd_value: 1M          # matches special_small_blocks
    rules:
      min_age: 7d
      pinned:
        - "*.iso"          # keep ISOs on the SSD

  # old stuff, remove soon
  - name: tank/b
    enabled: false
    rules:
      pinned: ["keep/**"]
      # trailing note of b

  - name: tank/c           # last one
    rules:
      max_size: 1G
# below the list
rewrite_flags:
  physical: auto           # keep
`

func mustEdit(t *testing.T, data string, remove []string, add ...TemplateDataset) string {
	t.Helper()
	b, err := EditDatasets([]byte(data), remove, add)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Parse(b); err != nil {
		t.Fatalf("edited config invalid: %v\n%s", err, b)
	}
	return string(b)
}

func TestEditDatasetsRemoveMiddle(t *testing.T) {
	got := mustEdit(t, commented, []string{"tank/b"})
	want := strings.Replace(commented, `  # old stuff, remove soon
  - name: tank/b
    enabled: false
    rules:
      pinned: ["keep/**"]
      # trailing note of b

`, "", 1)
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

func TestEditDatasetsRemoveFirstAndLastAddOne(t *testing.T) {
	got := mustEdit(t, commented, []string{"tank/a", "tank/c"},
		TemplateDataset{Name: "tank/new", SSDValue: 16 << 20, Members: []string{"tank/new", "tank/new/x"}})
	want := `# my tiering config
# (hand-edited)

schedule: "01:00-05:00"    # nights only

batch:                     # tuned
  max_bytes: 256MiB
  max_seconds: 3

datasets:
  # old stuff, remove soon
  - name: tank/b
    enabled: false
    rules:
      pinned: ["keep/**"]
      # trailing note of b

` + DatasetEntry(TemplateDataset{Name: "tank/new", SSDValue: 16 << 20, Members: []string{"tank/new", "tank/new/x"}}) +
		`# below the list
rewrite_flags:
  physical: auto           # keep
`
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	c, _ := Parse([]byte(got))
	if !slices.Equal(c.Names(), []string{"tank/b", "tank/new"}) || c.Datasets[0].IsEnabled() ||
		c.Datasets[1].Rules.Pinned[0] != "*.tmp" {
		t.Errorf("parsed %+v", c.Datasets)
	}
}

// Adding keeps every existing byte; the new entries follow the last one.
func TestEditDatasetsAddKeepsAll(t *testing.T) {
	got := mustEdit(t, commented, nil, TemplateDataset{Name: "tank/d"}, TemplateDataset{Name: "tank/e"})
	i := strings.Index(commented, "# below the list")
	want := commented[:i] + DatasetEntry(TemplateDataset{Name: "tank/d"}) + DatasetEntry(TemplateDataset{Name: "tank/e"}) + commented[i:]
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	c, _ := Parse([]byte(got))
	if c.Datasets[0].Rules.MinAge == 0 || c.Schedule.String() != "01:00-05:00" {
		t.Errorf("parsed %+v", c)
	}
}

// The template itself: remove one, add one, other indentation.
func TestEditDatasetsTemplate(t *testing.T) {
	tpl := TemplateTrees([]TemplateDataset{{Name: "tank/a", Members: []string{"tank/a"}}, {Name: "tank/b"}})
	got := mustEdit(t, tpl, []string{"tank/a"}, TemplateDataset{Name: "tank/c"})
	if want := TemplateTrees([]TemplateDataset{{Name: "tank/b"}, {Name: "tank/c"}}); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}

	// Dash at the column of the key, entry at the end of the file
	// without a final newline.
	in := "schedule: \"02:00-06:00\"\ndatasets:\n- name: tank/a\n  ssd_value: 1M"
	got = mustEdit(t, in, nil, TemplateDataset{Name: "tank/b"})
	if !strings.HasPrefix(got, in+"\n- name: tank/b\n  enabled: true\n") {
		t.Errorf("got\n%s", got)
	}
}

func TestEditDatasetsEmptyList(t *testing.T) {
	for _, in := range []string{
		"schedule: \"02:00-06:00\"\ndatasets:   # none yet\nbatch:\n  max_seconds: 5\n",
		"schedule: \"02:00-06:00\"\ndatasets: []   # none yet\nbatch:\n  max_seconds: 5\n",
		"schedule: \"02:00-06:00\"\nbatch:\n  max_seconds: 5\n",
	} {
		got := mustEdit(t, in, nil, TemplateDataset{Name: "tank/a"})
		c, _ := Parse([]byte(got))
		if !slices.Equal(c.Names(), []string{"tank/a"}) || !strings.Contains(got, "batch:\n  max_seconds: 5\n") {
			t.Errorf("%q:\n%s", in, got)
		}
	}
	for _, in := range []string{
		"datasets: [{name: tank/a}]\n",
		"datasets: ~\n",
		"datasets: tank/a\n",
		"datasets:\n  - tank/a\n",
	} {
		if _, err := EditDatasets([]byte(in), nil, []TemplateDataset{{Name: "x/y"}}); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
}

func TestDatasetNames(t *testing.T) {
	n, err := DatasetNames([]byte(commented))
	if err != nil || !slices.Equal(n, []string{"tank/a", "tank/b", "tank/c"}) {
		t.Errorf("%v %v", n, err)
	}
	if _, err := DatasetNames([]byte("datasets:\n  - enabled: true\n")); err == nil {
		t.Error("entry without name accepted")
	}
}

// Removing the last entry before a blank line (or the end of the file)
// takes the blank line above it along: no double blank lines.
func TestEditDatasetsRemoveLastNoDoubleBlank(t *testing.T) {
	const sched = "schedule: \"02:00-06:00\"\n"
	in := sched + "datasets:\n  - name: tank/a\n\n  # old\n  - name: tank/b\n\nrewrite_flags:\n  physical: auto\n"
	if got, want := mustEdit(t, in, []string{"tank/b"}), sched+"datasets:\n  - name: tank/a\n\nrewrite_flags:\n  physical: auto\n"; got != want {
		t.Errorf("got\n%q\nwant\n%q", got, want)
	}
	in = sched + "datasets:\n  - name: tank/a\n\n  - name: tank/b\n"
	if got, want := mustEdit(t, in, []string{"tank/b"}), sched+"datasets:\n  - name: tank/a\n"; got != want {
		t.Errorf("end of file: got %q, want %q", got, want)
	}
	in = sched + "datasets:\n\n  - name: tank/a\n\n  - name: tank/b\n\nbatch:\n  max_seconds: 3\n"
	if got, want := mustEdit(t, in, []string{"tank/a", "tank/b"}), sched+"datasets:\n\nbatch:\n  max_seconds: 3\n"; got != want {
		t.Errorf("all: got %q, want %q", got, want)
	}
}
