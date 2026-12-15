# zfs-tierd dry-run

<!-- BEGIN GENERATED synopsis: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Synopsis

```
zfs-tierd dry-run [FLAGS]
```
<!-- END GENERATED synopsis -->

## Description

`dry-run` plans every enabled dataset the way `run-once` does and shows
what a run would do now: per dataset how many files and bytes would move
to the HDDs, how many need a correction (back to the SSD) and how many
are skipped, and why. It takes the `zdb` inventory like a real run, so it
takes about as long as the planning of a night.

Very small files may have no data block at all: with compression, data
of up to about 112 bytes is stored inside the block pointer, with the
metadata on the SSD. No rewrite can move it, so these files stay on the
SSD for good. They count as skipped (`in metadata` in `-v`, `in_metadata`
in the log), and a line below the table names how many there are.
Empty files and files of holes only have no data on the SSD and are not
counted.

It takes no lock, opens no tiering window and changes nothing; it may
run while the daemon moves files. While a run holds the mover lock
(`--lock`), its open windows and night state are reported as a run in
progress, not as left by a crash, and its datasets are left out. It logs the same warnings as a night
(the findings of `check` included). Without datasets in the config
(tiering off) it only warns about that and exits 0.

<!-- BEGIN GENERATED flags: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Flags

- `--min-age DURATION`: min_age of every dataset, this run only (e.g. 2h, 7d, 0)
- `--emergency`: emergency run: oldest files of pools above stop_at
- `-v, --verbose`: list every file
- `--lock PATH`: mover lock file (default: /run/zfs-tierd.lock)

Global flags: `--config`, `--state-dir`, `--log-format`, `--debug`, `--allow-unsafe-paths`; see [zfs-tierd](README.md).
<!-- END GENERATED flags -->

## Flags in detail

- `--min-age DURATION` shows what `run-once --min-age` would move: it
  replaces `rules.min_age` of every dataset for this run only. Durations
  are written like in the config: `2h`, `7d`, `1d12h`, `0`.
- `--emergency` shows what `run-once --emergency` would move: for every
  pool whose special vdev fill is above `emergency.stop_at`, the oldest
  files first, up to the emergency budget. A real emergency run stops
  earlier, as soon as the fill is below `stop_at`. Pools below `stop_at`
  are reported as such.
- `-v` lists every file with its reason.

## Examples

```
zfs-tierd dry-run
zfs-tierd dry-run --min-age 2h -v
zfs-tierd dry-run --emergency
```

## Exit status

- 0: the plan is complete; skipped datasets and pools are warnings.
- 1: a dataset could not be planned, or the config cannot be read.
- 2: usage error or a start inside a container.
- 130 or 143: stopped by SIGINT or SIGTERM.

## See also

[zfs-tierd run-once](run-once.md), [zfs-tierd check](check.md),
[zfs-tierd](README.md).
