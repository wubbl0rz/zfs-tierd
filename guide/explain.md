# zfs-tierd explain

<!-- BEGIN GENERATED synopsis: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Synopsis

```
zfs-tierd explain [FLAGS] PATH ...
```
<!-- END GENERATED synopsis -->

## Description

`explain` says why a file is on the SSD or the HDDs. It plans like a
night, with the same rules and the same code, so its answer is what the
next run does.

For a file it shows:

- `where`: its bytes on the SSD and the HDDs.
- `next run`: what the next run does with it: moves it, or why it stays
  on the SSD, with the word of the `skipped:` line of
  [run-once](run-once.md): `young` (with its ctime), `pinned`,
  `held on SSD` (the keep list of `move --to ssd`), `open`,
  `in metadata`, `small`, `large`, ...
- `moves`: when a young or held file will move: the first schedule
  window after its `min_age` (counted from its ctime) or its keep entry.
- `dataset`: the configured dataset and the tree member that holds it.
- `new writes`: where writes to it go: `SSD`; the HDDs when its blocks
  are larger than `special_small_blocks`
  (`HDDs: block size 4M > special_small_blocks 1M`) or when the SSD
  reached its data limit (`HDDs: SSD full`).

A path the mover never looks at says why, with its dataset and the one
fix where there is one:

| Why | Fix |
|---|---|
| `not configured` | `zfs-tierd dataset add DATASET` |
| `disabled in the config` | `zfs-tierd config set DATASET enabled true` |
| `locked`, `not mounted` | `zfs mount -l DATASET`, `zfs mount DATASET` |
| what `dataset add` says, e.g. `part of the tree of X` | its fix |
| `not on ZFS` | - |
| a skipped tree member or pool | as the skip says |

For a directory (or a mountpoint: its dataset tree from there) it sums
up the files: bytes on the SSD and the HDDs, what the next run moves,
and one line per reason files stay:

```
  young        101 files, 505.0 MiB, first move Thu 17 Dec 02:00
  held on SSD  3 files, 1.2 GiB, until Fri 18 Dec 02:00
  pinned       12 files, 3.1 GiB, never move
  in metadata  2 files, never move
```

`-v` lists every file with its verdict.

<!-- BEGIN GENERATED flags: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Flags

- `-v, --verbose`: list every file

Global flags: `--config`, `--state-dir`, `--log-format`, `--debug`, `--lock`, `--allow-unsafe-paths`, `--version`; see [zfs-tierd](README.md).
<!-- END GENERATED flags -->

## Cost

A file with one link is fast: zdb reads only that file. A directory, or
a file with hard links, needs the scan of its filesystem and the zdb
read of the whole pool, like a night (a progress line shows it).

`explain` takes no lock and changes nothing (a `zpool sync` aside); it
may run beside the daemon. While a run moves files of the dataset, it
says so: explain again afterwards.

## Examples

```
zfs-tierd explain /tank/data/db/main.sqlite
zfs-tierd explain -v /tank/data/photos   # every file with its reason
```

## What it changes

Nothing.

## Exit status

- 0: every path explained, also a path the mover never looks at.
- 1: a dataset could not be planned, or a path cannot be explained: it
  does not exist or leads through a symlink.
- 2: usage error, or a start inside a container.

## See also

[zfs-tierd move](move.md), [zfs-tierd run-once](run-once.md),
[zfs-tierd](README.md).
