# zfs-tierd check

<!-- BEGIN GENERATED synopsis: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Synopsis

```
zfs-tierd check [FLAGS]
```
<!-- END GENERATED synopsis -->

## Description

`check` checks everything tiering needs and prints the fix for every
problem; it changes nothing. Run it after `config add` and after every
change to the pool or the config. It reads no files; it checks:

- OpenZFS (2.4.1 or newer) and the `zfs rewrite` flags it supports;
- the pool: health, the special vdev's redundancy, vdev layout, open
  tiering windows, an unfinished night;
- the SSDs: wear and projected life, fill trend, frequent emergency
  runs;
- every configured dataset tree: `special_small_blocks` against
  `ssd_value` and recordsize, keys, mounts, snapshots, clones, zvols,
  overlaps;
- a trial `zdb` inventory per pool.

No datasets (tiering off) is a warning. Windows of a run that holds the
mover lock count as a run in progress, not a crash. The nightly log of
`dry-run`, `run-once` and the daemon reports the same findings.

<!-- BEGIN GENERATED flags: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Flags

- `--full`: also scan every file (slow, like the nightly scan)
- `--lock PATH`: mover lock file (default: /run/zfs-tierd.lock)

Global flags: `--config`, `--state-dir`, `--log-format`, `--debug`, `--allow-unsafe-paths`; see [zfs-tierd](README.md).
<!-- END GENERATED flags -->

## Full check

`--full` also scans every file, as long as a night's scan, and reports:
files the mover can never move (immutable, append-only, owner at its
quota), `pinned` patterns that match nothing or pin more than fits on
the SSD, and change times in the future.

## Examples

```
zfs-tierd check
zfs-tierd check --full   # also find files the mover can never move
zfs-tierd --config /etc/zfs-tierd/config.yaml check
```

## Exit status

- 0: tiering can run; warnings are allowed.
- 1: at least one error, or the config cannot be read.
- 2: usage error, or a start inside a container.

## See also

[zfs-tierd config](config.md), [zfs-tierd dry-run](dry-run.md),
[zfs-tierd](README.md).
