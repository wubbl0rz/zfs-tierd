# zfs-tierd dataset

<!-- BEGIN GENERATED synopsis: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Synopsis

```
zfs-tierd dataset [FLAGS]
zfs-tierd dataset add [FLAGS] DATASET ...
zfs-tierd dataset remove DATASET ...
```
<!-- END GENERATED synopsis -->

## Description

`dataset` says what is tiered: it shows and changes the list of datasets
in the config. How they are tiered (schedule, batches, rules) is
[config](config.md). Start here.

- `zfs-tierd dataset`: show the configured datasets and those that can
  be added. Writes nothing, never asks.
- `zfs-tierd dataset add DATASET ...`: add datasets; without a config,
  write one from the template.
- `zfs-tierd dataset remove DATASET ...`: remove datasets.

Change the rules of a dataset with
`zfs-tierd config set DATASET KEY VALUE` or `zfs-tierd config edit`.

<!-- BEGIN GENERATED flags: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Flags

`dataset`:

- `--json`: print one JSON document for scripts

`dataset add`:

- `--yes`: do not ask

Global flags: `--config`, `--state-dir`, `--log-format`, `--debug`, `--lock`, `--allow-unsafe-paths`, `--version`; see [zfs-tierd](README.md).
<!-- END GENERATED flags -->

## The overview

- a table of the configured datasets with their rules and TREE: its
  filesystems, or why it is no tree root, in the words of `dataset add`
  (`no such dataset`, `special_small_blocks=0: opted out`, `part of the
  tree of tank/data`), with the fix below the table where there is one;
  `no datasets configured: tiering is off` with
  `zfs-tierd dataset add DATASET` below if the list is empty;
- the pool findings of `check`, if any;
- CAN BE ADDED: datasets in pools with a special vdev that are not
  configured. Ready ones first, then those that only lack
  `special_small_blocks` (`ready, sets special_small_blocks`), then the
  others with reason and fix.

Tree roots can be added: filesystems with their own
`special_small_blocks` above 0, and children of a pool root that set
nothing. A filesystem that inherits the value is in its parent's tree;
a local 0 opts it out.

Without a config the overview says `no config yet: PATH` with
`zfs-tierd dataset add DATASET` below and lists what can be added. With `--log-format text` or `json` each item is a log
record.

## JSON

`dataset --json` prints the overview as one JSON document on stdout,
for scripts; `dataset add` and `remove` have no `--json`. Sizes are bytes, times RFC 3339 with the offset, durations seconds,
percentages numbers; a value that is not known is `null`, an empty
list `[]`. The document is one line; shown indented here. Logs
(warnings and errors only) go to stderr. `version` is 1; it changes only
when a field is renamed, removed or changes its meaning. When the
command stops before it has an answer (the config cannot be read, a
signal), stdout stays empty; the exit status is the same as without
`--json`.

```json
{
  "version": 1,
  "time": "2026-12-16T21:04:00+01:00",
  "config_path": "/etc/zfs-tierd/config.yaml",
  "config_exists": true,
  "datasets": [
    {
      "dataset": "tank/media",
      "enabled": true,
      "ssd_value_bytes": 16777216,
      "min_age_seconds": 604800,
      "min_size_bytes": 0,
      "max_size_bytes": 0,
      "pinned": [],
      "snapshot_shared": "move",
      "clone_shared": "move",
      "filesystems": 1,
      "reason": null,
      "fixes": []
    },
    {
      "dataset": "tank/gone",
      "enabled": true,
      "ssd_value_bytes": 16777216,
      "min_age_seconds": 86400,
      "min_size_bytes": 0,
      "max_size_bytes": 0,
      "pinned": [],
      "snapshot_shared": "move",
      "clone_shared": "move",
      "filesystems": 0,
      "reason": "no such dataset",
      "fixes": []
    }
  ],
  "pool_findings": [
    {
      "level": "warn",
      "scope": "tank",
      "message": "ashift 9 on sdb, mirror-1: slow on 4K disks",
      "note": false,
      "fixes": []
    }
  ],
  "can_be_added": [
    {
      "dataset": "tank/data",
      "status": "ready",
      "filesystems": 3,
      "reason": null,
      "fixes": []
    },
    {
      "dataset": "tank/vm",
      "status": "needs_special_small_blocks",
      "filesystems": 2,
      "reason": "special_small_blocks not set",
      "fixes": ["zfs-tierd dataset add tank/vm"]
    },
    {
      "dataset": "tank/enc",
      "status": "not_ready",
      "filesystems": 1,
      "reason": "locked",
      "fixes": ["zfs mount -l tank/enc"]
    }
  ]
}
```

- `config_path`; `config_exists` false without a config, then
  `datasets` is `[]`.
- `datasets[]`: the rows of the table in config order: `dataset`,
  `enabled`, `ssd_value_bytes`, `min_age_seconds`, `min_size_bytes`,
  `max_size_bytes` (0: no limit), `pinned`, `snapshot_shared`,
  `clone_shared`; `filesystems` of its tree, 0 if it is no tree root: `reason` then
  holds the TREE cell and `fixes` its commands.
- `pool_findings[]`: the pool findings, as in
  [check --json](check.md#json).
- `can_be_added[]`: CAN BE ADDED in its order: `dataset`, `status`
  (`ready`, `needs_special_small_blocks`: `dataset add` sets it,
  `not_ready`), `filesystems` of its tree, `reason` (`null` if ready)
  and `fixes`.

## DATASET arguments

- A dataset name; a trailing `/` is ignored (`tank/data/`).
- A path starting with `/`: the dataset mounted there
  (`/tank/data`). A directory inside a dataset is refused with the
  dataset's name.

`zfs-tierd config set DATASET` and `config get DATASET` take the same
forms.

## Adding datasets

`dataset add` adds the datasets with the default rules and their current
`ssd_value`; configured ones are skipped. If one is not ready, it prints
the reason and fix and writes nothing (exit 1):

- `no such dataset`: check the name with `zfs list`;
- `pool has no special vdev`: the pool cannot be tiered;
- `pool root without special_small_blocks: add a dataset below it`;
- `part of the tree of Y`: add Y with the printed command; if a
  dataset in Y's tree is configured on its own, the fix removes it
  first (both trees together would overlap, and the mover refuses both);
- `part of the tree of Y: already tiered`: Y is configured, nothing to do;
- `Z is in its tree`: Z is configured on its own and lies in the tree of
  the dataset to add; the fix removes Z first;
- `special_small_blocks=0: opted out`: the dataset keeps its data off
  the SSD;
- a finding of `check`, with its fix.

If a dataset only lacks `special_small_blocks`, add shows the
`zfs set special_small_blocks=16M` commands, the children that join the
tree, and the zvols below with commands to exclude them (else their
writes stay on the SSD for good). Then it asks, for example,
`Set special_small_blocks and add 2 datasets? [y/N]`;
`--yes` does not ask. Without a terminal and without `--yes`: exit 2.

16M sends every block of any recordsize to the SSD first. It is the only
ZFS change zfs-tierd makes outside the night's windows.

## Removing datasets

`dataset remove` removes the entries; a dataset not in the config is an
error and nothing is written. It never asks and never changes ZFS: new
writes still go to the SSD. Undo the SSD setting with the printed
`zfs inherit special_small_blocks DATASET`. To move its data to the
HDDs first, run `zfs-tierd move --to hdd --dataset DATASET` before
removing it (unpin its pins first). A dataset with a window
left open by a crash gets a warning instead: close it first with
`zfs-tierd recover --all`. A window of a run in progress needs
nothing: that run closes it (`window of the run in progress`, with the
`zfs inherit` to run after it).

## Writing the config

- A new config comes from the template: each option with a short
  comment and its default. The Debian package installs it with
  `datasets: []` (tiering off).
- An existing config is edited, not rewritten: only the `datasets:`
  list changes; a removed entry takes the comment lines above it.
  Other comments and the file mode stay.
- Each new entry gets a comment naming its tree when added; children
  created later join by themselves.
- Commands that change the config (`config set`, `config edit` when it
  saves, `dataset add`, `dataset remove`) take turns: run at the same
  time, each applies on top of the one before. One that waits more
  than 10 seconds (another is still asking a question) writes nothing
  and names the command to run again (exit 1); `config edit` keeps its
  copy.
- The daemon reads the changed config at once, no reload needed (see
  [daemon](daemon.md#config-changes)); run `check` and
  `run-once --dry-run` to see what it will do.

## Examples

```
zfs-tierd dataset
zfs-tierd dataset --json | jq -r '.can_be_added[] | select(.status == "ready") | .dataset'
zfs-tierd dataset add tank/data
zfs-tierd dataset add --yes tank/vm   # also set special_small_blocks
zfs-tierd dataset add /tank/media     # by its mountpoint
zfs-tierd dataset remove tank/old
zfs-tierd --config /etc/zfs-tierd/config.yaml dataset add tank/data
```

## What it changes

`add` and `remove` change only the `datasets:` list of the config;
`add` also sets `special_small_blocks` after asking.

## Exit status

- 0: success, also when nothing had to change.
- 1: a dataset is not ready or not in the config, an argument is no
  dataset, the answer was no, or an error; the config stays as it was.
- 2: usage error, a question without a terminal (pass `--yes`), or a
  start inside a container.
- 129, 130 or 143: stopped by SIGHUP, SIGINT or SIGTERM.

## See also

[zfs-tierd config](config.md), [zfs-tierd check](check.md),
[zfs-tierd run-once](run-once.md), [zfs-tierd](README.md).
