# zfs-tierd daemon

<!-- BEGIN GENERATED synopsis: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Synopsis

```
zfs-tierd daemon [FLAGS]
```
<!-- END GENERATED synopsis -->

## Description

`daemon` is the long-running service. It is started by
`zfs-tierd.service` (systemd, `Type=notify`); you rarely run it by hand.

At start it reads the config, closes tiering windows left open by a
crash on the config's pools (on all pools if the config cannot be read)
and then reports ready to systemd. Because the unit starts before Samba,
NFS and the Proxmox guests, the windows are closed before anything
writes again after a power failure.

Then it:

- runs the mover once per schedule window (`schedule:` in the config,
  local time): at the start of the window, or at once when it is started
  or reloaded inside a window that had no run yet. The run moves files
  until the window ends, exactly like `run-once`. If a manual run holds
  the mover lock when the window starts, the daemon waits for it as long
  as the window lasts.
- outside the schedule window, checks the special vdev fill every 5
  minutes and starts an emergency run on a pool whose fill reached
  `emergency.start_at` (the oldest files first, until the fill is below
  `emergency.stop_at`). The check reads only `zpool status` and wakes no
  disk. `emergency.enabled: false` turns it off.
- every `--recover-interval` closes windows left open by a crashed
  manual run.

A new local time zone (`timedatectl set-timezone`) is noticed at the
next wake-up (within `--recover-interval`) or reload and logged with
the old and the new zone; the schedule follows it from then on, but a
window that has started ends in the zone it started in. Times in the
log carry the zone offset (`next_run="2027-10-31 02:00+01:00"`), so the
hour a DST change repeats reads unambiguously.

`systemctl status zfs-tierd` shows what it does right now (for example
`idle, next run 02:00` or `moving tank/data 412.0 MiB / 1.5 GiB`).

<!-- BEGIN GENERATED flags: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Flags

- `--lock PATH`: mover lock file (default: /run/zfs-tierd.lock)
- `--recover-interval DURATION`: how often to close crashed windows (default: 5m)

Global flags: `--config`, `--state-dir`, `--log-format`, `--debug`, `--allow-unsafe-paths`; see [zfs-tierd](README.md).
<!-- END GENERATED flags -->

`--lock` must be the same for every zfs-tierd of the host: the lock is
how recovery knows that a window belongs to a running mover. A mover
holding another lock file looks like a crash to it. The daemon lock
(`zfs-tierd-daemon.lock`) lies next to the mover lock.

## Signals

- SIGHUP (`systemctl reload zfs-tierd`): read the config again. It takes
  effect for the next run; a running one goes on. A broken config keeps
  the previous one (the error is logged).
- SIGTERM or SIGINT (`systemctl stop zfs-tierd`): stop the mover, close
  its window, exit 0.

## Without a valid config

With a missing or broken config the daemon logs the error and stays in
recover-only mode: it keeps closing crashed windows (on all pools) and
waits for a SIGHUP with a valid config. It never runs the mover then.

## Without datasets

A config with an empty `datasets:` list is valid and means tiering is
off; the Debian package installs such a config and starts the daemon.
The daemon then logs `no datasets configured: tiering is off; run
zfs-tierd config add DATASET` (at the start and at every reload that
leaves it off), keeps closing crashed windows on all pools, and runs
neither the mover nor emergency runs. After `zfs-tierd config add
DATASET`, `systemctl reload zfs-tierd` turns it on.

## Logs

The daemon logs events, not tables: `run started`, the plan of every
dataset, `mover done` per dataset, `run finished`, closed windows,
reloads, emergency runs, and every warning that `check` would report.
Under systemd they go to the journal (`journalctl -u zfs-tierd`); on a
terminal they are readable lines with a time.

## Hardening

The unit runs as root with only the capabilities zfs-tierd and the
tools it runs need: `CAP_SYS_ADMIN` (ZFS ioctls), `CAP_DAC_OVERRIDE` and
`CAP_FOWNER` (read and rewrite every user's files, keep their atime),
`CAP_LEASE` (open-file probe), `CAP_SYS_PTRACE` (see a running `zfs
send`) and `CAP_SYS_RAWIO` (`smartctl`). zfs-tierd drops every other
capability itself at start, also when run from a shell, and so do `zfs`,
`zdb` and the other programs it starts. The unit also has no network
(`PrivateNetwork=yes`) and may not load kernel modules, set the clock or
the hostname, or map writable code. It sees the whole file system,
`/proc` and `/dev`: it rewrites files anywhere in the pools and looks at
every process for open files and running `zfs send`. Without
`CAP_SYS_PTRACE` it cannot tell a `zfs send` of root from another
process with that command line: `check` and every run warn, and it
waits for such a process as for a send. Do not add `RestrictSUIDSGID=` or a `SystemCallFilter=` without
`openat2` to the unit: zfs-tierd opens every file with `openat2`, and
every run stops with an error. If `systemctl status zfs-tierd` shows `status=31/SYS`, a
`SystemCallFilter=` killed zfs-tierd before it changed anything: remove
the filter again (`systemctl edit zfs-tierd`).

## Examples

```
systemctl enable --now zfs-tierd
systemctl reload zfs-tierd   # read the changed config
journalctl -u zfs-tierd --since today
```

To use another config or state directory, add `--config PATH` and
`--state-dir DIR` to both `ExecStart=` and `ExecStopPost=` with a drop-in
(`systemctl edit zfs-tierd`); empty lines reset the old commands:

```
[Service]
ExecStart=
ExecStart=/usr/sbin/zfs-tierd --config PATH --state-dir DIR daemon
ExecStopPost=
ExecStopPost=/usr/sbin/zfs-tierd --config PATH --state-dir DIR recover
```

The path is `/opt/zfs-tierd/zfs-tierd` for the standalone binary. Not
`systemctl edit --full`: a full copy in `/etc/systemd/system` hides every
later change of the shipped unit.

## Exit status

- 0: stopped by SIGTERM or SIGINT.
- 1: another daemon is running, or the mover did not stop within 3
  minutes after SIGTERM (the unit's `ExecStopPost=zfs-tierd recover`
  closes its window then).
- 2: usage error or a start inside a container (the unit does not
  restart it then).

## See also

[zfs-tierd run-once](run-once.md), [zfs-tierd recover](recover.md),
[zfs-tierd](README.md), systemctl(1), journalctl(1).
