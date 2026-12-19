# zfs-tierd pins

<!-- BEGIN GENERATED synopsis: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Synopsis

```
zfs-tierd pins [FLAGS]
```
<!-- END GENERATED synopsis -->

## Description

`pins` lists what stays on the SSD by your hand: the pins of
[`pin`](pin.md) and the paths kept by [`move --to ssd`](move.md) until
their date, and below them the `rules.pinned` patterns of each dataset.

```
TARGET               UNTIL             FILES  ON SSD  ON HDD  STATUS
/tank/data/db/       pinned               12   3.10G      0B  all on SSD
/tank/vm/images      pinned                1     20G      4G  partly, 83% on SSD
/tank/data/old.iso   not found             -       -       -  not found
/tank/data/project/  Fri 18 Dec 02:00    310   1.20G      0B  all on SSD

placement as of the last run; now: zfs-tierd explain PATH

rules.pinned
DATASET    PINNED
tank/data  *.iso cache/
```

- `UNTIL`: `pinned`, or the first schedule start after a keep entry
  expires.
- `FILES`, `ON SSD`, `ON HDD`: the files of the target when the last
  run planned its dataset (or the pin or move made it). `-` if no run
  did yet.
- `STATUS`: `all on SSD`, `partly` with the share on the SSD (the
  correction run of the next night brings the rest of a pin back),
  `not yet` (nothing on the SSD), `not found` (the path shows another file or
  none: deleted, renamed or replaced since the last run; the next night
  finds a renamed one, moves the pin of a replaced file to the new one
  and removes a deleted one), `not checked yet`.

It reads the config, the keep list (`keep.json` in the state
directory), the names and mountpoints of the filesystems of the pools
with entries (`zfs get`) and the inode of each path (`statx`). It runs
no `zdb` and reads no file: for where the blocks are now, use
[explain](explain.md).

<!-- BEGIN GENERATED flags: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Flags

- `--json`: print one JSON document for scripts

Global flags: `--config`, `--state-dir`, `--log-format`, `--debug`, `--lock`, `--allow-unsafe-paths`, `--version`; see [zfs-tierd](README.md).
<!-- END GENERATED flags -->

## JSON

`pins --json` prints the list as one JSON document on stdout, for
scripts. Sizes are bytes, times RFC 3339 with the offset; a value that
is not known is `null`, an empty list `[]`. The document is one line;
shown indented here. Logs (warnings and errors only) go to stderr.
`version` is 1; it changes only when a field is renamed, removed or
changes its meaning.

```json
{
  "version": 1,
  "time": "2026-12-16T21:04:00+01:00",
  "entries": [
    {
      "path": "/tank/data/db",
      "dataset": "tank/data",
      "member": "tank/data",
      "kind": "pin",
      "is_dir": true,
      "whole": false,
      "until": null,
      "moves_at": null,
      "status": "on_ssd",
      "checked": "2026-12-16T02:00:12+01:00",
      "files": 12,
      "ssd_bytes": 3328599654,
      "hdd_bytes": 0
    }
  ],
  "patterns": [
    {"dataset": "tank/data", "pinned": ["*.iso", "cache/"]}
  ]
}
```

- `entries[]`: pins first, then the keep entries by `moves_at`.
  `kind`: `pin` or `kept`; `until` (`null` for a pin) is when a keep
  entry expires, `moves_at` the first schedule start after it. `path`
  and `member` as they are now (after `zfs rename`); `whole`: a whole
  filesystem. `status`: `on_ssd`, `partly`, `not_yet`, `not_found`,
  `unknown`. `checked`, `files`, `ssd_bytes`, `hdd_bytes`: where the
  files were at the last run, all `null` if unknown or `not_found`.
- `patterns[]`: the datasets with `rules.pinned` patterns.

## Examples

```
zfs-tierd pins
zfs-tierd pins --json
```

## What it changes

Nothing.

## Exit status

- 0: listed.
- 1: the config or the keep list cannot be read.
- 2: usage error, or a start inside a container.
- 129, 130 or 143: stopped by SIGHUP, SIGINT or SIGTERM.

## See also

[zfs-tierd pin](pin.md), [zfs-tierd unpin](unpin.md),
[zfs-tierd explain](explain.md), [zfs-tierd](README.md).
