# zfs-tierd move

<!-- BEGIN GENERATED synopsis: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Synopsis

```
zfs-tierd move --target ssd|hdd [FLAGS] PATH ...
zfs-tierd move --target ssd|hdd [FLAGS] --dataset DATASET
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

- `--target ssd|hdd`: where to move the files (required)
- `--dataset DATASET`: move a whole filesystem instead of paths
- `--yes`: do not ask
- `--dry-run`: show the overview only, move nothing
- `-v, --verbose`: list every file
- `--lock PATH`: mover lock file (default: /run/zfs-tierd.lock)

Global flags: `--config`, `--state-dir`, `--log-format`, `--debug`, `--allow-unsafe-paths`; see [zfs-tierd](README.md).
<!-- END GENERATED flags -->

## Overview and question

`move` first shows an overview per target: files and bytes on the SSD
and the HDDs, what moves, what is already there, open, pinned, young
and other skipped files, and an estimated time (at 100 MiB/s with the
pauses of `batch.max_open_ratio`). Then it asks `Start? [y/N]`.

- `--yes`: do not ask. Without a terminal it is required (exit 2).
- `--dry-run`: the overview only; with `-v` also the files.

The question holds no lock, so a forgotten prompt does not block the
night. After `y` move takes the lock and plans again.
While it moves, a progress line on a terminal shows the dataset
(`[2/5]`), its bytes and those of the whole move, both directions alike.

## To the HDDs

Like a night: in tiering windows, with a correction run afterwards.
Pinned files are skipped; young files move (`min_age`, the size rules
and the keep list do not apply). `--target hdd` removes its targets
from the keep list.

## To the SSD

`--target ssd` rewrites the files without a window. They then stay on
the SSD for the dataset's `min_age`: the keep list (`keep.json` in the
state directory) has one entry per target, and nightly runs skip it. A
directory covers files moved into it later. With `min_age: 0` there is
no entry and the next night moves the files back (move warns).
An unreadable keep list is ignored: the nights may move the files back.

What does not fit below the SSD's data limit or the quota is cut, with
a warning; if nothing fits, move refuses (exit 1).

## Examples

```
zfs-tierd move --target hdd /tank/data/old-photos
zfs-tierd move --target ssd --yes /tank/data/project
zfs-tierd move --target hdd --dataset tank/data/archive
zfs-tierd move --target ssd --dry-run -v /tank/data/project
```

## What it changes

Only where file blocks are; contents, times and attributes stay. It runs
like `run-once` (lock, recovery, pool health, open-file checks, space
guard, output) but ignores the schedule: a move may run for days.

## Exit status

- 0: moved, or nothing to move.
- 1: a failure, no room on the SSD, another run holds the lock, or the
  answer was no.
- 2: usage error, a wrong target, a question without a terminal, or a
  start inside a container.
- 130 or 143: stopped by SIGINT or SIGTERM (1 if an error was logged
  before).

## See also

[zfs-tierd run-once](run-once.md), [zfs-tierd](README.md).
