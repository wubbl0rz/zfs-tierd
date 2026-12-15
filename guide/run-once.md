# zfs-tierd run-once

<!-- BEGIN GENERATED synopsis: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Synopsis

```
zfs-tierd run-once [FLAGS]
```
<!-- END GENERATED synopsis -->

## Description

`run-once` runs the mover once, by hand: the same run the daemon starts
every night. Use it to try the mover, to make room on the SSD now, or
instead of the daemon from your own scheduler.

A run:

1. takes the mover lock (it refuses while another run holds it);
2. closes tiering windows left open by a crash and corrects an
   unfinished night;
3. plans every enabled dataset: the `zdb` inventory shows which blocks of
   which files are on the SSD; the rules (`min_age`, `min_size`,
   `max_size`, `pinned`, `snapshot_shared`) pick the files; open files
   are skipped, and so are files so small that ZFS keeps their data in
   the metadata on the SSD (`in_metadata`: no rewrite can move it);
4. moves the files in batches, each in a short tiering window;
5. runs the correction: files written by other programs during the
   windows go back to the SSD.

A file's age for `min_age` counts from its last change (ctime), which
also moves on metadata writes: extended attributes, ACLs, renames. On a
Samba share with macOS clients (`vfs objects = fruit streams_xattr`)
macOS writes metadata into files it opens or tags (streams such as
`AFP_AfpInfo`, `com.apple.lastuseddate#PS`); a file still on the SSD is
then young again and waits another `min_age`; reading alone changes
nothing. A file already on the HDDs stays there: a metadata write
brings nothing back.

It runs until the end of the schedule window (a running batch is
finished cleanly). Outside the window it does nothing unless `--now` is
given; then it runs as long as the window would. Without datasets in
the config (tiering off) it closes crashed windows on all pools, warns
that tiering is off and exits 0. While it runs, the
daemon skips its own run for this window.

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

- `--min-age DURATION` replaces `rules.min_age` of every dataset for this
  run only, also in the correction run, for example `2h`, `7d`, `1d12h`
  or `0`. Pinned files, the keep list of `move --target ssd` and the size
  rules still apply. The daemon always uses the config.
- `--emergency` runs one emergency run now, as the daemon does during
  the day when the SSD fills up: on every pool whose special vdev fill is
  above `emergency.stop_at`, the oldest files older than
  `emergency.min_age` (or `--min-age`) first, until the fill is below
  `stop_at`. It ignores `start_at`, the cooldown and `--now`, stops at the
  start of the next schedule window (inside one at its end), and counts as
  an emergency run for the daemon's cooldown.
- `--lock PATH` must be the same for every zfs-tierd of the host:
  recovery takes a mover holding another lock file for a crash.

## Examples

```
zfs-tierd run-once --now
zfs-tierd run-once --now --min-age 2h   # make room on the SSD now
zfs-tierd run-once --emergency
```

Preview a run first with `zfs-tierd dry-run` (same flags).

## What it changes

Only the location of file blocks: their contents, times and attributes
stay. During a window the dataset's `special_small_blocks` is 0 and the
old value is kept in the `zfs-tierd:window` property; both are restored
when the window closes. The night state (`night-POOL.jsonl` in the state
directory) records the moved files until the correction run is done, so
a crash in between is corrected at the next start.

Datasets on a pool that is not healthy (degraded, scrub or resilver
running, new errors) are skipped with a warning.

## Exit status

- 0: a clean run, nothing to move, the run stopped at the end of the
  schedule window, or pools were skipped for their health.
- 1: a dataset could not be processed or a `zfs rewrite` failed.
- 2: usage error or a start inside a container.
- 130 or 143: stopped by SIGINT or SIGTERM (the open window is closed
  first), unless an error was logged before (then 1).

## See also

[zfs-tierd dry-run](dry-run.md), [zfs-tierd daemon](daemon.md),
[zfs-tierd move](move.md), [zfs-tierd](README.md).
