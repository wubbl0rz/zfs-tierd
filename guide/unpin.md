# zfs-tierd unpin

<!-- BEGIN GENERATED synopsis: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Synopsis

```
zfs-tierd unpin PATH ...
```
<!-- END GENERATED synopsis -->

## Description

`unpin` ends the pins of files and directories made by
[`pin`](pin.md), and the keep entries of `move --to ssd` for the same
targets: after it, the nightly runs move the files to the HDDs by the
rules (`min_age`, the size rules, `rules.pinned`). It moves nothing now.

```
/tank/data/project/: pin removed, the nightly runs move it by the rules
  zfs-tierd move --to hdd /tank/data/project   # moves them now
```

- Give the path that was pinned: the same file or directory, also
  after `mv` or `zfs rename`; a mountpoint for a pinned filesystem.
- A path inside a pinned directory is an error naming the pin
  (`zfs-tierd unpin DIR`); a path with no entry is an error naming
  `zfs-tierd pins`. Nothing changes then.
- A pinned path that no longer exists is found by the path
  [`pins`](pins.md) shows.

`unpin` takes the mover lock: while a run is in progress it refuses
(exit 1); try again after it.

<!-- BEGIN GENERATED flags: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Flags

No flags of its own.

Global flags: `--config`, `--state-dir`, `--log-format`, `--debug`, `--lock`, `--allow-unsafe-paths`, `--version`; see [zfs-tierd](README.md).
<!-- END GENERATED flags -->

## Examples

```
zfs-tierd unpin /tank/data/project
```

## What it changes

Only the keep list (`keep.json` in the state directory). No file and
nothing in ZFS.

## Exit status

- 0: every path unpinned.
- 1: a path has no pin or keep entry or cannot be resolved, the config
  or the keep list cannot be read, the keep list cannot be written, or
  another run holds the lock; nothing changed.
- 2: usage error, a wrong path, or a start inside a container; nothing
  changed.
- 129, 130 or 143: stopped by SIGHUP, SIGINT or SIGTERM.

## See also

[zfs-tierd pin](pin.md), [zfs-tierd pins](pins.md),
[zfs-tierd move](move.md), [zfs-tierd](README.md).
