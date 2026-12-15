# zfs-tierd check

<!-- BEGIN GENERATED synopsis: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Synopsis

```
zfs-tierd check [FLAGS]
```
<!-- END GENERATED synopsis -->

## Description

`check` reads the config and checks everything tiering needs. It changes
nothing: for every problem it prints the command that fixes it. Run it
after `config add` and after every change to the pool or the config.

It is fast: it does not read the files of the datasets. It checks:

- the OpenZFS version (2.4.1 or newer, userland and kernel module) and the
  `zfs rewrite` flags it supports;
- the pool: its health, the special vdev and its redundancy against the
  data vdevs, the vdev layout (raidz, ashift), open or received tiering
  windows, an unfinished night;
- the special vdev SSDs: wear and projected life (via `smartctl` or
  `nvme`), the fill trend from the nightly runs, frequent emergency runs;
- every configured dataset and its tree: `special_small_blocks` against
  `ssd_value` and the recordsize of every member, encryption keys,
  mounts, read-only members and replication targets, snapshots and
  clones, zvols that would stay on the SSD, overlapping datasets;
- a trial `zdb` inventory per pool, to make sure its output is
  understood.

A config without datasets (tiering off, the default of the Debian
package) is a warning with the fix `zfs-tierd config add DATASET`.

The nightly log of `dry-run`, `run-once` and the daemon reports the same
findings as warnings and errors, so they are seen even if `check` is
never run again.

While a run holds the mover lock (`--lock`), its open windows and night
state are reported as a run in progress, not as left by a crash.

<!-- BEGIN GENERATED flags: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Flags

- `--full`: also scan every file (slow, like the nightly scan)
- `--lock PATH`: mover lock file (default: /run/zfs-tierd.lock)

Global flags: `--config`, `--state-dir`, `--log-format`, `--debug`, `--allow-unsafe-paths`; see [zfs-tierd](README.md).
<!-- END GENERATED flags -->

## Full check

With `--full`, check also scans every file of every tree member and
reports the files the mover can never move: immutable or append-only
files, files of a user or group at its quota. It also checks the
`pinned` patterns (patterns that match nothing, pinned files larger than
the SSD) and files with a change time (ctime) in the future. This takes as
long as the scan of a night.

## Examples

```
zfs-tierd check
zfs-tierd check --full   # also find files the mover can never move
```

Check another config:

```
zfs-tierd --config /etc/zfs-tierd/config.yaml check
```

## Exit status

- 0: tiering can run; warnings are allowed.
- 1: at least one error, or the config cannot be read.
- 2: usage error, or a start inside a container (reported as the only
  finding).

## See also

[zfs-tierd config](config.md), [zfs-tierd dry-run](dry-run.md),
[zfs-tierd](README.md).
