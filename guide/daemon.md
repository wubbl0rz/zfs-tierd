# zfs-tierd daemon

<!-- BEGIN GENERATED synopsis: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Synopsis

```
zfs-tierd daemon [FLAGS]
```
<!-- END GENERATED synopsis -->

## Description

`daemon` is the service, started by `zfs-tierd.service`; you rarely run
it by hand. At start it closes windows left open by a crash
(before Samba, NFS and the guests start), then it:

- runs the mover once a night in the schedule, like `run-once`: at its
  start, or at once when started or reloaded inside the schedule without
  a run yet. If a manual run holds the lock, it waits. Restarted after
  tonight's run finished (a package upgrade), it waits for tomorrow's
  schedule; a run the restart stopped goes on.
- reads the config again on `systemctl reload zfs-tierd` and after
  `config edit`, `config set`, `dataset add` and `dataset remove` (see
  [Config changes](#config-changes)).
- outside the schedule, checks the SSD fill every 5 minutes and starts an
  emergency run on a pool above `emergency.start_at` (see
  [config](config.md)). The check wakes no disk.
- every `--recover-interval`, closes windows of crashed manual runs.
- with `metrics.listen` set, serves Prometheus metrics (see
  [Metrics](#metrics)).

Its runs run the hooks of the config (see [config](config.md)).

`systemctl status zfs-tierd` shows what it does now (`idle, next run
02:00`); [`zfs-tierd status`](status.md) sums up the SSD fill and the
last runs. `journalctl -u zfs-tierd` shows runs, reloads, emergency runs
and every warning `check` would report. Every line of a run carries
`run=night` or `run=emergency`, so a warning alone
(`journalctl -u zfs-tierd -p warning`) still names its run. A run
starts with `run started` (an emergency run with `emergency run
started: the SSD is filling up`) and ends with its result and
totals, e.g. `run finished: ok, moved 1203 files, 42.1G in 1h12m`
with the skipped files, errors and the SSD fill before and after. An
error in the log that kept nothing from moving (`special vdev mirror-1
is DEGRADED`) leaves the result `ok`; `status` (`ok, ... 1 error`) and
the metric `zfs_tierd_problems` show it. A new time zone counts from
the next wake-up or reload.

<!-- BEGIN GENERATED flags: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Flags

- `--recover-interval DURATION`: how often to close crashed windows (default: 5m)

Global flags: `--config`, `--state-dir`, `--log-format`, `--debug`, `--lock`, `--allow-unsafe-paths`, `--version`; see [zfs-tierd](README.md).
<!-- END GENERATED flags -->

## Config changes

Change the config with `zfs-tierd config edit` (recommended) or
`config set`: the daemon reads it at once, and so after `dataset add`
and `dataset remove`. No reload is needed after these. Edited another
way (an editor, Ansible, a copy): run `systemctl reload zfs-tierd`.
The daemon does not watch the file; until the reload `status`,
`check`, `run-once` and the next night warn
`config changed since the daemon read it` with
`systemctl reload zfs-tierd` as the fix.

A new config counts from the next run; a running night goes on with the
config it started with. The log names what changed, one record per
change:

```
INFO config reloaded changes=3 schedule=02:00-06:00 time_zone="Europe/Berlin (CET, +01:00)" datasets=2
INFO config changed option=metrics.listen old="" new=127.0.0.1:9567
INFO config changed dataset=tank/data option=rules.min_age old=24h new=7d
INFO config changed dataset=tank/media change=removed
```

A broken or missing file keeps the previous config: one error,
`config reload failed: keeping the previous config`, with its fix,
logged at each reload. `systemctl status zfs-tierd` then
ends in `config invalid: previous config in use`, and
[`zfs-tierd status`](status.md) shows
`daemon:    running, config invalid since Wed 16 Dec 14:02` with
`zfs-tierd config edit` below. Once the file is fixed it logs
`config reloaded`.

## Signals

- SIGHUP (`systemctl reload zfs-tierd`): read the config at once.
- SIGTERM, SIGINT (`systemctl stop zfs-tierd`): stop the mover, close
  its window, exit 0.

## Without a valid config or datasets

With a broken or missing config, or `datasets: []` (the package
default), the daemon only closes crashed windows. Without datasets it
warns `no datasets configured: tiering is off` at its start and at
every reload. Fix the config with `zfs-tierd config edit` or run
`zfs-tierd dataset add DATASET`; the daemon starts tiering at once.

Killed for lack of memory: zfs-tierd needs about 0.3 GB RAM per million
files in the tiered datasets of all pools together (0.55 GB the first
night), `zdb` 0.6 GB plus up to 1.3 GB per million dedup'd blocks of
one pool; raise `MemoryMax=` (`systemctl edit zfs-tierd`).

## Without ZFS

Without the ZFS tools, without the kernel module or with an OpenZFS
older than 2.4.1, the daemon logs the error once, shows it in
`systemctl status` (`waiting: ZFS kernel module not loaded`) and looks
again every 2 minutes. It closes no windows and runs nothing until
then; once ZFS is there it logs `ZFS 2.4.5 found` and starts as usual.
See [install](install.md#troubleshooting).

## Metrics

With `metrics.listen` set, the daemon serves Prometheus metrics at
`http://HOST:PORT/metrics`. Only the daemon serves them, not
`run-once` or `status`. For a Prometheus on this host:

```
zfs-tierd config set metrics.listen 127.0.0.1:9567
curl -s http://127.0.0.1:9567/metrics
```

For a Prometheus on another host, set `0.0.0.0:9567` (IPv4),
`[::]:9567` (IPv6 and IPv4) or a host IP, and restrict access with a
firewall if wanted:

```
zfs-tierd config set metrics.listen 0.0.0.0:9567
```

The metrics are read-only: only `GET /metrics` (and `HEAD`), other
paths are 404, nothing can be changed. They contain pool and dataset
names and numbers.

- A scrape runs what `status` runs (`zpool status`, `zfs get`) and
  reads the state files: it wakes no disk. Scrapes within 10 s get the
  same answer.
- At most 8 connections are served at once, one request each; more
  wait. A client that sends no request within 1 s is dropped. A flood
  of connections slows the scrapes, not the runs.
- A changed `metrics.listen` applies with the config, no restart.
- An address it cannot use (taken, not up yet) is an error in the
  daemon's log, `metrics not served: retrying every 30s`, and at the
  start of each of its nightly runs; tiering goes on. `status` shows
  `metrics: ADDRESS, not served since ...`; `check` reports
  `metrics not served` as an error, `run-once` and
  `run-once --dry-run` warn.

| Metric | Labels | Value |
|---|---|---|
| `zfs_tierd_build_info` | `version` | always 1 |
| `zfs_tierd_ssd_used_bytes` | `pool` | bytes on the SSD (`SSD FILL` of `status`) |
| `zfs_tierd_ssd_limit_bytes` | `pool` | the SSD's data limit |
| `zfs_tierd_hdd_used_bytes` | `pool` | bytes on the HDDs (`HDD FILL`) |
| `zfs_tierd_hdd_size_bytes` | `pool` | size of the HDDs |
| `zfs_tierd_ssd_full_days` | `pool` | `SSD FULL`: 0 full, `+Inf` not growing, none while unknown |
| `zfs_tierd_open_windows` | `pool` | open windows; above 0 outside a run: a crash left one |
| `zfs_tierd_dataset_bytes` | `pool`, `dataset`, `tier` | `ON SSD` (`ssd`), `ON HDD` (`hdd`) |
| `zfs_tierd_dataset_placement_timestamp_seconds` | `pool`, `dataset` | start of the run they are from |
| `zfs_tierd_last_run_timestamp_seconds` | `kind` | end of the last run |
| `zfs_tierd_last_run_success` | `kind` | 1 `ok`; 0 `partial`, `failed`, `stopped` |
| `zfs_tierd_last_run_duration_seconds` | `kind` | its duration |
| `zfs_tierd_moved_files_total` | `pool`, `direction` | counter: files moved, `to_hdd` or `to_ssd` (corrections too) |
| `zfs_tierd_moved_bytes_total` | `pool`, `direction` | counter: bytes moved |
| `zfs_tierd_skipped_files` | `pool`, `reason` | files the last run skipped (`young`, `kept_on_ssd`, ...) |
| `zfs_tierd_emergency_runs_total` | `pool` | counter: emergency runs |
| `zfs_tierd_problems` | `level` | warnings (`warn`) and errors (`error`) of the last run |
| `zfs_tierd_pinned_entries` | | pins and paths kept on the SSD by `move --to ssd` |

- `kind`: `night`, `emergency`, `manual` (`run-once`) or `move`.
- A pool whose disks cannot be read has no fill metrics.
- The counters keep counting across restarts and the end of the run
  history (`metrics-totals.json` in the state directory); removing
  that file resets them.

`prometheus.yml`:

```yaml
scrape_configs:
  - job_name: zfs-tierd
    static_configs:
      - targets: ["HOST:9567"]
```

Alerts:

```yaml
groups:
  - name: zfs-tierd
    rules:
      - alert: ZfsTierdWindowOpen
        expr: zfs_tierd_open_windows > 0
        for: 15m
      - alert: ZfsTierdNoNightRun
        expr: time() - zfs_tierd_last_run_timestamp_seconds{kind="night"} > 36 * 3600
      - alert: ZfsTierdSSDFillsUp
        expr: zfs_tierd_ssd_full_days < 7
```

## Hardening

zfs-tierd drops every capability it does not need, also when run from
a shell. The unit allows IP sockets from any address for the metrics
endpoint.

- Without `CAP_SYS_PTRACE` it cannot tell whose a `zfs send` is: it
  warns and waits for every one.
- Do not add `RestrictSUIDSGID=` or a `SystemCallFilter=` without
  `openat2`: every run stops with an error.
- `status=31/SYS` in `systemctl status`: a `SystemCallFilter=` killed
  zfs-tierd before it changed anything; remove it again.

## Examples

```
systemctl enable --now zfs-tierd
systemctl reload zfs-tierd   # read the config at once
journalctl -u zfs-tierd --since today
journalctl -u zfs-tierd -p warning   # warnings and errors, with run=
```

Another config or state directory: a drop-in (`systemctl edit
zfs-tierd`, not `--full`); the standalone binary is
`/opt/zfs-tierd/zfs-tierd`:

```
[Service]
ExecStart=
ExecStart=/usr/sbin/zfs-tierd --config PATH --state-dir DIR daemon
ExecStopPost=
ExecStopPost=/usr/sbin/zfs-tierd --config PATH --state-dir DIR recover
```

## What it changes

Only what its runs change; see [run-once](run-once.md). With
`metrics.listen` set it keeps `/run/zfs-tierd-metrics.json` for
`status` and `check`.

## Exit status

- 0: stopped by SIGTERM or SIGINT.
- 1: another daemon is running, or the mover did not stop within 3
  minutes of SIGTERM (the unit's `recover` closes its window).
- 2: usage error or a start inside a container (no restart then).

## See also

[zfs-tierd run-once](run-once.md), [zfs-tierd recover](recover.md),
[zfs-tierd config](config.md), [zfs-tierd](README.md), systemctl(1).
