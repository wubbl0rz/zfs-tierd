# zfs-tierd check

<!-- BEGIN GENERATED synopsis: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Synopsis

```
zfs-tierd check [FLAGS]
```
<!-- END GENERATED synopsis -->

## Description

`check` checks everything tiering needs and prints the fix for every
problem; it changes nothing. Run it after `dataset add` and after every
change to the pool or the config. It reads no files; it checks:

- OpenZFS (2.4.1 or newer) and the `zfs rewrite` flags it supports;
- the pool: health, the special vdev's redundancy, vdev layout, open
  tiering windows, an unfinished night;
- the SSDs: fill (`SSD FILL`, in percent of the data limit like
  `status` and `emergency.start_at`), wear and projected life, fill
  trend, frequent emergency runs;
- every configured dataset tree: `special_small_blocks` against
  `ssd_value` and recordsize, keys, mounts, snapshots, clones, zvols,
  overlaps;
- a trial `zdb` inventory per pool.

No datasets (tiering off) is a warning. Windows of a run that holds the
mover lock count as a run in progress, not a crash. The nightly log of
`run-once` (also with `--dry-run`) and the daemon reports the same findings.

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

## Findings

What some short findings mean, and what to do:

- `feature physical_rewrite disabled`: without `-P` every move enlarges
  the next incremental `zfs send`. Enabling the feature is irreversible
  (older ZFS cannot import the pool); zfs-tierd never enables it.
- `pool has a checkpoint`: moved blocks stay on the SSD until the
  checkpoint is discarded, so the pool is skipped.
- `ashift 9 on ...`: only a new vdev fixes it.
- `special vdev survives fewer disk failures`: add one more SSD to the
  mirror per disk the data vdevs survive.
- `SSD wears out soon`: plan a replacement with a higher endurance
  rating, or shorten `min_age`. SSDs with power-loss protection are
  recommended for the special vdev.
- `dedup=on` or a `sha256`-like checksum with compression: `zfs rewrite`
  leaves the blocks where they are. After `zfs set dedup=off` (moved files
  lose dedup) or `checksum=on` the existing files are moved.
- `encrypted, moved without -P`: `-P` breaks raw incremental sends of
  encrypted datasets on this ZFS; without it replicas receive the moved
  data again.
- `replication target`: `zfs rewrite` would break its next incremental
  receive. Keep targets outside the tiered tree.
- `snapshots`, `clone`: blocks a snapshot holds stay on the SSD until the
  snapshot is gone; blocks shared with a clone are never moved.
- `NFSv3 export`: nfsd hides its writers, so a file written over NFSv3
  may be moved while open; the data is safe. NFSv4 only
  (`vers3=n` in `/etc/nfs.conf`) avoids it.
- `open for writing every night`: likely guest disk images; keep them
  out of the tree (a zvol or an untiered dataset) or pin them.
- `files with a ctime in the future`: the clock went back. They count
  as old until the clock passes their ctime or they change.
- `immutable`, `append-only`, `owners at their quota`: `chattr -i`/`-a`,
  pin them, or raise the quota.
- `pinned files do not fit`, `SSD reaches its data limit`, `frequent
  emergency runs`: pin less, shorten `min_age`, lengthen the schedule
  window, or add SSD space.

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

[zfs-tierd dataset](dataset.md), [zfs-tierd config](config.md),
[zfs-tierd run-once](run-once.md), [zfs-tierd](README.md).
