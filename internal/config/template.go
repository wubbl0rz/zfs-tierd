package config

import (
	"fmt"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Template returns a commented config with the given datasets and the
// defaults. deploy/config.example.yaml, the default config of the
// package, is Template without datasets (checked by a test).
func Template(datasets []string) string {
	ds := make([]TemplateDataset, len(datasets))
	for i, n := range datasets {
		ds[i] = TemplateDataset{Name: n}
	}
	return TemplateTrees(ds)
}

// TemplateDataset is one dataset entry of the template.
type TemplateDataset struct {
	Name     string
	SSDValue Size // 0: DefaultSSDValue
	// Members are the filesystems of its tree when it was added (the
	// dataset first); nil: no tree comment.
	Members []string
}

// maxTreeNames caps the member names in the tree comment of a dataset.
const maxTreeNames = 4

// TreeComment is the comment above a dataset entry naming the
// filesystems of its tree when it was added (a snapshot: trees are
// computed anew on every run).
func TreeComment(members []string) string {
	names := members
	more := ""
	if len(names) > maxTreeNames {
		names, more = names[:maxTreeNames], ", ..."
	}
	fs := "filesystems"
	if len(members) == 1 {
		fs = "filesystem"
	}
	return fmt.Sprintf("# tree when added: %d %s (%s%s); new inheriting children join",
		len(members), fs, strings.Join(names, ", "), more)
}

// TemplateTrees is Template with the ssd_value of every dataset and a
// tree comment (TreeComment) above every dataset with members. Without
// datasets the list is "datasets: []" (tiering off).
func TemplateTrees(datasets []TemplateDataset) string {
	var b strings.Builder
	b.WriteString(templateHead)
	if len(datasets) == 0 {
		b.WriteString("datasets: []\n")
		return b.String()
	}
	b.WriteString("datasets:\n")
	for _, d := range datasets {
		b.WriteString(DatasetEntry(d))
	}
	return b.String()
}

// templateHead names every option in one line or two; the details are
// in guide/config.md. Comments are blocks above the options; the dataset options are
// explained in one block above "datasets:" (dataset add and remove append
// and remove entries, and a comment at the indentation of an entry goes
// with it).
const templateHead = `# zfs-tierd configuration. Details: zfs-tierd help --guide
# Sizes as ZFS writes them: 512M, 1.5G, 4096. Durations: 30m, 24h, 7d.
# "zfs-tierd config" shows it; "zfs-tierd dataset add|remove DATASET"
# changes the datasets. Change it with "zfs-tierd config edit" or
# "config set": the daemon reads it at once. Edited another way:
# systemctl reload zfs-tierd

# When the mover runs, daily, local time. Pick a time without backups
# and scrubs, before the snapshot jobs.
schedule: "02:00-06:00"

# The mover moves files in batches, each in a short window.
batch:
  # Data per batch.
  max_bytes: 512M
  # Longest time a window stays open, in seconds.
  max_seconds: 5
  # Share of the run time windows may be open; 1 = no pauses.
  max_open_ratio: 0.5

# Emergency run: when the SSD fills up during the day, move the oldest
# files at once instead of waiting for the night.
emergency:
  # false = no runs during the day (e.g. to let the HDDs sleep).
  enabled: true
  # Start when the SSD is this full.
  start_at: 90%
  # Stop when it is below this.
  stop_at: 75%
  # Never move files younger than this.
  min_age: 1h
  # At most one emergency run per pool within this time.
  cooldown: 2h

# Flags of "zfs rewrite": auto = if available, on = required, off = never.
rewrite_flags:
  # -P: moving does not enlarge incremental sends; not on encrypted data.
  physical: auto

# Scripts run before and after every mover run, e.g. to send a
# notification (not by check, move or a dry run).
hooks:
  # Absolute path of a root-owned script; "" = none.
  before: ""
  # Runs at the end, also after a failure; gets the result.
  after: ""
  # A hook still running after this is killed.
  timeout: 60s

# Where the daemon serves Prometheus metrics, e.g. 127.0.0.1:9567; "" = off.
metrics:
  listen: ""

# Datasets to tier, each with its child filesystems that inherit
# special_small_blocks. Options of each entry:
#   enabled: false = skip the dataset.
#   ssd_value: the special_small_blocks it should have ("check" warns).
#   rules:
#     min_age: keep files on the SSD this long after creation or last write.
#     min_size, max_size: smallest / largest file to move; 0 = no limit.
#     pinned: files that always stay on the SSD; .gitignore patterns.
#     snapshot_shared: blocks a snapshot holds. move: moved anyway (for
#       rolling snapshots); skip: stay on the SSD (rare snapshots only).
#     clone_shared: blocks shared by block cloning (cp --reflink).
#       move: moved, each file gets its own copy; skip: stay on the SSD.
# "datasets: []" turns tiering off.
`

// DatasetEntry is the template text of one dataset entry (with its tree
// comment), as an item of the datasets list indented by two spaces.
func DatasetEntry(d TemplateDataset) string {
	var b strings.Builder
	if len(d.Members) > 0 {
		fmt.Fprintf(&b, "  %s\n", TreeComment(d.Members))
	}
	v := d.SSDValue
	if v == 0 {
		v = DefaultSSDValue
	}
	fmt.Fprintf(&b, `  - name: %s
    enabled: true
    ssd_value: %s
    rules:
      min_age: 24h
      min_size: 0
      max_size: 0
      pinned: ["*.tmp", "*.part"]
      snapshot_shared: move
      clone_shared: move
`, yamlString(d.Name), v.ZFS())
	return b.String()
}

// yamlString returns s as a YAML scalar: plain where that reads back as s
// ("tank/sp ace"), quoted otherwise ("tank/a: b", trailing spaces, "on").
// Dataset names may contain spaces and ':'.
func yamlString(s string) string {
	b, err := yaml.Marshal(s)
	if err != nil {
		return fmt.Sprintf("%q", s)
	}
	return strings.TrimSuffix(string(b), "\n")
}
