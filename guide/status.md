# zfs-tierd status

<!-- BEGIN GENERATED synopsis: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Synopsis

```
zfs-tierd status [FLAGS]
```
<!-- END GENERATED synopsis -->

## Description

`status` shows on one screen how tiering is doing. It reads the pool
layout (`zpool status`), a few properties (`zfs get`) and the state
directory; it runs no `zdb` and reads no files of the datasets.

- one row per pool: the SSD fill against its data limit, the forecast
  and the emergency runs (see below);
- the last run: kind, start, duration, result, moved files and bytes,
  skipped files, errors;
- the daemon (`systemctl` state and status line, or the daemon lock
  without systemd), a run in progress, the schedule and the next window;
- the number of configured datasets;
- open windows, correction markers and unfinished nights, if any.

<!-- BEGIN GENERATED flags: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Flags

- `--days N`: also list the runs of the last N days
- `--lock PATH`: mover lock file (default: /run/zfs-tierd.lock)

Global flags: `--config`, `--state-dir`, `--log-format`, `--debug`, `--allow-unsafe-paths`; see [zfs-tierd](README.md).
<!-- END GENERATED flags -->

## Columns

- `SSD FILL`: the fill in percent of the data limit (the special vdev
  less the share ZFS keeps for metadata).
- `WRITES/DAY`: what stays on the SSD per day between two nightly runs.
- `ROOM`: how many days of such writes fit after the last nightly run;
  under one day, emergency runs follow.
- `FULL IN`: when the fill left after the nightly runs reaches the data
  limit at its trend (3 runs over 2 days needed); `not growing` if it
  does not grow.
- `EMERGENCY RUNS`: count in the last 7 days (or `--days N`), with the
  last one and its outcome.

`-` means not enough samples yet: they are taken before and after every
nightly run. `check` and the nightly log report the same trend.

The same numbers can go to Prometheus as a node_exporter textfile:
see `metrics.textfile_dir` in [config](config.md).

## Results

The history (`runs.jsonl` in the state directory) keeps the last 200
runs of `run-once` and the daemon, emergency runs included, for up to
90 days.

- `ok`: every dataset done.
- `stopped`: a signal or the end of the schedule window cut it short;
  the next run goes on.
- `partial`: failed (exit status 1), but files were moved.
- `failed`: failed and nothing moved.

ERRORS counts the ERROR lines of the run. Every run that has read a
config with datasets is recorded, the emergency runs of one check as
one run; its after hook gets the same result and counts (see
[config](config.md)).

## Examples

```
zfs-tierd status
zfs-tierd status --days 7   # also list the runs of a week
zfs-tierd status --log-format json
```

## What it changes

Nothing.

## Exit status

- 0: shown.
- 1: the config or a state file cannot be read.
- 2: usage error, or a start inside a container.

## See also

[zfs-tierd check](check.md), [zfs-tierd daemon](daemon.md),
[zfs-tierd run-once](run-once.md), [zfs-tierd](README.md).
