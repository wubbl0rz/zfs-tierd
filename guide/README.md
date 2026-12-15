# zfs-tierd

<!-- BEGIN GENERATED synopsis: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Synopsis

```
zfs-tierd [FLAGS] COMMAND
```
<!-- END GENERATED synopsis -->

## Description

zfs-tierd uses the special vdev of a ZFS pool as an SSD write cache. New
files land on the SSD; at night zfs-tierd moves the files older than
`min_age` to the HDDs with `zfs rewrite`, so the SSD has room for the next
day's writes.

To move a file, zfs-tierd opens a short tiering window on its dataset: it
sets `special_small_blocks=0`, rewrites a batch of files (their blocks now
go to the HDDs), and restores the old value. The old value is kept in the
`zfs-tierd:window` property of the dataset while the window is open, so a
crash never loses it: the next start (or `zfs-tierd recover`) closes the
window again. Files written by other programs during a window land on the
HDDs too; the correction run after the night brings them back to the SSD.

A configured dataset is a tree: the dataset itself and every child
filesystem that inherits its `special_small_blocks`. A child opts out with
a local value, for example `zfs set special_small_blocks=0 tank/data/vm`.
Children that are not mounted (`canmount=noauto`, key not loaded, or
something else mounted over them) are skipped but follow the windows too.
At the end of the night each of them is recorded in the state directory
and gets the property `zfs-tierd:pending` (the pool and the night) as a
visible hint; the first run after it is mounted again brings what was
written into it during the windows back to the SSD, then the record and
the property go. Until then no run moves files of that child. Only the
record counts: a `zfs-tierd:pending` property that zfs-tierd did not
record (set by hand or by anyone allowed to set user properties) is a
warning and is never acted on; remove it with `zfs inherit`. A record
follows its child through a rename and a `zpool reguid` (by dataset
GUID). `check` and `dry-run`
list these children; one with `canmount=noauto` only as information, it
is unmounted on purpose. A replication target (a backup received with
`zfs receive -u`, by syncoid or by Proxmox storage replication) is
skipped with information only and gets no property: nothing writes into
it between receives.

Keep the storage of Proxmox guests (VM disks, container volumes,
templates) in a dataset of its own outside the tiered trees, for example
`zfs create -o special_small_blocks=0 tank/guests` as a ZFS storage.
Tiering it gains nothing: running guests keep their disks open and are
skipped, their random I/O belongs on the SSD, and a template stays on the
SSD anyway as long as linked clones share its blocks. On a Proxmox host
`check` and every run warn about a guest storage inside a tree: a ZFS
storage (`/etc/pve/storage.cfg`) whose pool is a tree member and that
holds containers, or a directory storage for guests on a tree member,
with the containers and VMs that have volumes there. VM disks are zvols,
which the warning about zvols covers.

Every command but `completion` and `help` runs as root and refuses to run
inside a container: run zfs-tierd on the host that imports the pool.

<!-- BEGIN GENERATED commands: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Commands

- [`config`](config.md): show the config, add or remove datasets
- [`check`](check.md): check pools and datasets, print the fixes
- [`dry-run`](dry-run.md): show what the mover would move
- [`daemon`](daemon.md): run the mover every night (systemd service)
- [`run-once`](run-once.md): move files to the HDDs now (manual run)
- [`move`](move.md): move files to the HDDs or the SSD now
- [`recover`](recover.md): close windows left open by a crash
- [`completion`](completion.md): print a shell completion script
- [`help`](help.md): show this help or the guide pages of all commands

## Global flags

They go before or after the command.

- `--config PATH`: config file (default: config.yaml next to the binary)
- `--state-dir DIR`: state directory (default: next to the binary)
- `--log-format FORMAT`: auto, pretty, text or json (default: auto)
- `--debug`: log debug messages too
- `--allow-unsafe-paths`: warn instead of refusing an unsafe config or state dir
<!-- END GENERATED commands -->

## Getting started

[Installing zfs-tierd](install.md) describes the Debian package and the
standalone binary. Then:

1. Run `zfs-tierd config` to see the datasets that can be tiered, then
   `zfs-tierd config add DATASET` for each one to tier. It writes the
   config with comments that explain every option.
2. Run `zfs-tierd check` and fix what it reports.
3. Run `zfs-tierd dry-run` to see what a night would move.
4. Start the daemon: `systemctl enable --now zfs-tierd`. The package
   starts it at installation with tiering off (no datasets); make it
   read the new config with `systemctl reload zfs-tierd` instead.

```
zfs-tierd config
zfs-tierd config add tank/data
zfs-tierd check
zfs-tierd dry-run
systemctl enable --now zfs-tierd
```

## Help

`zfs-tierd --help` (or `zfs-tierd help`) lists the commands,
`zfs-tierd COMMAND --help` shows the short help of one command. Each
command has a page with the full story, as a man page
(`man zfs-tierd-run-once`) and in the guide directory of the source
(`guide/run-once.md`); `zfs-tierd help --guide` shows the pages of all
commands in one piece.

## Output

On a terminal the commands print tables and readable lines; warnings and
errors go to stderr. Under systemd (journald) and with `--log-format text`
or `json` every result is a log record instead. `--log-format auto` (the
default) picks by destination; `NO_COLOR` turns colors off.

A command that asks a question refuses without a terminal and names the
flag that answers it: `move` asks before it starts and `config add`
before it sets `special_small_blocks`; both need `--yes` then.

## Files

- The config, `config.yaml`: next to the binary unless the build set
  another default (`zfs-tierd --help` shows it). `--config PATH` uses
  another one.
- The state directory, next to the binary unless the build set another
  default (`--state-dir DIR`):
  `pool-health.json` (pool health baseline), `night-POOL.jsonl` (the
  night in progress), `open-files.json`, `keep.json` (files kept on the
  SSD by `move --target ssd`) and `emergency.json` (emergency runs and
  fill samples). `--config` alone does not move them.
- The mover lock, `/run/zfs-tierd.lock`, and the daemon lock,
  `/run/zfs-tierd-daemon.lock`, which keeps a second daemon from
  starting.
- The systemd unit, `zfs-tierd.service`, which runs `zfs-tierd daemon`.

The config and the state directory must belong to root and must not be
writable by other users; otherwise every command refuses them.
`--allow-unsafe-paths` only warns instead (for tests).

## Exit status

- 0: success, also when there was nothing to do.
- 1: a failure (a dataset could not be processed, a check found errors,
  a question was answered with no).
- 2: a usage error (unknown command or flag, a flag of another command,
  missing arguments), a question without a terminal, or a start inside a
  container.
- 130 or 143: stopped by SIGINT (Ctrl-C) or SIGTERM, unless an error was
  logged before (then 1).

## Environment

- `NO_COLOR`: no colors on a terminal.
- `JOURNAL_STREAM`: set by systemd; the output becomes log records.
- `PATH`: where `zfs`, `zpool` and `zdb` are found; `/usr/sbin` and
  `/sbin` are tried as well.

## See also

[zfs-tierd config](config.md), [zfs-tierd check](check.md),
[zfs-tierd dry-run](dry-run.md), [zfs-tierd daemon](daemon.md),
[zfs-tierd run-once](run-once.md), [zfs-tierd move](move.md),
[zfs-tierd recover](recover.md), [zfs-tierd completion](completion.md),
[zfs-tierd help](help.md), zfs(8), zpool(8), zfsprops(7).
