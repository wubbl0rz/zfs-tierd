# zfs-tierd config

<!-- BEGIN GENERATED synopsis: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Synopsis

```
zfs-tierd config
zfs-tierd config add [FLAGS] DATASET ...
zfs-tierd config remove DATASET ...
```
<!-- END GENERATED synopsis -->

## Description

`config` shows the config (`config.yaml`) and changes its list of
datasets. Start here: `zfs-tierd config` shows what can be tiered,
`zfs-tierd config add DATASET` creates the config.

- `zfs-tierd config` shows the config and the datasets that can be
  added. It writes nothing and never asks.
- `zfs-tierd config add DATASET ...` adds datasets. Without a config it
  writes one from the template.
- `zfs-tierd config remove DATASET ...` removes datasets.

The other options (schedule, batch, emergency, rewrite flags, the rules
of each dataset) are edited in the file itself; every option has a
comment that explains it.

## The overview

With a config, `zfs-tierd config` prints:

- the path of the config;
- the global options, one line each, with the values in effect
  (defaults included): `schedule`, `batch` (data per batch, seconds per
  window, share of the run time windows may be open), `emergency` (on or
  off, start and stop fill, `min_age`, `cooldown`) and `rewrite_flags`;
- a table of the configured datasets: DATASET, ENABLED, SSD_VALUE,
  MIN_AGE, SIZE (`min_size` and `max_size` together: `any`, `≥ 1M`,
  `≤ 4G` or `1M–4G`), PINNED, SNAPSHOTS (`snapshot_shared`) and TREE (the
  filesystems of its tree, or why it is no tree root any more, such as
  `missing`);
- the pool findings of `check` (warnings and errors), if any;
- CAN BE ADDED: the datasets in pools with a special vdev that are not
  configured. Ready ones first. Then those whose only problem is a
  missing or too small `special_small_blocks`, marked "config add asks to
  set it". Then the others, with the reason and the command that fixes
  it (a locked dataset, one that is not mounted, an open tiering window,
  a tree where `zfs rewrite` has no effect, and so on).

The datasets that can be added are tree roots: filesystems with their
own `special_small_blocks` above 0, and the children of a pool root that
set nothing. A filesystem that inherits `special_small_blocks` is a
member of its parent's tree; one with a local 0 opted out.

Without a config the overview says `no config yet (PATH)`, lists what can
be added and ends with `add one with: zfs-tierd config add DATASET`.

With `--log-format text` or `json` the same facts are log records: one
`config` record with every global option, one `configured dataset`
record per dataset, the pool findings, and one record per dataset that
can be added (`dataset can be added`, or `dataset not ready for tiering`
with `reason` and `fix`).

## Adding datasets

`zfs-tierd config add DATASET ...` adds the named datasets with the
default rules and the `ssd_value` they have now. A dataset that is
already configured is skipped. If any named dataset is not ready, add
prints the reason and the fix for it and writes nothing (exit 1).

A dataset whose only problem is a missing or too small
`special_small_blocks` can be set up. Before it changes anything, add
shows:

- the `zfs set special_small_blocks=16M DATASET` commands it will run,
- the child filesystems that join each tree,
- zvols below that would inherit the value (their writes would stay on
  the SSD for good), with the commands to exclude them first,

and asks `Continue? [y/N]`. Only `y` or `yes` runs the commands and
writes the config; anything else writes nothing (exit 1). `--yes` does
not ask. Without a terminal on stdin and without `--yes`, add stops with
exit 2 and names the flag, for example
`tank/vm needs special_small_blocks=16M; confirm with --yes`.

16M is the largest value: every block of any recordsize lands on the SSD
first. Setting it is the only change to ZFS that zfs-tierd makes outside
the night's windows.

## Removing datasets

`zfs-tierd config remove DATASET ...` removes the entries of the named
datasets. A dataset that is not in the config is an error, and nothing
is written. remove never asks.

remove never changes ZFS: new writes of the dataset still go to the SSD.
For a dataset with its own `special_small_blocks` it prints the command
that undoes it: `zfs inherit special_small_blocks DATASET`.

<!-- BEGIN GENERATED flags: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Flags

`config add`:

- `--yes`: do not ask

Global flags: `--config`, `--state-dir`, `--log-format`, `--debug`, `--allow-unsafe-paths`; see [zfs-tierd](README.md).
<!-- END GENERATED flags -->

## Writing the config

A new config is written from the template: every option has a comment
that explains it. An existing config is edited, not rewritten: only the
`datasets:` list changes. New entries are appended; removed entries go
together with the comment lines right above them. Everything else,
comments included, stays as it is, and so does the file mode.

Each new entry gets a comment with its tree when it was added (the
dataset and the child filesystems that inherit its
`special_small_blocks`). Children created later join the tree by
themselves.

The Debian package installs the template with an empty list
(`datasets: []`): tiering is off until `config add` fills it.

After writing, add and remove print what changed and the next steps. A
running daemon reads the change after `systemctl reload zfs-tierd`; the
config commands never reload it, so the new config can pass `check` and
`dry-run` first.

## Examples

Show the config and what can be added:

```
zfs-tierd config
```

Add a dataset (creates the config if there is none):

```
zfs-tierd config add tank/data
```

Set up a dataset without `special_small_blocks` and add it, without
asking (scripts):

```
zfs-tierd config add --yes tank/vm   # also set special_small_blocks
```

Remove a dataset:

```
zfs-tierd config remove tank/old
```

Work on a config somewhere else:

```
zfs-tierd --config /etc/zfs-tierd/config.yaml config add tank/data
```

## Exit status

- 0: the overview was shown, or the config was written or nothing had
  to change.
- 1: a dataset is not ready or not in the config, the question was
  answered with no, or an error (the config stays as it was).
- 2: usage error, a question without a terminal (pass `--yes`), or a
  start inside a container.

## See also

[zfs-tierd check](check.md), [zfs-tierd dry-run](dry-run.md),
[zfs-tierd](README.md).
