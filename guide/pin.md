# zfs-tierd pin

<!-- BEGIN GENERATED synopsis: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Synopsis

```
zfs-tierd pin [FLAGS] PATH ...
```
<!-- END GENERATED synopsis -->

## Description

`pin` moves files and directories to the SSD now and keeps them there
for good: for a database, a project you work on every day, the images
of a busy VM. It is [`move --to ssd`](move.md) without an end date.

- A path must lie in an enabled, configured tree. Symlinks and other
  mounts are never crossed (an error names them).
- A mountpoint pins its whole filesystem, with the tree members below
  it.
- A directory covers files moved into it later; a file or directory
  is followed through `mv` and `zfs rename`.

For patterns (`*.iso`, every `cache/` directory) use `rules.pinned`
instead (see [config](config.md#pinned-patterns)).

<!-- BEGIN GENERATED flags: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Flags

- `--yes`: do not ask
- `--dry-run`: show what would move, change nothing in ZFS
- `-v, --verbose`: list every file or path

Global flags: `--config`, `--state-dir`, `--log-format`, `--debug`, `--lock`, `--allow-unsafe-paths`, `--version`; see [zfs-tierd](README.md).
<!-- END GENERATED flags -->

## Overview and question

Like [move](move.md#overview-and-question): an overview per target, then
`Move 3 files (1.20G) to the SSD and pin them? [y/N]`.

- `--yes`: do not ask. Without a terminal it is required (exit 2).
- `--dry-run`: the overview only; with `-v` also the files. It
  excludes `--yes`. A dataset another run is moving right now is an
  error, as in [move](move.md#overview-and-question).

The question holds no lock; after `y` pin takes the lock and plans
again. Log lines carry `run=move`.

## The pin

Each target becomes one entry of the keep list (`keep.json` in the
state directory), marked as a pin: it never expires, whatever
`min_age` says. The nightly runs skip its files (`pinned on SSD`)
until [`unpin`](unpin.md) removes it. A target already on the SSD is
pinned all the same.

- A pin replaces a keep entry of `move --to ssd` for the same target.
  A later `move --to ssd` of a pinned target keeps the pin.
- `move --to hdd` of a pinned path, a path inside a pin or one
  holding a pin is an error naming the pin: [`unpin`](unpin.md) it
  first.
- The nightly runs remove a pin whose file or directory is gone
  (deleted, or its filesystem destroyed): `pinned path gone: pin
  removed` at INFO.
- A pinned file saved as a new file (many editors, `rsync` without
  `--inplace`) keeps its pin: the next night moves the pin to the new
  file at the same path (`pinned file replaced: pin moved to the new
  file`, INFO) and plans the new file as pinned, so it stays on the
  SSD and the correction run brings back what it has on the HDDs.
  `run-once --dry-run` and `explain` show it pinned already. A
  directory pin follows its directory, not its path: a directory
  replaced by a new one loses its pin.
- Writes into a pinned directory go to the SSD as usual. Writes made
  during a window of the night land on the HDDs; the correction run at
  the end of the night brings them back, like those of `rules.pinned`.
  So does it with files moved into a pinned directory from the HDDs.
  Once the SSD reaches its data limit the correction run stops
  (`SSD reached its data limit: correction run stopped`); the rest
  waits for a later night.

[`pins`](pins.md) lists the pins and where their files are.

What does not fit below the SSD's data limit is cut as with `move`; a
target whose files were all cut gets no pin. A keep list that cannot
be written after the move is an error (exit 1): the files are on the
SSD, but the next night may move them back; the fix line repeats the
pin.

## Examples

```
zfs-tierd pin /tank/data/project
zfs-tierd pin --yes /tank/data/db /tank/vm/images
zfs-tierd pin --dry-run -v /tank/data/project
```

## What it changes

Where file blocks are (contents, times and attributes stay) and the
keep list. It runs like `move` (lock, recovery, pool health, open-file
checks, space guard) and ignores the schedule.

## Exit status

- 0: pinned, also when nothing had to move.
- 1: a failure, no room on the SSD, the keep list cannot be written,
  another run holds the lock (also a dry run that meets its window),
  or the answer was no.
- 2: usage error, a wrong target, a question without a terminal, or a
  start inside a container.
- 129, 130 or 143: stopped by SIGHUP, SIGINT or SIGTERM.

## See also

[zfs-tierd unpin](unpin.md), [zfs-tierd pins](pins.md),
[zfs-tierd move](move.md), [zfs-tierd](README.md).
