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

- one row per pool: the SSD fill against its data limit, the HDD fill,
  the forecast and the emergency runs (see below); a pool whose
  datasets cannot be read gets a line of its own (see
  [Pool state](#pool-state));
- one row per dataset: its data on the SSD and on the HDDs after the
  last run (see [Data per dataset](#data-per-dataset));
- the last run: kind, start, duration, result, moved files and bytes,
  skipped files, errors;
- the warnings and errors of the last run, if any (see
  [Problems](#problems));
- the daemon (`systemctl` state and status line, or the daemon lock
  without systemd), a run in progress, the schedule and its next start;
- open windows, correction markers and unfinished nights, if any;
- the paths pinned by `pin` and kept on the SSD by `move --to ssd`, if
  any (see below).

<!-- BEGIN GENERATED flags: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Flags

- `--days N`: list the runs and count the emergency runs of the last N days
- `-v, --verbose`: list every file or path
- `--short`: one line per pool
- `--json`: print one JSON document for scripts

Global flags: `--config`, `--state-dir`, `--log-format`, `--debug`, `--lock`, `--allow-unsafe-paths`, `--version`; see [zfs-tierd](README.md).
<!-- END GENERATED flags -->

## Columns

```
POOL      SSD FILL            HDD FILL             WRITES/DAY  ROOM  SSD FULL  EMERGENCY RUNS (7D)
tiertest  101M of 2.91G (3%)  800M of 7.75G (10%)           -     -         -  none
forecast:  WRITES/DAY and ROOM from Fri 18 Dec 02:00, SSD FULL from Sat 19 Dec 02:00
```

- `SSD FILL`: used of the data limit (the special vdev less the share
  ZFS keeps for metadata), in percent of it.
- `HDD FILL`: used of the size of the normal vdevs, without raidz
  parity.
- `WRITES/DAY`: what stays on the SSD per day between two nightly runs.
- `ROOM`: how many days of such writes fit after the last nightly run;
  under one day, emergency runs follow.
- `SSD FULL`: when the fill left after the nightly runs reaches the
  data limit at its trend (`in ~12 days`); `not growing` if it does not
  grow, `full` if no room is left.
- `EMERGENCY RUNS`: count in the last 7 days, or the last N days with
  `--days N`, with the last one and its outcome.

The samples are taken before and after every nightly run. Until there
are enough, a cell is `-`: `WRITES/DAY` and `ROOM` need two runs,
`SSD FULL` three runs over two days. The `forecast` line below the
table names the nightly run after which each column is known; without
a running daemon it says `needs nightly runs`. It goes away once every
value is known. `WRITES/DAY` is `none` if nothing stays on the SSD
between the runs; `ROOM` is then `-`. `check` and the nightly log
report the same trend.

## Pool state

```
pool:      tank is SUSPENDED: its windows are closed once it is back
  zpool status -v tank
```

A pool that is SUSPENDED, FAULTED or UNAVAIL: `zfs get` cannot read
its datasets, so its open windows and correction markers are unknown.
The words are those of `recover` and the runs; the fix is `check`'s.
Status takes the state from `zpool status`, which answers at once also
for a suspended pool, and asks nothing else of it. Exit status 1, as
with `recover`. Once the pool is back, `recover` or the next run closes
its windows. A DEGRADED pool is readable: no line here, `check` and the
runs report it.

## Data per dataset

```
DATASET            ON SSD    ON HDD
tiertest/data         95M      800M
tiertest/archive  disabled  disabled
```

Where the data of each dataset is, in config order: what the last run
that planned it found, less what it moved. Status runs no `zdb`, so
these are the numbers of that run, not of now. `-`: no run has planned
the dataset yet; `disabled`: the dataset is disabled in the config.
`-v` adds the run's start (`STARTED`).

## Problems

```
problems:  1 error, 2 warnings, run of Thu 17 Dec 02:00
  zfs-tierd status -v
```

The warnings and errors the last run logged: the nightly run, an
emergency run or a `run-once` that ran, whichever came last. A run
without warnings or errors shows no line.

A dry run (`run-once --dry-run`) keeps its problems apart: they show
(`dry run of …`) only while no real run has recorded any, and never
replace those of a real run. A `run-once` without `--now` outside the
schedule with nothing to correct is no run: no hooks, no history, the
problems stay.

- One problem: the line shows its message; below it the problem's own
  fixes, each on its own line, or `zfs-tierd status -v` if it has none.
- Several: the counts, with `zfs-tierd status -v` below.
- `-v` lists every message with its error, each with its fixes below it.

The log of the run has the details: `journalctl -u zfs-tierd` for the
daemon.

## Daemon

- `active: idle, next run 02:00`: the status line of the running daemon.
- `not running`, with `systemctl enable --now zfs-tierd` below: the
  unit is installed but stopped.
- `failed`, with `journalctl -u zfs-tierd -n 50` below: the daemon
  failed; read the log before starting it again.
- `not running, no zfs-tierd.service`: the binary runs without its
  unit.
- `running (pid N)`: a daemon runs outside systemd.
- `running, config changed since read`, with
  `systemctl reload zfs-tierd` below: the config file was edited
  without `config edit` or `config set`; the daemon still uses the
  version it read (see [daemon](daemon.md#config-changes)).
- `running, config invalid since Wed 16 Dec 14:02`, with
  `zfs-tierd config edit` below: the config file is broken or missing;
  the daemon keeps the previous config (`recover-only, ...` if it had
  none). When status cannot read the config itself, it logs
  `daemon keeps the previous config` after the error.

The unit comes with the package; see [install](install.md).

With `metrics.listen` set, `metrics:` shows where the daemon serves
them, `http://127.0.0.1:9567/metrics`, or `127.0.0.1:9567, not
served since Thu 18 Dec 09:12` while the daemon cannot listen there
(`check` names the error). See [daemon](daemon.md#metrics).

## Kept on SSD

```
pinned on SSD:  2 paths
kept on SSD:    3 paths, until Fri 18 Dec 02:00 (first)
```

`pinned on SSD`: the pins of [`pin`](pin.md); they never expire. `-v`
lists them. [`pins`](pins.md) shows both lists with where their files
are.

The paths [`move --to ssd`](move.md) keeps on the SSD, and the first
schedule start after the earliest of them expires (`(first)` when they
do not all expire together). Expired entries are not counted, nor
entries whose filesystem is destroyed or no longer in a configured
tree; after a `zfs rename` the path has the new name. `-v`
lists every path with its date. No size: status does not look at the paths.
A keep list that cannot be read is one warning; the nightly runs ignore
it too.

## Short

```
$ zfs-tierd status --short
tank: SSD 62%, HDDs 41%, last run ok 41G, next Thu 17 Dec 02:00
fast: SSD 97%, full, HDDs 80%, last run failed, 1 error, daemon failed
slow: SSD 40%, pool SUSPENDED, HDDs 20%, last run ok 2G, next Thu 17 Dec 02:00
```

One line per pool for MOTD, tmux or a status bar: the SSD fill in
percent of the data limit, the HDD fill, the last run's result and
moved size with its warnings and errors, and the next schedule start. The same data and exit status as `status`, the same
lines in a pipe and on a terminal, in every `--log-format`.

Trouble shows as words on the line:

- `pool SUSPENDED` (or `FAULTED`, `UNAVAIL`): see
  [Pool state](#pool-state) (exit status 1).
- `full`: no room left on the SSD (`SSD FULL` is `full`).
- `last run partial`, `last run failed`.
- `dry run: 1 error`: the counts come from a dry run, no real run
  recorded any.
- `daemon failed`, `daemon not running` instead of the next start.
- `config changed`: the daemon has not read the config file yet.
- `config invalid`: the daemon keeps a previous config.
- `metrics not served`: the daemon cannot listen on `metrics.listen`
  (`check` names the error).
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
      "state": "ONLINE",
      "problem": null,
      "fixes": [],
      "has_ssd": true,
      "ssd_size_bytes": 107374182400,
      "ssd_used_bytes": 32212254720,
      "data_limit_bytes": 107374182400,
      "fill_percent": 30,
      "hdd_size_bytes": 1073741824000,
      "hdd_used_bytes": 214748364800,
      "hdd_fill_percent": 20,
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
    "to_ssd_files": 0,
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
    "config_invalid_since": null,
    "config_changed": false
  },
  "metrics": {
    "listen": "127.0.0.1:9567",
    "url": "http://127.0.0.1:9567/metrics",
    "served": false,
    "error": null,
    "not_served_since": null
  },
  "run_active": false,
  "run_pid": null,
  "schedule": "02:00-06:00",
  "in_schedule": false,
  "schedule_end": null,
  "next_schedule": "2026-12-17T02:00:00+01:00",
  "datasets": 2,
  "disabled_datasets": 1,
  "placement": [
    {
      "dataset": "tank/data",
      "enabled": true,
      "ssd_bytes": 99614720,
      "hdd_bytes": 838860800,
      "run_started": "2026-12-16T02:00:00+01:00"
    },
    {
      "dataset": "tank/old",
      "enabled": false,
      "ssd_bytes": null,
      "hdd_bytes": null,
      "run_started": null
    }
  ],
  "problems": {
    "kind": "night",
    "started": "2026-12-16T02:00:00+01:00",
    "warnings": 1,
    "errors": 0,
    "messages": [
      {
        "level": "warn",
        "message": "tank/data: pool skipped tonight",
        "error": "pool is resilvering",
        "fixes": []
      }
    ]
  },
  "open_windows": [],
  "correction_markers": [],
  "unfinished_nights": [],
  "kept_on_ssd": [],
  "pinned_on_ssd": [],
  "days": 0,
  "runs": []
}
```

- `pools[]`: the row of each pool. `error` if its SSD cannot be read;
  `state` from `zpool status` (`null` if unknown); `problem` names a
  pool whose datasets cannot be read (see [Pool state](#pool-state),
  `null` otherwise) with its `fixes` (`[]` if none);
  `has_ssd` false without a special vdev. `fill_percent` of
  `data_limit_bytes`; `hdd_fill_percent` of `hdd_size_bytes` (`null`
  without normal vdevs). The forecast (`writes_per_day_bytes`,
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
  `moved_files`, `moved_bytes`, `to_ssd_files`, `skipped`,
  `warnings`, `errors`.
- `daemon`: `unit` (systemd knows `zfs-tierd.service`), its
  `unit_state` (`active`, `inactive`, `failed`, ...) and `status_text`;
  `running` and `pid` from the daemon lock; `fix`: the command of the
  daemon line, if any; `config_invalid_since`: the daemon's config
  file is invalid since then (`null` if it is valid); `config_changed`:
  the file changed since the daemon read it.
- `metrics` (`null` if `metrics.listen` is not set): `listen`, `url`;
  `served`: the daemon runs and listens there; `error` and
  `not_served_since` while it cannot (`null` otherwise).
- `run_active`, `run_pid`: a run holds the mover lock.
- `schedule`, `in_schedule`, `schedule_end` (inside the schedule), `next_schedule`.
- `datasets`, `disabled_datasets`; `open_windows`, `correction_markers`
  (datasets), `unfinished_nights` (pools).
- `placement[]`: every dataset in config order with `enabled`,
  `ssd_bytes` and `hdd_bytes` after the last run that planned it, and
  that run's `run_started`; all three `null` if no run did or the
  dataset is disabled.
- `problems` (`null` if none recorded): the last run's `kind` (`night`,
  `emergency`, `manual`; `dry-run` only while no real run recorded
  any), `started`, the counts `warnings` and `errors`, and
  `messages[]` with `level` (`warn`, `error`), `message`, its `error`
  and `fixes` (every fix line in order, `[]` if none), the first 20,
  each once. Counts of 0 mean the run had none.
- `kept_on_ssd[]`: `path`, `until`: every timed path of the keep list,
  also without `-v`; `pinned_on_ssd[]`: `path`: every pin.

## Results

The history (`runs.jsonl` in the state directory) keeps the last 200
runs of `run-once` and the daemon, emergency runs included, for up to
90 days. `--days N` lists those of the last N days in a table:
`STARTED`, `KIND` (with the pools), `FILES` and `SIZE` moved,
`SKIPPED`, `ERRORS` and the result as `STATUS`.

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
zfs-tierd status -v         # also list the problems and paths kept on SSD
zfs-tierd status --short    # for MOTD, tmux or a status bar
zfs-tierd status --log-format json
zfs-tierd status --json | jq '.pools[].fill_percent'
```

## What it changes

Nothing.

## Exit status

- 0: shown.
- 1: the config or a state file cannot be read, a pool's datasets
  cannot be read (SUSPENDED …), or ZFS is missing, not loaded or too
  old.
- 2: usage error, or a start inside a container.
- 129, 130 or 143: stopped by SIGHUP, SIGINT or SIGTERM.

## See also

[zfs-tierd check](check.md), [zfs-tierd daemon](daemon.md),
[zfs-tierd run-once](run-once.md), [zfs-tierd](README.md).
