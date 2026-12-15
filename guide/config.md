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
of each dataset) are edited in the file itself; see Options below.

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

A new config is written from the template: every option with a short
comment and its default. An existing config is edited, not rewritten:
only the `datasets:` list changes. New entries are appended; removed entries go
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

## Options

The comments in the file say what each option does; the details:

- `schedule`: the daemon starts the mover at the start of the window;
  the mover stops at its end (a running batch is finished first).
- `batch`: while a batch runs, its dataset's `special_small_blocks` is 0
  (a window): other programs' writes in that moment go to the HDDs too,
  and the correction run brings them back. Short batches with pauses
  keep this rare.
- `batch.max_seconds`: the batch size adapts to the measured speed; a
  rewrite still running 10 s past `max_seconds` is stopped.
- `batch.max_open_ratio`: 0.5 = after each batch a pause as long as the
  batch. 1 is faster, but more writes of other programs land on the
  HDDs.
- `emergency`: checked every 5 minutes outside the schedule window. The
  fill is a share of the SSD's data limit (its size less the 25 % ZFS
  keeps for metadata by default). The run is a normal mover run, oldest
  files first. On by default: a full SSD sends all new writes to the
  HDDs until the night's run.
- `emergency.min_age`: replaces each dataset's `min_age` in the
  emergency run.
- `emergency.cooldown`: frequent emergency runs mean the SSD is too
  small, the night too short or `min_age` too long; `check` says so.
- `rewrite_flags.physical`: `-P` keeps the logical birth time of moved
  blocks. Needs the pool feature `physical_rewrite` (`check` shows how
  to enable it). Encrypted datasets are moved without `-P` (it breaks
  raw incremental sends, `zfs send -w`), so their moved data is sent
  once more; `on` refuses them instead.
- `rewrite_flags.skip_cloned`: `-C` needs the ZFS kernel module 2.4.5+.
  Without it, cloned blocks (`cp` clones by default on Debian 13) are
  copied apart and each copy takes its own space on the HDDs.
- `enabled: false`: the dataset is skipped; a window left open by a
  crash is still closed.
- `ssd_value`: 16M = every block of any recordsize lands on the SSD
  first.
- `min_age`: counts from the last change (ctime). With 24h, a file
  written at 22:00 is 4 h old at a 02:00 run and moves the night after,
  so the SSD holds about two days of writes. 0 = move everything every
  night; 7d keeps a week on the SSD.
- `pinned`: blocks of pinned files that reach the HDDs are brought back.
  Patterns: see below.
- `snapshot_shared`: `move`: a snapshot keeps the old copy on the SSD
  until it is destroyed; until then the data takes space twice. Right
  for rolling snapshots. `skip`: blocks written before the newest
  snapshot stay; with daily snapshots almost nothing moves and the SSD
  fills up. Blocks shared with a clone's origin are never moved.
- `datasets: []`: tiering is off; the daemon only closes windows left open
  by a crash.

### Pinned patterns

Patterns as in `.gitignore`, relative to the dataset's mountpoint:

- `*.tmp`: that name in any directory;
- `cache/`: every directory named `cache`, with everything below it;
- `projects/current`: that file or directory, with everything below it;
- `*`, `?`, `[a-z]`, `**` as usual; no leading `/` or `./`, no `!`.

Matching is case-insensitive on datasets with `casesensitivity`
`insensitive` or `mixed`. Child filesystems are matched by their path
below the dataset. Every run logs how many files each pattern matches
and warns if a pattern with a `/` matches none.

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
