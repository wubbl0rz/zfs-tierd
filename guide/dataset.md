# zfs-tierd dataset

<!-- BEGIN GENERATED synopsis: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Synopsis

```
zfs-tierd dataset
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
`zfs inherit special_small_blocks DATASET`.

## Writing the config

- A new config comes from the template: each option with a short
  comment and its default. The Debian package installs it with
  `datasets: []` (tiering off).
- An existing config is edited, not rewritten: only the `datasets:`
  list changes; a removed entry takes the comment lines above it.
  Other comments and the file mode stay.
- Each new entry gets a comment naming its tree when added; children
  created later join by themselves.
- The daemon reads the changed config within a minute (see
  [daemon](daemon.md#config-changes)); run `check` and
  `run-once --dry-run` to see what it will do.

## Examples

```
zfs-tierd dataset
zfs-tierd dataset add tank/data
zfs-tierd dataset add --yes tank/vm   # also set special_small_blocks
zfs-tierd dataset add /tank/media   # by its mountpoint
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

## See also

[zfs-tierd config](config.md), [zfs-tierd check](check.md),
[zfs-tierd run-once](run-once.md), [zfs-tierd](README.md).
