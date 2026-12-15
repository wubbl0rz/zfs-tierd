# zfs-tierd move

<!-- BEGIN GENERATED synopsis: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Synopsis

```
zfs-tierd move --target ssd|hdd [FLAGS] PATH ...
zfs-tierd move --target ssd|hdd [FLAGS] --dataset DATASET
```
<!-- END GENERATED synopsis -->

## Description

`move` moves files and directories (everything below them) to the HDDs
or to the SSD now, whatever the schedule and `min_age` say. Use it to
free the SSD of a large finished project, or to bring a directory you
will work on back to the SSD.

A path must lie in a filesystem of an enabled, configured tree. Symlinks
are never followed and other mounts never crossed: such a path is an
error that names the symlink or the mount. The mountpoint of a
filesystem is moved only with `--dataset` (a whole filesystem only on
purpose). `--dataset` takes a configured dataset (its whole tree) or a
member of a tree (that member and the members below it).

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

`move` always shows an overview first: per target the files, the bytes
on the SSD and on the HDDs, what moves, what is already there, open,
pinned and young files, and an estimate of the time (at an assumed
100 MiB/s, with the pauses of `batch.max_open_ratio`). OTHER counts the
files skipped for other reasons, also files so small that ZFS keeps
their data in the metadata on the SSD: no rewrite can move it (to the
SSD they count as already there). Then it asks
`Start? [y/N]`; only `y` or `yes` starts.

- `--yes`: do not ask, start at once (for scripts).
- `--dry-run`: show the overview only, move nothing; with `-v` also the
  files.
- Without a terminal on stdin and without `--yes`, move refuses before
  it reads anything (exit 2) and names `--yes`.

The question is asked without holding the mover lock, so a forgotten
prompt does not keep the daemon from its night. After `y` move takes the
lock, closes crashed windows and plans again; it moves what the new plan
finds.

## To the HDDs

`--target hdd` moves the files like a night: in tiering windows of at
most `batch.max_seconds`, with pauses between them. During a window
other writes to the dataset go to the HDDs too; the correction run
afterwards brings them back. Pinned files are skipped (the correction
run would bring them back); young files move: `move` ignores `min_age`,
the size rules and the keep list. YOUNG counts only young files with
something to move. A `move --target hdd`
removes the target from the keep list.

## To the SSD

`--target ssd` rewrites the files under the dataset's own
`special_small_blocks`, without a window. They then stay on the SSD for
the dataset's `min_age`: a keep list in the state directory
(`keep.json`) holds one entry per target, and the nightly runs skip what
it covers. A directory covers everything below it, also files moved into
it later; a file moved out of it loses the protection. With `min_age: 0`
there is no entry, and the next night moves the files back (move warns).

The files must fit on the special vdev below its data limit (and below
the quota of the filesystem): what does not fit is cut, with a warning
that names the numbers. If nothing fits, move refuses (exit 1).

## Examples

```
zfs-tierd move --target hdd /tank/data/old-photos
zfs-tierd move --target ssd --yes /tank/data/project
zfs-tierd move --target hdd --dataset tank/data/archive
zfs-tierd move --target ssd --dry-run -v /tank/data/project
```

## What it changes

Only the location of file blocks; contents, times and attributes stay.
It uses the machinery of a night: the mover lock (it refuses while the
daemon's run, `run-once` or another `move` holds it), recovery of open
windows, the pool health check, the open-file checks and the space
guard. It ignores the schedule (a move may run for days), `min_age`, the
size rules and the keep list. Output and log are those of `run-once`.

## Exit status

- 0: moved, or nothing to move.
- 1: a failure, no room on the SSD, the lock is held by another run, or
  the question was answered with no.
- 2: usage error, a wrong target (an error names it), a question
  without a terminal (pass `--yes`), or a start inside a container.
- 130 or 143: stopped by SIGINT or SIGTERM, unless an error was logged
  before (then 1).

## See also

[zfs-tierd run-once](run-once.md), [zfs-tierd dry-run](dry-run.md),
[zfs-tierd](README.md).
