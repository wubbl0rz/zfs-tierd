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
- open windows, correction markers and unfinished nights, if any;
- the paths held on the SSD by `move --to ssd`, if any (see below).

<!-- BEGIN GENERATED flags: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Flags

- `--days N`: list the runs and count the emergency runs of the last N days
- `-v, --verbose`: list every file
- `--short`: one line per pool

Global flags: `--config`, `--state-dir`, `--log-format`, `--debug`, `--lock`, `--allow-unsafe-paths`, `--version`; see [zfs-tierd](README.md).
<!-- END GENERATED flags -->

## Columns

- `SSD FILL`: the fill in percent of the data limit (the special vdev
  less the share ZFS keeps for metadata).
- `WRITES/DAY`: what stays on the SSD per day between two nightly runs.
- `ROOM`: how many days of such writes fit after the last nightly run;
  under one day, emergency runs follow.
- `SSD FULL`: when the fill left after the nightly runs reaches the
  data limit at its trend (`in ~12 days`); `not growing` if it does not
  grow, `full` if no room is left.
- `EMERGENCY RUNS`: count in the last 7 days, or the last N days with
  `--days N`, with the last one and its outcome.

The samples are taken before and after every nightly run. Until there
are enough, a cell says how many nightly runs are still missing
(`after 2 nights`): `WRITES/DAY` and `ROOM` need two runs, `SSD FULL`
three runs over two days. `WRITES/DAY` is `none` if nothing stays on
the SSD between the runs; `ROOM` is then `-`. `check` and the nightly
log report the same trend.

## Daemon

- `active: idle, next run 02:00`: the status line of the running daemon.
- `not running; start it: systemctl enable --now zfs-tierd`: the unit
  is installed but stopped.
- `failed; see why: journalctl -u zfs-tierd -n 50`: the daemon failed;
  read the log before starting it again.
- `not running, no zfs-tierd.service`: the binary runs without its
  unit.
- `running (pid N)`: a daemon runs outside systemd.

The unit comes with the package; see [install](install.md).

## Held on the SSD

```
held on SSD:  3 paths, until Fri 18 Dec 02:00 (first)
```

The paths [`move --to ssd`](move.md) keeps on the SSD, and the first
window after the earliest of them expires (`(first)` when they do not
all expire together). Expired entries are not counted. `-v` lists every
path with its window. No size: status does not look at the paths.
A keep list that cannot be read is one warning; the nightly runs ignore
it too.

## Short

```
$ zfs-tierd status --short
tank: SSD 62%, last run ok 41.0 GiB, next Thu 17 Dec 02:00
fast: SSD 97%, full, last run failed, daemon failed
```

One line per pool for MOTD, tmux or a status bar: the SSD fill in
percent of the data limit, the last run's result and moved size, and
the next window. The same data and exit status as `status`, the same
lines in a pipe and on a terminal, in every `--log-format`.

Trouble shows as words on the line:

- `full`: no room left on the SSD (`SSD FULL` is `full`).
- `last run partial`, `last run failed`.
- `daemon failed`, `daemon not running` instead of the next window.
- `open window`, `correction marker`, `unfinished night`.
- `state unreadable`: a state file cannot be read (exit status 1).

`--short` excludes `--days` and `-v`: neither changes the line.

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
zfs-tierd status -v         # also list the paths moved to the SSD
zfs-tierd status --short    # for MOTD, tmux or a status bar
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
