# zfs-tierd daemon

<!-- BEGIN GENERATED synopsis: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Synopsis

```
zfs-tierd daemon [FLAGS]
```
<!-- END GENERATED synopsis -->

## Description

`daemon` is the service, started by `zfs-tierd.service`; you rarely run
it by hand. At start it closes tiering windows left open by a crash
(before Samba, NFS and the guests start), then it:

- runs the mover once per schedule window, like `run-once`: at its
  start, or at once when started or reloaded inside a window without a
  run yet. If a manual run holds the lock, it waits.
- outside the window, checks the SSD fill every 5 minutes and starts an
  emergency run on a pool above `emergency.start_at` (see
  [config](config.md)). The check wakes no disk.
- every `--recover-interval`, closes windows of crashed manual runs.

Its runs run the hooks of the config (see [config](config.md)).

`systemctl status zfs-tierd` shows what it does now (`idle, next run
02:00`); [`zfs-tierd status`](status.md) sums up the SSD fill and the
last runs. `journalctl -u zfs-tierd` shows runs, reloads, emergency runs
and every warning `check` would report. A run ends with its result and
totals, e.g. `run finished: ok, moved 1203 files, 42.1 GiB in 1h12m`
with the skipped files, errors and the SSD fill before and after. A new
time zone counts from the next wake-up or reload.

<!-- BEGIN GENERATED flags: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Flags

- `--lock PATH`: mover lock file (default: /run/zfs-tierd.lock)
- `--recover-interval DURATION`: how often to close crashed windows (default: 5m)

Global flags: `--config`, `--state-dir`, `--log-format`, `--debug`, `--allow-unsafe-paths`; see [zfs-tierd](README.md).
<!-- END GENERATED flags -->

`--lock` must be the same for every zfs-tierd on the host: a mover with
another lock file looks like a crash to recovery.

## Signals

- SIGHUP (`systemctl reload zfs-tierd`): read the config again, for the
  next run. A broken config is logged and the old one kept.
- SIGTERM, SIGINT (`systemctl stop zfs-tierd`): stop the mover, close
  its window, exit 0.

## Without a valid config or datasets

With a broken or missing config, or `datasets: []` (the package
default), the daemon only closes crashed windows. Fix the config or
run `zfs-tierd dataset add DATASET`, then `systemctl reload zfs-tierd`.

Killed for lack of memory: zfs-tierd needs about 0.3 GB RAM per million
files (0.55 GB the first night), `zdb` 0.6 GB plus up to 1.3 GB per
million dedup'd blocks; raise `MemoryMax=` (`systemctl edit zfs-tierd`).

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
systemctl reload zfs-tierd   # read the changed config
journalctl -u zfs-tierd --since today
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
