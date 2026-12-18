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
  a run yet. If a manual run holds the lock, it waits.
- reads the config again within a minute of a change (see
  [Config changes](#config-changes)).
- outside the schedule, checks the SSD fill every 5 minutes and starts an
  emergency run on a pool above `emergency.start_at` (see
  [config](config.md)). The check wakes no disk.
- every `--recover-interval`, closes windows of crashed manual runs.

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
with the skipped files, errors and the SSD fill before and after. A new
time zone counts from the next wake-up or reload.

<!-- BEGIN GENERATED flags: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Flags

- `--recover-interval DURATION`: how often to close crashed windows (default: 5m)

Global flags: `--config`, `--state-dir`, `--log-format`, `--debug`, `--lock`, `--allow-unsafe-paths`, `--version`; see [zfs-tierd](README.md).
<!-- END GENERATED flags -->

## Config changes

The daemon looks at the config file once a minute (its time, size and
inode; it reads the file only when these change). A changed file is
loaded once it stayed the same for 5 seconds, for the next run; a
running night goes on with the config it started with. No reload is
needed after `config edit`, `config set` or `dataset add`.

A broken or missing file keeps the previous config: one error,
`config reload failed: keeping the previous config`, with its fix,
logged once per change of the file. `systemctl status zfs-tierd` then
ends in `config invalid: previous config in use`, and
[`zfs-tierd status`](status.md) shows
`daemon:    running, config invalid since Wed 16 Dec 14:02` with
`zfs-tierd config edit` below. Once the file is fixed it logs
`config reloaded`.

## Signals

- SIGHUP (`systemctl reload zfs-tierd`): read the config at once, as
  after a change of the file.
- SIGTERM, SIGINT (`systemctl stop zfs-tierd`): stop the mover, close
  its window, exit 0.

## Without a valid config or datasets

With a broken or missing config, or `datasets: []` (the package
default), the daemon only closes crashed windows. Without datasets it
warns `no datasets configured: tiering is off` at its start and at
every reload. Fix the config or run `zfs-tierd dataset add DATASET`;
the daemon starts tiering within a minute.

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

## Hardening

The unit has no network; zfs-tierd drops every capability it does not
need, also when run from a shell.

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

Only what its runs change; see [run-once](run-once.md).

## Exit status

- 0: stopped by SIGTERM or SIGINT.
- 1: another daemon is running, or the mover did not stop within 3
  minutes of SIGTERM (the unit's `recover` closes its window).
- 2: usage error or a start inside a container (no restart then).

## See also

[zfs-tierd run-once](run-once.md), [zfs-tierd recover](recover.md),
[zfs-tierd config](config.md), [zfs-tierd](README.md), systemctl(1).
