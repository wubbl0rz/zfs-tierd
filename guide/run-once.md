# zfs-tierd run-once

<!-- BEGIN GENERATED synopsis: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Synopsis

```
zfs-tierd run-once [FLAGS]
```
<!-- END GENERATED synopsis -->

## Description

`run-once` runs the night's mover once, by hand: to try it, to make room
on the SSD now, or from your own scheduler. A run:

1. takes the mover lock (refuses if another run holds it);
2. closes windows left open by a crash and corrects an unfinished night;
3. reads the files and blocks of every pool first, then plans each
   enabled dataset right before it moves: the rules (`min_age`,
   `min_size`, `max_size`, `pinned`, `snapshot_shared`, `clone_shared`)
   pick the files;
   open files and files kept in the metadata (`in_metadata`) are skipped;
4. moves the files in batches, each in a short window;
5. runs the correction: other programs' writes during the windows go
   back to the SSD, until the SSD reaches its data limit (a warning;
   the rest stays on the HDDs).

On a terminal a progress line shows the dataset (`[2/5]`) and the
run's total; `~` marks an estimate, made before the datasets are planned.
In the log (`--log-format text`, journald) every line of the run
carries `run=manual`, `run=emergency` with `--emergency` or
`run=dry-run` with `--dry-run`.

The hooks of the config run before and after it (see
[config](config.md)). It runs until the schedule ends (finishing the
running batch); outside the schedule only with `--now`. While it runs,
the daemon skips its own run for this night. Without datasets it only closes crashed
windows and warns. Outside the schedule without `--now` it only closes
crashed windows and corrects what is left of an earlier night; with
nothing to correct it is no run: no hooks, no history entry, and the
problems of the last run stay for [status](status.md).

<!-- BEGIN GENERATED flags: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Flags

- `--now`: start even outside the schedule
- `--min-age DURATION`: min_age of every dataset, this run only (e.g. 2h, 7d, 0)
- `--emergency`: emergency run: oldest files of pools above stop_at
- `--dry-run`: show what would move, change nothing in ZFS
- `-v, --verbose`: list every file or path
- `--json`: print one JSON document for scripts

Global flags: `--config`, `--state-dir`, `--log-format`, `--debug`, `--lock`, `--allow-unsafe-paths`, `--version`; see [zfs-tierd](README.md).
<!-- END GENERATED flags -->

## Flags in detail

- `--min-age DURATION`: replaces every dataset's `min_age` for this run,
  correction included (`2h`, `7d`, `1d12h`, `0`). Pinned files, the
  keep list of `move --to ssd` and the size rules still apply.
- `--emergency`: one emergency run now, as the daemon does when the SSD
  fills up (see [config](config.md)). It ignores `start_at`, the
  cooldown and `--now`, stops when the schedule begins, and counts
  for the daemon's cooldown. With `--dry-run`: what it would move on
  pools above `emergency.stop_at`; the real run stops earlier, once the
  fill is below `stop_at`.
- `--dry-run`: see [Dry run](#dry-run).

## Dry run

`run-once --dry-run` plans every enabled dataset and shows what a run
would do now: per dataset the files and bytes to move to the HDDs, to
bring back to the SSD, and skipped. A line below the table groups the
skipped files by reason, e.g. `skipped: 101 young, 2 in metadata`;
`-v` lists every file with its reason. It takes as long as a night's
planning (`zdb` inventory).

| Reason | Key (log, `--json`) | Why the file stays on the SSD |
|---|---|---|
| `young` | `younger_than_min_age` | created or modified less than `min_age` ago |
| `pinned` | `pinned` | matches a `pinned` pattern |
| `kept on SSD` | `kept_on_ssd` | moved there by `move --to ssd`, not expired yet |
| `pinned on SSD` | `pinned_on_ssd` | pinned by `zfs-tierd pin` |
| `small`, `large` | `below_min_size`, `above_max_size` | outside `min_size` / `max_size` |
| `open`, `changed` | `open_for_writing`, `changed_since_inventory` | open for writing, a running program, or leased by another process (Samba oplocks), or changed during the run: tried again |
| `in metadata` | `in_metadata` | too small to have a data block: never moved |
| `in snapshot`, `in clone origin` | `shared_with_snapshot`, `shared_with_clone_origin` | its blocks are shared with a snapshot or clone origin: moving them would only use the space twice |
| `cloned` | `block_cloned` | its blocks are block-cloned (`cp --reflink`), kept on the SSD by `clone_shared: skip` |
| `immutable`, `append-only` | `immutable`, `append_only` | `chattr +i` / `+a` |
| `quota full` | `quota_exceeded` | its owner or group is at the quota |
| `no access`, `read-only` | `permission`, `access_denied`, `read_only` | `zfs rewrite` was refused |
| `remounted` | `mountpoint_changed` | the mountpoint changed during the run |
| `no space` | `no_space` | does not fit on the HDDs or under the quota |
| `budget` | `emergency_budget` | emergency run: enough was moved to reach `stop_at` |
| `indirect`, `unparseable`, `link unreadable` | `indirect_vdev`, `zdb_unparseable`, `link_unreadable` | rare; see the log |

- It changes nothing in ZFS and takes no lock: it may run while the
  daemon moves files; datasets of a running run are left out. Its
  warnings and errors go to `problems-dry-run.json` in the state
  directory, apart from those of the real runs: [status](status.md)
  shows them only while no real run recorded any.
- It ignores the schedule; `--now` changes nothing.
- It logs the same warnings as a night, `check`'s findings included.
- Files of up to about 112 bytes may be stored inside the metadata on
  the SSD; no rewrite moves them. They count as skipped (`in metadata`).

## JSON

`run-once --dry-run --json` prints the plan as one JSON document on
stdout, for scripts. `--json` needs `--dry-run` and does not work with
`--emergency`. Sizes are bytes, times RFC 3339 with the offset, durations seconds,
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
  "min_age_override_seconds": null,
  "datasets": [
    {
      "dataset": "tank/data",
      "status": "ready",
      "detail": null,
      "move_files": 3,
      "move_bytes": 3221225472,
      "to_ssd_files": 0,
      "skipped_files": 103,
      "skipped": [
        {"reason": "younger_than_min_age", "files": 101, "ssd_bytes": 529530880},
        {"reason": "in_metadata", "files": 2, "ssd_bytes": 0}
      ],
      "filesystems": 1,
      "skipped_members": [],
      "files": []
    },
    {
      "dataset": "tank/vm",
      "status": "skipped",
      "detail": "pool DEGRADED",
      "move_files": 0,
      "move_bytes": 0,
      "to_ssd_files": 0,
      "skipped_files": 0,
      "skipped": [],
      "filesystems": 0,
      "skipped_members": [],
      "files": []
    }
  ],
  "total": {"move_files": 3, "move_bytes": 3221225472, "to_ssd_files": 0, "skipped_files": 103}
}
```

- `min_age_override_seconds`: `--min-age`, `null` without.
- `datasets[]`, in config order: `status` is `ready` (files to move or
  to bring back to the SSD), `ok` (nothing to do), `disabled`, `failed`,
  `stopped`, or why it is skipped (`skipped`, `unmounted`, `locked`,
  `readonly`, ...); `detail` the reason in words (not stable), or `null`.
- `skipped[]`: per reason key (table above) the files and their bytes
  on the SSD, most files first.
- `skipped_members[]`: tree members left out: `name`, `status`,
  `detail`, `fix`.
- `files[]`, only with `-v`: `path` (as in the table), `action`
  (`move`, `to_ssd`, `skip`; the table says `to ssd`), `reason` (a
  key, `partial` or `window`, or `null`), `size_bytes`, `ssd_bytes`.
- `total`: the sums over the datasets.

## min_age

`min_age` counts from the newest of the file's creation and
modification time. Renames, `chmod`, `chown`, xattrs and ACLs do not
reset it; a copy (`cp -a`, `rsync -a`) is a new file and young again,
even when it keeps the old modification time. A filesystem that reports
no creation time counts from the last change (ctime).

## Examples

```
zfs-tierd run-once --now
zfs-tierd run-once --now --min-age 2h   # make room on the SSD now
zfs-tierd run-once --emergency
zfs-tierd run-once --dry-run -v         # list what would move
zfs-tierd run-once --dry-run --min-age 2h
zfs-tierd run-once --dry-run --emergency
zfs-tierd run-once --dry-run --json | jq '.total.move_bytes'
```

## What it changes

With `--dry-run` nothing on the pools: `problems-dry-run.json` in the
state directory keeps its warnings and errors for [status](status.md).
Otherwise only where file blocks are;
contents, times and attributes stay. During a window
`special_small_blocks` is 0 (the old value in `zfs-tierd:window`).
`night-POOL.jsonl` in the state directory records the moved files until
the correction is done, so a crash is corrected at the next start. If it
cannot be written (state directory full, read-only or immutable), no
window opens: the dataset fails for this run (exit 1). Pools
that are not healthy (degraded, scrub, resilver, new errors) are
skipped. `runs.jsonl` keeps a summary of every run for
[status](status.md), with the data of each dataset on the SSD and the
HDDs; `problems.json` its warnings and errors; `metrics-totals.json`
the counters of the [metrics](daemon.md#metrics).

## Exit status

- 0: a clean run, also with nothing to move, at the schedule's end, or
  with pools skipped for their health; with `--dry-run`, a complete plan
  (skipped datasets and pools are warnings).
- 1: a dataset could not be processed or planned, a `zfs rewrite`
  failed, or the config cannot be read. An error in the log that kept
  nothing from moving (`special vdev mirror-1 is DEGRADED`) is no
  failure: exit 0, `run finished: ok`; `status` and the metrics'
  `zfs_tierd_problems` show it. For monitoring use `check` (exit 1).
- 2: usage error or a start inside a container.
- 129, 130 or 143: stopped by SIGHUP, SIGINT or SIGTERM after closing
  the window, also if an error was logged before (the log has it).

## See also

[zfs-tierd check](check.md), [zfs-tierd daemon](daemon.md),
[zfs-tierd move](move.md), [zfs-tierd](README.md).
