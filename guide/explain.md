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
  [run-once](run-once.md): `young` (with when it was created or
  modified, whichever is newer), `pinned`,
  `kept on SSD` (moved there by `move --to ssd`), `pinned on SSD`
  (by [pin](pin.md), never moves), `open`,
  `in metadata`, `small`, `large`, ...
- `moves`: when a young or kept file will move: the first schedule
  start after its `min_age` (counted from the newest of creation and
  modification time) or its keep entry.
- `age`: only when its creation or modification time lies more than
  5 minutes in the future (a wrong clock, `touch -d`): it counts as old
  at once, `modified Tue 1 Jan 2030 00:00, in the future: treated as old`.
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
| `disabled in the config` | `zfs-tierd config set DATASET enabled yes` |
| `locked`, `not mounted` | `zfs mount -l DATASET`, `zfs mount DATASET` |
| what `dataset add` says, e.g. `part of the tree of X` | its fix, one command per line |
| `not on ZFS` | - |
| a skipped tree member | as the skip says |

A path the mover cannot look at now says `not now`: a run moves its
files (with the window journal), or its pool is skipped tonight (fix
`zfs-tierd check`).

For a directory (or a mountpoint: its dataset tree from there) it sums
up the files: bytes on the SSD and the HDDs, what the next run moves,
and one line per reason files stay:

```
  young        101 files, 505M, first move Thu 17 Dec 02:00
  kept on SSD  3 files, 1.20G, until Fri 18 Dec 02:00
  pinned       12 files, 3.10G, never moves
  in metadata  2 files, never moves
```

`-v` lists every file with its reason.

<!-- BEGIN GENERATED flags: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Flags

- `-v, --verbose`: list every file or path
- `--json`: print one JSON document for scripts

Global flags: `--config`, `--state-dir`, `--log-format`, `--debug`, `--lock`, `--allow-unsafe-paths`, `--version`; see [zfs-tierd](README.md).
<!-- END GENERATED flags -->

## JSON

`explain --json` prints the answer for all paths as one JSON document
on stdout, for scripts. Sizes are bytes, times RFC 3339 with the offset, durations seconds,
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
  "paths": [
    {
      "path": "/tank/data/db/main.sqlite",
      "kind": "file",
      "dataset": "tank/data",
      "member": "tank/data",
      "size_bytes": 8388608,
      "ssd_bytes": 8388608,
      "hdd_bytes": 0,
      "removed_vdev_bytes": 0,
      "changed": "2026-12-16T17:20:00+01:00",
      "age": "2026-12-16T17:20:00+01:00",
      "age_from": "modified",
      "age_future": false,
      "action": "skip",
      "reason": "younger_than_min_age",
      "move_bytes": 0,
      "partial": false,
      "next_run": false,
      "moves_at": "2026-12-18T02:00:00+01:00",
      "pinned": null,
      "kept_path": null,
      "kept_until": null,
      "shared_bytes": 0,
      "shared_reason": null,
      "shared_with": null,
      "to_ssd_bytes": 0,
      "new_writes": "ssd",
      "new_writes_reason": null
    },
    {
      "path": "/etc/passwd",
      "kind": "never_moved",
      "reason": "not_on_zfs",
      "detail": "not on ZFS (ext4 at /)",
      "dataset": null,
      "fix": null
    }
  ]
}
```

`paths[]` has one entry per PATH, in order; `kind` says which fields
follow:

- `file`: `action` (`move`, `skip`, `none`) and `reason` (the keys of
  [run-once](run-once.md#dry-run)); `moves_at` (`null`: not by itself),
  `next_run` (the next run moves it), `changed` (its ctime), `age`
  (what `min_age` counts from) and `age_from` (`created`, `modified`,
  or `changed` where the creation time is unknown), `age_future`
  (`age` lies in the future: the file counts as old),
  `move_bytes`, `partial`, `pinned` (the pattern), `kept_path` and
  `kept_until` (keep list; `kept_until` is `null` for a pin, `reason`
  `pinned_on_ssd`), `shared_bytes`, `shared_reason`,
  `shared_with`, `to_ssd_bytes`. `new_writes`: `ssd` or `hdd`,
  `new_writes_reason`: `above_special_small_blocks` or `ssd_full`.
- `directory` (also a mountpoint): `files`, `size_bytes`, `ssd_bytes`,
  `hdd_bytes`, `removed_vdev_bytes`, `move_files`, `move_bytes`,
  `next_run` (the next schedule start), `to_ssd_files`,
  `to_ssd_bytes`, `filesystems`, `new_writes`,
  `new_writes_reason`; `stays[]`: `reason`, `files`, `ssd_bytes`,
  `first_moves_at`, `last_moves_at`; `file_list[]` only with `-v`:
  `path`, `ssd_bytes`, `hdd_bytes`, `action`, `reason`, `moves_at`.
- `never_moved`: `reason` is `not_configured`, `disabled`, `locked`,
  `not_mounted`, `not_addable` (what `dataset add` says), `not_on_zfs`,
  `not_in_tree`, `member_skipped` or `dataset_skipped`; `detail` the
  words above, `dataset`, `fix` (several commands joined by ` && `).
- `not_now`: the same fields; `reason` is `pool_skipped` or
  `run_in_progress`.
- `error`: the path cannot be explained; the log says why (exit 1).

## Cost

A file with one link is fast: zdb reads only that file. A directory, or
a file with hard links, needs the scan of its filesystem and the zdb
read of the whole pool, like a night (a progress line shows it).

`explain` takes no lock; it may run beside the daemon. While a run moves files of the dataset, it
says so: explain again afterwards.

## Examples

```
zfs-tierd explain /tank/data/db/main.sqlite
zfs-tierd explain -v /tank/data/photos   # every file with its reason
zfs-tierd explain --json /tank/data/a /tank/data/b | jq '.paths[].action'
```

## What it changes

Nothing; it runs `zpool sync` on the pool.

## Exit status

- 0: every path explained, also a path the mover never looks at.
- 1: a dataset could not be planned, or a path cannot be explained: it
  does not exist or leads through a symlink.
- 2: usage error, or a start inside a container.
- 129, 130 or 143: stopped by SIGHUP, SIGINT or SIGTERM.

## See also

[zfs-tierd move](move.md), [zfs-tierd run-once](run-once.md),
[zfs-tierd](README.md).
