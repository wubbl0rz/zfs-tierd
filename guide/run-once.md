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
   `min_size`, `max_size`, `pinned`, `snapshot_shared`) pick the files;
   open files and files kept in the metadata (`in_metadata`) are skipped;
4. moves the files in batches, each in a short tiering window;
5. runs the correction: other programs' writes during the windows go
   back to the SSD.

On a terminal a progress line shows the dataset (`[2/5]`) and the
run's total; `~` marks an estimate, made before the datasets are planned.

The hooks of the config run before and after it (see
[config](config.md)). It runs until the schedule window ends (finishing the running batch);
outside the window only with `--now`. While it runs, the daemon skips
its own run for this window. Without datasets it only closes crashed
windows and warns.

<!-- BEGIN GENERATED flags: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Flags

- `--now`: start even outside the schedule window
- `--min-age DURATION`: min_age of every dataset, this run only (e.g. 2h, 7d, 0)
- `--emergency`: emergency run: oldest files of pools above stop_at
- `--dry-run`: show the overview only, move nothing
- `-v, --verbose`: list every file

Global flags: `--config`, `--state-dir`, `--log-format`, `--debug`, `--lock`, `--allow-unsafe-paths`, `--version`; see [zfs-tierd](README.md).
<!-- END GENERATED flags -->

## Flags in detail

- `--min-age DURATION`: replaces every dataset's `min_age` for this run,
  correction included (`2h`, `7d`, `1d12h`, `0`). Pinned files, the
  keep list of `move --to ssd` and the size rules still apply.
- `--emergency`: one emergency run now, as the daemon does when the SSD
  fills up (see [config](config.md)). It ignores `start_at`, the
  cooldown and `--now`, stops at the next schedule window, and counts
  for the daemon's cooldown. With `--dry-run`: what it would move on
  pools above `emergency.stop_at`; the real run stops earlier, once the
  fill is below `stop_at`.
- `--dry-run`: see [Dry run](#dry-run).

## Dry run

`run-once --dry-run` plans every enabled dataset and shows what a run
would do now: per dataset the files and bytes to move to the HDDs, to
correct back to the SSD, and skipped. A line below the table groups the
skipped files by reason, e.g. `skipped: 101 young, 2 in metadata`;
`-v` lists every file with its reason. It takes as long as a night's
planning (`zdb` inventory).

| Reason | Why the file stays on the SSD |
|---|---|
| `young` | changed less than `min_age` ago |
| `pinned` | matches a `pinned` pattern |
| `held on SSD` | moved there by `move --to ssd`, not expired yet |
| `small`, `large` | outside `min_size` / `max_size` |
| `open`, `changed` | open for writing, or changed during the run: tried again |
| `in metadata` | too small to have a data block: never moved |
| `in snapshot`, `in clone origin` | its blocks are shared with a snapshot or clone origin: moving them would only use the space twice |
| `cloned` | block-cloned blocks `zfs rewrite -C` leaves alone |
| `immutable`, `append-only` | `chattr +i` / `+a` |
| `quota full` | its owner or group is at the quota |
| `no access`, `read-only` | `zfs rewrite` was refused |
| `remounted` | the mountpoint changed during the run |
| `no space` | does not fit on the HDDs or under the quota |
| `budget` | emergency run: enough was moved to reach `stop_at` |
| `indirect`, `unparseable`, `link unreadable` | rare; see the log |

- It changes nothing and takes no lock: it may run while the daemon
  moves files; datasets of a running run are left out.
- It ignores the schedule window; `--now` changes nothing.
- It logs the same warnings as a night, `check`'s findings included.
- Files of up to about 112 bytes may be stored inside the metadata on
  the SSD; no rewrite moves them. They count as skipped (`in metadata`).

## min_age and ctime

`min_age` counts from the last change (ctime), which metadata writes
(xattrs, ACLs, renames) also reset. On Samba shares with macOS clients
(`vfs objects = fruit streams_xattr`), macOS tags files it opens, so a
file on the SSD waits another `min_age`. Files already on the HDDs stay
there.

## Examples

```
zfs-tierd run-once --now
zfs-tierd run-once --now --min-age 2h   # make room on the SSD now
zfs-tierd run-once --emergency
zfs-tierd run-once --dry-run -v   # list what would move
zfs-tierd run-once --dry-run --min-age 2h
zfs-tierd run-once --dry-run --emergency
```

## What it changes

Nothing with `--dry-run`. Otherwise only where file blocks are;
contents, times and attributes stay. During a window
`special_small_blocks` is 0 (the old value in `zfs-tierd:window`).
`night-POOL.jsonl` in the state directory records the moved files until
the correction is done, so a crash is corrected at the next start. Pools
that are not healthy (degraded, scrub, resilver, new errors) are
skipped. `runs.jsonl` keeps a summary of every run for
[status](status.md).

## Exit status

- 0: a clean run, also with nothing to move, at the window's end, or
  with pools skipped for their health; with `--dry-run`, a complete plan
  (skipped datasets and pools are warnings).
- 1: a dataset could not be processed or planned, a `zfs rewrite`
  failed, or the config cannot be read.
- 2: usage error or a start inside a container.
- 130 or 143: stopped by SIGINT or SIGTERM after closing the window
  (1 if an error was logged before).

## See also

[zfs-tierd check](check.md), [zfs-tierd daemon](daemon.md),
[zfs-tierd move](move.md), [zfs-tierd](README.md).
