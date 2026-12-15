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
3. plans every enabled dataset: the rules (`min_age`, `min_size`,
   `max_size`, `pinned`, `snapshot_shared`) pick the files; open files
   and files kept in the metadata (`in_metadata`) are skipped;
4. moves the files in batches, each in a short tiering window;
5. runs the correction: other programs' writes during the windows go
   back to the SSD.

It runs until the schedule window ends (finishing the running batch);
outside the window only with `--now`. While it runs, the daemon skips
its own run for this window. Without datasets it only closes crashed
windows and warns.

<!-- BEGIN GENERATED flags: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Flags

- `--now`: start even outside the schedule window
- `--min-age DURATION`: min_age of every dataset, this run only (e.g. 2h, 7d, 0)
- `--emergency`: emergency run: oldest files of pools above stop_at
- `-v, --verbose`: list every file
- `--lock PATH`: mover lock file (default: /run/zfs-tierd.lock)

Global flags: `--config`, `--state-dir`, `--log-format`, `--debug`, `--allow-unsafe-paths`; see [zfs-tierd](README.md).
<!-- END GENERATED flags -->

## Flags in detail

- `--min-age DURATION`: replaces every dataset's `min_age` for this run,
  correction included (`2h`, `7d`, `1d12h`, `0`). Pinned files, the
  keep list of `move --target ssd` and the size rules still apply.
- `--emergency`: one emergency run now, as the daemon does when the SSD
  fills up (see [config](config.md)). It ignores `start_at`, the
  cooldown and `--now`, stops at the next schedule window, and counts
  for the daemon's cooldown.
- `--lock PATH`: the same for every zfs-tierd on the host.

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
```

Preview a run first with `zfs-tierd dry-run` (same flags).

## What it changes

Only where file blocks are; contents, times and attributes stay. During
a window `special_small_blocks` is 0 (the old value in
`zfs-tierd:window`). `night-POOL.jsonl` in the state directory records
the moved files until the correction is done, so a crash is corrected
at the next start. Pools that are not healthy (degraded, scrub,
resilver, new errors) are skipped.

## Exit status

- 0: a clean run, also with nothing to move, at the window's end, or
  with pools skipped for their health.
- 1: a dataset could not be processed or a `zfs rewrite` failed.
- 2: usage error or a start inside a container.
- 130 or 143: stopped by SIGINT or SIGTERM after closing the window
  (1 if an error was logged before).

## See also

[zfs-tierd dry-run](dry-run.md), [zfs-tierd daemon](daemon.md),
[zfs-tierd move](move.md), [zfs-tierd](README.md).
