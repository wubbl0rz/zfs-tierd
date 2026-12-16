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
  without systemd), a run in progress, the schedule and its next start;
- the number of configured datasets;
- open windows, correction markers and unfinished nights, if any;
- the paths kept on the SSD by `move --to ssd`, if any (see below).

<!-- BEGIN GENERATED flags: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Flags

- `--days N`: list the runs and count the emergency runs of the last N days
- `-v, --verbose`: list every file or path
- `--short`: one line per pool
- `--json`: print one JSON document for scripts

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
- `not running`, with `systemctl enable --now zfs-tierd` below: the
  unit is installed but stopped.
- `failed`, with `journalctl -u zfs-tierd -n 50` below: the daemon
  failed; read the log before starting it again.
- `not running, no zfs-tierd.service`: the binary runs without its
  unit.
- `running (pid N)`: a daemon runs outside systemd.
- `running, config invalid since Wed 16 Dec 14:02`, with
  `zfs-tierd config edit` below: the config file is broken or missing;
  the daemon keeps the previous config (`recover-only, ...` if it had
  none). When status cannot read the config itself, it logs
  `daemon keeps the previous config` after the error.

The unit comes with the package; see [install](install.md).

## Kept on SSD

```
kept on SSD:  3 paths, until Fri 18 Dec 02:00 (first)
```

The paths [`move --to ssd`](move.md) keeps on the SSD, and the first
schedule start after the earliest of them expires (`(first)` when they
do not all expire together). Expired entries are not counted. `-v`
lists every path with its date. No size: status does not look at the paths.
A keep list that cannot be read is one warning; the nightly runs ignore
it too.

## Short

```
$ zfs-tierd status --short
tank: SSD 62%, last run ok 41G, next Thu 17 Dec 02:00
fast: SSD 97%, full, last run failed, daemon failed
```

One line per pool for MOTD, tmux or a status bar: the SSD fill in
percent of the data limit, the last run's result and moved size, and
the next schedule start. The same data and exit status as `status`, the same
lines in a pipe and on a terminal, in every `--log-format`.

Trouble shows as words on the line:

- `full`: no room left on the SSD (`SSD FULL` is `full`).
- `last run partial`, `last run failed`.
- `daemon failed`, `daemon not running` instead of the next start.
- `config invalid`: the daemon keeps a previous config.
- `open window`, `correction marker`, `unfinished night`.
- `state unreadable`: a state file cannot be read (exit status 1).

`--short` excludes `--days`, `-v` and `--json`.

## JSON

`status --json` prints the same as one JSON document on stdout, for
scripts and dashboards. Sizes are bytes, times RFC 3339 with the offset, durations seconds,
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
  "pools": [
    {
      "pool": "tank",
      "error": null,
      "has_ssd": true,
      "ssd_size_bytes": 107374182400,
      "ssd_used_bytes": 32212254720,
      "data_limit_bytes": 107374182400,
      "fill_percent": 30,
      "writes_per_day_bytes": null,
      "writes_nights_needed": 2,
      "room_bytes": null,
      "room_days": null,
      "full": false,
      "full_in_days": null,
      "full_nights_needed": 3,
      "emergency_runs": []
    }
  ],
  "emergency_days": 7,
  "last_run": {
    "kind": "night",
    "pools": ["tank"],
    "started": "2026-12-16T02:00:00+01:00",
    "ended": "2026-12-16T02:41:00+01:00",
    "duration_seconds": 2460,
    "result": "ok",
    "exit_code": 0,
    "moved_files": 1203,
    "moved_bytes": 12884901888,
    "corrected_files": 0,
    "skipped": 101,
    "warnings": 0,
    "errors": 0
  },
  "daemon": {
    "unit": true,
    "unit_state": "active",
    "status_text": "idle, next run 02:00",
    "running": false,
    "pid": null,
    "fix": null,
    "config_invalid_since": null
  },
  "run_active": false,
  "run_pid": null,
  "schedule": "02:00-06:00",
  "in_schedule": false,
  "schedule_end": null,
  "next_schedule": "2026-12-17T02:00:00+01:00",
  "datasets": 2,
  "disabled_datasets": 1,
  "open_windows": [],
  "correction_markers": [],
  "unfinished_nights": [],
  "kept_on_ssd": [],
  "days": 0,
  "runs": []
}
```

- `pools[]`: the row of each pool. `error` if its SSD cannot be read;
  `has_ssd` false without a special vdev. `fill_percent` of
  `data_limit_bytes`. The forecast (`writes_per_day_bytes`,
  `room_bytes`, `room_days`, `full_in_days`) is `null` while
  `writes_nights_needed` or `full_nights_needed` is above 0, and
  `room_days`/`full_in_days` also when nothing grows; `full` is true when
  no room is left. `emergency_runs[]`: `started`, `ended`,
  `fill_before_percent`, `fill_after_percent`, `moved_bytes`, `outcome`
  (`done`, `short`, `failed`, `stopped`, ...), of the last
  `emergency_days` days.
- `last_run` (`null` if none) and `runs[]` (with `--days N`, else `[]`):
  `kind` (`night`, `emergency`, `manual`), `pools`, `started`, `ended`,
  `duration_seconds`, `result` (see [Results](#results)), `exit_code`,
  `moved_files`, `moved_bytes`, `corrected_files`, `skipped`,
  `warnings`, `errors`.
- `daemon`: `unit` (systemd knows `zfs-tierd.service`), its
  `unit_state` (`active`, `inactive`, `failed`, ...) and `status_text`;
  `running` and `pid` from the daemon lock; `fix`: the command of the
  daemon line, if any; `config_invalid_since`: the daemon's config
  file is invalid since then (`null` if it is valid).
- `run_active`, `run_pid`: a run holds the mover lock.
- `schedule`, `in_schedule`, `schedule_end` (inside the schedule), `next_schedule`.
- `datasets`, `disabled_datasets`; `open_windows`, `correction_markers`
  (datasets), `unfinished_nights` (pools).
- `kept_on_ssd[]`: `path`, `until`: every path of the keep list, also
  without `-v`.

## Results

The history (`runs.jsonl` in the state directory) keeps the last 200
runs of `run-once` and the daemon, emergency runs included, for up to
90 days.

- `ok`: every dataset done.
- `stopped`: a signal or the end of the schedule cut it short;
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
zfs-tierd status --json | jq '.pools[].fill_percent'
```

## What it changes

Nothing.

## Exit status

- 0: shown.
- 1: the config or a state file cannot be read, or ZFS is missing,
  not loaded or too old.
- 2: usage error, or a start inside a container.

## See also

[zfs-tierd check](check.md), [zfs-tierd daemon](daemon.md),
[zfs-tierd run-once](run-once.md), [zfs-tierd](README.md).
