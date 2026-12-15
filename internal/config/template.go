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
	return fmt.Sprintf("# tree when added: %d %s (%s%s); new inheriting children are included automatically",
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

// templateHead explains every option, so the file reads without the
// docs. Comments are blocks above the options; the dataset options are
// explained in one block above "datasets:" (config add and remove append
// and remove entries, and a comment at the indentation of an entry goes
// with it).
const templateHead = `# zfs-tierd configuration
#
# zfs-tierd lets new writes land on the SSD (the pool's special vdev) and
# moves them to the HDDs at night with "zfs rewrite". "zfs-tierd config"
# shows it, "zfs-tierd config add|remove DATASET" changes the datasets.
# Check it with "zfs-tierd check", preview a night with "zfs-tierd
# dry-run". Sizes: 512MiB, 16M, 1G; durations: 30m, 24h, 7d.
# A running daemon reads changes after: systemctl reload zfs-tierd

# When the mover runs: daily, local time. The daemon starts the mover at
# the beginning of the window, the mover stops at its end (a running
# batch is finished first). Pick a time without backups and scrubs, and
# before the snapshot jobs (see snapshot_shared below).
schedule: "02:00-06:00"

# The mover works in small batches. While a batch runs, its dataset's
# special_small_blocks is 0 (a "window"), so whatever other programs write
# in that moment goes to the HDDs as well; the correction run after the
# batches brings such writes back to the SSD. Short batches with pauses
# keep this rare.
batch:
  # At most this much data per batch.
  max_bytes: 512MiB
  # A window stays open at most this many seconds (the batch size adapts
  # to the measured speed); a rewrite still running 10 s later is stopped.
  max_seconds: 5
  # Share of the run time windows may be open: 0.5 = after each batch a
  # pause as long as the batch; 1 = no pauses (faster, but more writes of
  # other programs land on the HDDs).
  max_open_ratio: 0.5

# Emergency run: when the SSD fills up during the day, the daemon moves
# the oldest files of the pool at once instead of waiting for the night.
# The fill is checked every few minutes outside the schedule window, as a
# share of the special vdev's data limit (its size less the part ZFS
# keeps for metadata, 25 % by default). The run is a normal mover run
# (windows, open-file checks, pinned files, correction run) that moves
# the oldest files first and stops as soon as the fill is below stop_at.
emergency:
  # On by default: a full SSD makes ZFS write new data to the HDDs
  # anyway, all of it and until the night's run has made room again.
  # false = no runs during the day, e.g. to let the HDDs sleep.
  enabled: true
  # Start when the fill reaches this share of the data limit.
  start_at: 90%
  # Stop as soon as the fill is below this share.
  stop_at: 75%
  # Never move files younger than this, even in an emergency (replaces
  # each dataset's min_age for the emergency run).
  min_age: 1h
  # At most one emergency run per pool within this time. Frequent
  # emergency runs mean the SSD is too small for the daily writes, or
  # the night too short or min_age too long: "zfs-tierd check" says so.
  cooldown: 2h

# Flags for "zfs rewrite": auto = use when available, on = required (an
# error if it cannot be used), off = never.
rewrite_flags:
  # -P (physical rewrite): moved blocks keep their logical birth time, so
  # moving does not enlarge the next incremental "zfs send". Needs the
  # pool feature physical_rewrite ("zfs-tierd check" shows how to enable
  # it). Never used on encrypted datasets: with current ZFS it breaks raw
  # incremental sends ("zfs send -w", OpenZFS #19366). They are moved
  # without -P, so their moved data is in the next incremental send once
  # more. "on" refuses encrypted datasets instead.
  physical: auto
  # -C (ZFS kernel module 2.4.5+): leave blocks shared by block cloning
  # (cp --reflink, the default of cp on Debian 13) where they are, instead
  # of copying them apart (each copy would take its own space on the HDDs).
  skip_cloned: auto

# Datasets to tier. Each one is a tree: the dataset plus every child
# filesystem that inherits its special_small_blocks (children created
# later are included automatically). Options of each entry:
#
#   enabled: false = leave the dataset alone (a window left open by a
#     crash is still closed).
#   ssd_value: the special_small_blocks the dataset should have; "check"
#     warns if it differs. 16M = every block of any recordsize lands on
#     the SSD first.
#   rules:
#     min_age: keep files on the SSD until they are this old, counted
#       from their last change (ctime). Default 24h: a file written at
#       22:00 is only 4 h old at a 02:00 run and moves the night after,
#       so the SSD must hold about two days of writes. 0 = move
#       everything every night; 7d keeps a week of writes for fast reads.
#     min_size, max_size: move only files of at least / at most this
#       size; 0 = no limit.
#     pinned: files that always stay on the SSD; their blocks that ever
#       reach the HDDs are brought back. Patterns as in .gitignore,
#       relative to the dataset's mountpoint: "*.tmp" = a name in any
#       directory; "cache/" = every directory named cache, with all below
#       it; "projects/current" = that file or directory, with all below
#       it; "*", "?", "[a-z]", "**" as usual. No leading "/" or "./", no
#       "!". Case-insensitive on datasets with casesensitivity=insensitive
#       or mixed. Child filesystems mounted below the dataset are matched
#       by their path below it. Every run logs how many files each
#       pattern matches, and warns if a pattern with a "/" matches none.
#     snapshot_shared: what happens to blocks a snapshot still holds.
#       move: they are moved like all others. The snapshot keeps the old
#         copy on the SSD until the last snapshot holding it is
#         destroyed; until then that data takes space twice (SSD and
#         HDDs), afterwards the SSD space is free. Right for rolling
#         snapshots (hourly/daily, kept for days or weeks).
#       skip: blocks written before the newest snapshot stay on the SSD.
#         With rolling or daily snapshots that means almost nothing is
#         ever moved and the SSD fills up. Only for datasets with rare,
#         long-lived or permanent snapshots (where move would keep the
#         data twice for good).
#       Blocks shared with the origin of a clone are never moved.
#
# No datasets ("datasets: []") turns tiering off: the daemon then only
# closes windows left open by a crash.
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
