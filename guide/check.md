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
  windows, an unfinished night;
- the SSDs: fill (`SSD FILL`, used of the data limit with the percent,
  `101M of 2.91G (3%)`, like `status`; `emergency.start_at` takes the
  same percent), wear and projected life, fill
  trend, frequent emergency runs;
- every configured dataset tree: `special_small_blocks` against
  `ssd_value` and recordsize, keys, mounts, snapshots, clones, zvols,
  overlaps;
- a trial `zdb` inventory per pool;
- the state directory: a test write, which leaves no file.
- the running daemon: whether it read the config file as it is now
  (`config changed since the daemon read it`, fix
  `systemctl reload zfs-tierd`), and whether it serves the metrics on
  `metrics.listen` (`metrics not served`, an error).

`check` reads every disk of the configured pools (`zdb`, a few MB
each), which wakes sleeping HDDs. For monitoring use
[status](status.md): it causes no disk I/O.

No datasets (tiering off) is a warning. Windows of a run that holds the
mover lock count as a run in progress, not a crash. The nightly log of
`run-once` (also with `--dry-run`) and the daemon reports the same
findings, all but the vdev layout (RAIDZ, ashift), which matters only
before the special vdev is added.

<!-- BEGIN GENERATED flags: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Flags

- `--full`: also scan every file (slow, like the nightly scan)
- `--json`: print one JSON document for scripts

Global flags: `--config`, `--state-dir`, `--log-format`, `--debug`, `--lock`, `--allow-unsafe-paths`, `--version`; see [zfs-tierd](README.md).
<!-- END GENERATED flags -->

## Full check

`--full` also scans every file, as long as a night's scan, and reports:
files the mover can never move (immutable, append-only, owner at its
quota), `pinned` patterns that match nothing, pinned files (`pinned`
patterns and [pins](pin.md)) that do not fit on the SSD, and change
times in the future.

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
- `block clones in the pool`: per `clone_shared` of the datasets named.
  `moves copy them apart on the HDDs`: each file gets its own copy, so
  the HDDs need the space the clones saved (`bclonesaved`). `kept on
  the SSD`: they stay shared on the SSD. If the block reference table
  cannot be read, the run skips the datasets with `skip` that night.
- `NFSv3 export`: nfsd hides its writers, so a file written over NFSv3
  may be moved while open; the data is safe. NFSv4 only
  (`vers3=n` in `/etc/nfs.conf`) avoids it.
- `state directory not writable`: without the night state saved a run
  opens no window, so nothing moves. Free space or `chattr -i` it.
- `open for writing every night`: likely guest disk images; keep them
  out of the tree (a zvol or an untiered dataset) or pin them.
- `files created or modified in the future`: the clock went back, or
  a modification time was set ahead (`touch -d`). They count as old
  until the clock passes that time or they are written.
- `immutable`, `append-only`, `owners at their quota`: `chattr -i`/`-a`,
  pin them, or raise the quota.
- `pinned files do not fit`, `SSD reaches its data limit`, `frequent
  emergency runs`: pin less, shorten `min_age`, lengthen the schedule,
  or add SSD space.

## JSON

`check --json` prints the report as one JSON document on stdout, for
scripts, also with `--full`. Sizes are bytes, times RFC 3339 with the offset, durations seconds,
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
  "zfs_version": "2.4.4",
  "kmod_version": "2.4.4",
  "rewrite_physical": true,
  "files_scanned": false,
  "rows": [
    {
      "name": "tank",
      "type": "pool",
      "special": "mirror",
      "fill_percent": 41.7,
      "ssd_used_bytes": 44023414784,
      "data_limit_bytes": 105553116266,
      "special_small_blocks_bytes": null,
      "filesystems": null,
      "status": "warning"
    },
    {
      "name": "tank/data",
      "type": "dataset",
      "special": null,
      "fill_percent": null,
      "ssd_used_bytes": null,
      "data_limit_bytes": null,
      "special_small_blocks_bytes": 1048576,
      "filesystems": 3,
      "status": "ok"
    }
  ],
  "findings": [
    {
      "level": "info",
      "scope": "tank",
      "message": "pool health ok",
      "note": false,
      "fixes": []
    },
    {
      "level": "warn",
      "scope": "tank",
      "message": "feature physical_rewrite disabled: moves enlarge incremental sends",
      "note": false,
      "fixes": ["zpool set feature@physical_rewrite=enabled tank   # irreversible: older ZFS cannot import"]
    },
    {
      "level": "info",
      "scope": null,
      "message": "files not scanned",
      "note": false,
      "fixes": ["zfs-tierd check --full"]
    }
  ],
  "errors": 0,
  "warnings": 1
}
```

- `zfs_version`, `kmod_version`: OpenZFS userland and kernel module;
  `rewrite_physical`: whether `zfs rewrite` uses `-P`.
- `files_scanned`: true with `--full`.
- `rows[]`: the table: `name`, `type` (`pool`, `dataset`), `special`
  (the special vdev types, `none` without one), `fill_percent` (of the
  data limit), `ssd_used_bytes`, `data_limit_bytes` (`null` for a
  dataset), `special_small_blocks_bytes`, `filesystems` of a
  dataset's tree, `status` (`ok`, `warning`, `error`, `disabled`).
- `findings[]`: every finding, also those only the log shows (INFO):
  `level` (`info`, `warn`, `error`), `scope` (the pool or dataset,
  `null` for the system), `message`, `note` (an info finding `check`
  prints) and `fixes`, the commands.
- `errors`, `warnings`: the counts of the summary line; the exit
  status is 1 when `errors` is above 0.

## Examples

```
zfs-tierd check
zfs-tierd check --full   # also find files the mover can never move
zfs-tierd check --json | jq -r '.findings[] | select(.level != "info") | .message'
zfs-tierd --config /etc/zfs-tierd/config.yaml check
```

## What it changes

Nothing.

## Exit status

- 0: tiering can run; warnings are allowed.
- 1: at least one error, or the config cannot be read. Unlike
  `run-once`, any error counts (a DEGRADED special vdev too): use
  `check` for monitoring.
- 2: usage error, or a start inside a container.
- 129, 130 or 143: stopped by SIGHUP, SIGINT or SIGTERM.

## See also

[zfs-tierd dataset](dataset.md), [zfs-tierd config](config.md),
[zfs-tierd run-once](run-once.md), [zfs-tierd](README.md).
