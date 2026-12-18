# zfs-tierd

<!-- BEGIN GENERATED synopsis: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Synopsis

```
zfs-tierd [FLAGS] COMMAND
```
<!-- END GENERATED synopsis -->

## Description

zfs-tierd uses the special vdev of a ZFS pool as an SSD write cache: new
files land on the SSD, and at night zfs-tierd moves the files older than
`min_age` to the HDDs with `zfs rewrite`.

- **Window:** to move a batch, zfs-tierd sets the dataset's
  `special_small_blocks` to 0 for a few seconds (the old value is kept
  in `zfs-tierd:window`; after a crash `recover` restores it).
- **Schedule:** the time of night the mover runs (`schedule`).
- **Correction run:** other programs' writes during a window land on the
  HDDs too; the correction run brings them back to the SSD.
- **Dataset tree:** a configured dataset includes every child filesystem
  that inherits its `special_small_blocks`. A child opts out with a
  local value: `zfs set special_small_blocks=0 tank/data/vm`.
- **Unmounted children** are skipped and marked `zfs-tierd:pending`; the
  first run after they are mounted again corrects them. A
  `zfs-tierd:pending` set by hand is only a warning (`zfs inherit` it).
- **Proxmox guests:** keep their storage outside the trees
  (`zfs create -o special_small_blocks=0 tank/guests`); `check` warns.

Every command but `completion` and `help` runs as root, on the host that
imports the pool (not in a container).

<!-- BEGIN GENERATED commands: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Commands

### Set up

- [`dataset`](dataset.md): show, add or remove the datasets to tier
- [`config`](config.md): show the global options, edit the config, get or set options
- [`check`](check.md): check pools and datasets, print the fixes

### Day to day

- [`status`](status.md): show SSD and HDD fill, data per dataset, runs, problems, daemon
- [`explain`](explain.md): say why files are on the SSD or the HDDs
- [`run-once`](run-once.md): run the nightly mover now (all datasets, by the rules)
- [`move`](move.md): move paths or a dataset now, ignoring the schedule and min_age
- [`pin`](pin.md): move paths to the SSD now and keep them there for good
- [`unpin`](unpin.md): end the pin of paths, the nightly runs move them by the rules
- [`pins`](pins.md): list pinned and kept paths and where their files are

### Other

- [`daemon`](daemon.md): run the mover every night (systemd service)
- [`recover`](recover.md): close windows left open by a crash
- [`completion`](completion.md): print a shell completion script
- [`help`](help.md): show this help, a command's help or the guide pages

## Global flags

They go before or after the command.

- `--config PATH`: config file (default: config.yaml next to the binary)
- `--state-dir DIR`: state directory (default: next to the binary)
- `--log-format FORMAT`: auto, pretty, text or json (default: auto)
- `--debug`: log debug messages too
- `--lock PATH`: mover lock file (default: /run/zfs-tierd.lock)
- `--allow-unsafe-paths`: warn instead of refusing an unsafe config or state dir
- `--version`: show the version of zfs-tierd and OpenZFS
<!-- END GENERATED commands -->

`--lock` must be the same for every zfs-tierd on the host: recovery takes
a mover with another lock file for a crash. `--version` runs without root.

## Getting started

[Install zfs-tierd](install.md), then:

1. `zfs-tierd dataset` lists the datasets that can be tiered;
   `zfs-tierd dataset add DATASET` writes the config.
2. `zfs-tierd check`: fix what it reports.
3. `zfs-tierd run-once --dry-run`: see what a night would move.
4. `systemctl enable --now zfs-tierd`; if the package already started
   it, it reads the new config within a minute.

```
zfs-tierd dataset
zfs-tierd dataset add tank/data
zfs-tierd check
zfs-tierd run-once --dry-run
systemctl enable --now zfs-tierd
```

## Help and output

- `zfs-tierd --help` lists the commands, `zfs-tierd COMMAND --help`
  or `zfs-tierd help COMMAND` shows one. All pages:
  `zfs-tierd help --guide`; one page: `zfs-tierd help --guide COMMAND`,
  `man zfs-tierd-COMMAND` or `guide/COMMAND.md`.
- On a terminal: tables and readable lines, warnings and errors on
  stderr. Under systemd and with `--log-format text` or `json`: log
  records.
- `--json` of `dataset`, `config`, `check`, `status`, `explain`, `pins`
  and `run-once --dry-run`: one JSON document on stdout for scripts; each
  page describes its fields.
- Every line a run logs names the run: `run=night` (the daemon's
  nightly run), `run=emergency`, `run=manual` (`run-once`),
  `run=move` or `run=dry-run`. A command on a terminal leaves it out.
- A question without a terminal is an error naming the flag that
  answers it (`--yes`).

## Files

- `config.yaml`: next to the binary unless the build set another
  default (`zfs-tierd --help` shows it); `--config PATH`.
- Next to the config, only while a command changes it:
  `.config.yaml.lock`, `.config.yaml.edit.lock` and the copy
  `config.edit-*.yaml` of `config edit`.
- The state directory (`--state-dir DIR`), next to the binary by
  default: `pool-health.json`, `night-POOL.jsonl`, `pending.json`,
  `open-files.json`, `keep.json`, `emergency.json`, `runs.jsonl`,
  `problems.json`, `problems-dry-run.json`, `metrics-totals.json`.
  `--config` alone does not move it.
- `/run/zfs-tierd.lock` (mover), `/run/zfs-tierd-daemon.lock` and,
  while the daemon's config is invalid,
  `/run/zfs-tierd-config-invalid.json`; with `metrics.listen` set,
  `/run/zfs-tierd-metrics.json`.
- `zfs-tierd.service`, which runs `zfs-tierd daemon`.

The config and the state directory must belong to root and not be
writable by others; otherwise every command refuses them
(`--allow-unsafe-paths` only warns, for tests).

## Environment

- `NO_COLOR`: no colors on a terminal.
- `JOURNAL_STREAM`: set by systemd; the output becomes log records.
- `PATH`: where `zfs`, `zpool` and `zdb` are found (also `/usr/sbin`,
  `/sbin`).

## Exit status

- 0: success, also when there was nothing to do.
- 1: a failure: a dataset failed, `check` found errors, or a question
  was answered with no.
- 2: usage error, a question without a terminal, or a start inside a
  container.
- 129, 130 or 143: stopped by SIGHUP (the terminal or SSH connection
  closed), SIGINT or SIGTERM, also if an error was logged before; not
  `daemon`, `completion` and `help`.

## See also

[zfs-tierd dataset](dataset.md), [zfs-tierd config](config.md),
[zfs-tierd check](check.md), [zfs-tierd status](status.md),
[zfs-tierd explain](explain.md), [zfs-tierd run-once](run-once.md),
[zfs-tierd move](move.md), [zfs-tierd pin](pin.md),
[zfs-tierd unpin](unpin.md), [zfs-tierd pins](pins.md),
[zfs-tierd daemon](daemon.md),
[zfs-tierd recover](recover.md), [zfs-tierd completion](completion.md),
[zfs-tierd help](help.md), zfs(8), zpool(8), zfsprops(7).
