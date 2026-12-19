# zfs-tierd move

<!-- BEGIN GENERATED synopsis: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Synopsis

```
zfs-tierd move --to ssd|hdd [FLAGS] PATH ...
zfs-tierd move --to ssd|hdd [FLAGS] --dataset DATASET
```
<!-- END GENERATED synopsis -->

## Description

`move` moves files and directories to the HDDs or the SSD now, whatever
the schedule and `min_age` say: to free the SSD of a finished project,
or to bring back a directory you will work on.

- A path must lie in an enabled, configured tree. Symlinks and other
  mounts are never crossed (an error names them).
- A filesystem's mountpoint only moves with `--dataset`: a configured
  dataset (its tree) or a tree member (with the members below it).

<!-- BEGIN GENERATED flags: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Flags

- `--to ssd|hdd`: where to move the files (required)
- `--dataset DATASET`: move a whole filesystem instead of paths
- `--until DURATION|DATE`: keep on the SSD this long or until DATE, not min_age
- `--yes`: do not ask
- `--dry-run`: show what would move, change nothing in ZFS
- `-v, --verbose`: list every file or path

Global flags: `--config`, `--state-dir`, `--log-format`, `--debug`, `--lock`, `--allow-unsafe-paths`, `--version`; see [zfs-tierd](README.md).
<!-- END GENERATED flags -->

## Overview and question

`move` first shows an overview per target: files and bytes on the SSD
and the HDDs, what moves, what is already there, open, pinned, young
and other skipped files, the skipped files by reason as in
[run-once](run-once.md) (`skipped: 1 open, 1 in snapshot, 2 in
metadata`), an estimated time (at 100M/s with the pauses of
`batch.max_open_ratio`), and the SSD fill before and after,
in percent of its data limit (`SSD of tank: 33% → 41% of 2.90G`).
Then it asks, for example,
`Move 3 files (1.20G) to the HDDs? [y/N]`.

- `--yes`: do not ask. Without a terminal it is required (exit 2).
- `--dry-run`: the overview only; with `-v` also the files. It
  excludes `--yes`. It takes no lock; a dataset another run is moving
  right now is an error, `another zfs-tierd run is in progress: not
  planned` (exit 1): try again after that run.

In the log (`--log-format text`, journald) every line of the move
carries `run=move`, with `--dry-run` `run=dry-run`.

The question holds no lock, so a forgotten prompt does not block the
night. After `y` move takes the lock and plans again.
While it moves, a progress line on a terminal shows the dataset
(`[2/5]`), its bytes and those of the whole move, both directions alike.

## To the HDDs

Like a night: in windows, with a correction run afterwards.
Files of `rules.pinned` are skipped; young files move (`min_age`, the
size rules and the keep list do not apply). `--to hdd` removes its
targets from the keep list.

A target pinned with [pin](pin.md), inside a pin or holding one is an
error (exit 1), also with `--dry-run`: nothing moves, the keep list
stays. Unpin first:

```
/tank/data/db: pinned, nothing moved
  zfs-tierd unpin /tank/data/db
/tank/data: holds the pinned /tank/data/db, nothing moved
  zfs-tierd unpin /tank/data/db
```

## To the SSD

`--to ssd` rewrites the files without a window. They then stay on
the SSD for the dataset's `min_age`: the keep list (`keep.json` in the
state directory) has one entry per target, and nightly runs skip it
until the first schedule after it expires
(`kept on SSD until Fri 18 Dec 02:00`). A directory covers files moved
into it later. An entry follows its filesystem through `zfs rename`;
once the filesystem is destroyed, it keeps nothing. With `min_age: 0` there is
no entry and the next night moves the files back (move warns).
An unreadable keep list is ignored: the nights may move the files back.
A keep list that cannot be written after the move is an error (exit 1):
the files are on the SSD, but the next night may move them back. The
fix line repeats the move; run it once the error is fixed, it then only
writes the entry.

`--until` sets when the entry expires instead of `min_age`, also with
`min_age: 0`:

- `--until 30d`: a duration from now, written like `min_age`.
- `--until 2027-01-31`: a date; the files stay through that day, until
  midnight at its end (local time). move and explain show that day:
  `kept on SSD through Sun 31 Jan 2027, moves Mon 1 Feb 2027 02:00`.
- `--until 2027-01-31T08:00:00+01:00`: an RFC 3339 time.

It must lie in the future, at most 100 years ahead, and works only with
`--to ssd`; anything else is a usage error before anything moves. A new
`move --to ssd` of a target already kept replaces its entry, also with
an earlier time; without `--until` the new entry ends after `min_age`.
A pinned target keeps its pin: the overview says
`pinned on SSD: stays until zfs-tierd unpin`, the log
`already pinned: pin kept`. For files
that stay on the SSD for good, use [pin](pin.md), or `rules.pinned`
for patterns (see [config](config.md)).

What does not fit below the SSD's data limit (less 5%, at least
16M) or the quota is cut, with a warning; if nothing fits, move refuses
(exit 1), also when the SSD is at or above its data limit. A target
whose files were all cut, or not moved because the SSD filled up
meanwhile, gets no keep entry. Once the SSD reaches its data limit
during the move, it stops with a warning; the rest stays on the HDDs.

## Examples

```
zfs-tierd move --to hdd /tank/data/old-photos
zfs-tierd move --to ssd --until 30d /tank/data/project
zfs-tierd move --to hdd --dataset tank/data/archive
zfs-tierd move --to ssd --yes /tank/data/project
zfs-tierd move --to ssd --until 2027-01-31 --dry-run -v /tank/data/project
```

## What it changes

Only where file blocks are; contents, times and attributes stay. It runs
like `run-once` (lock, recovery, pool health, open-file checks, space
guard, output) but ignores the schedule: a move may run for days.

## Exit status

- 0: moved, or nothing to move.
- 1: a failure, a pinned target (`--to hdd`), no room on the SSD, the
  keep list cannot be written, another run holds the lock (also a
  dry run that meets its window), or the answer was no.
- 2: usage error, a wrong target, a question without a terminal, or a
  start inside a container.
- 129, 130 or 143: stopped by SIGHUP, SIGINT or SIGTERM, also if an
  error was logged before; the table's `STATUS` says `stopped`.

## See also

[zfs-tierd run-once](run-once.md), [zfs-tierd](README.md).
