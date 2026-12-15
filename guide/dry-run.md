# zfs-tierd dry-run

<!-- BEGIN GENERATED synopsis: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Synopsis

```
zfs-tierd dry-run [FLAGS]
```
<!-- END GENERATED synopsis -->

## Description

`dry-run` plans every enabled dataset like `run-once` and shows what a
run would do now: per dataset the files and bytes to move to the HDDs,
to correct back to the SSD, and skipped, with the reason. It takes as
long as a night's planning (`zdb` inventory).

It changes nothing, takes no lock and may run while the daemon moves
files; datasets of a running run are left out. It logs the same
warnings as a night, `check`'s findings included.

Files of up to about 112 bytes may be stored inside the metadata on
the SSD; no rewrite can move them. They count as skipped
(`in_metadata`), with a line below the table.

<!-- BEGIN GENERATED flags: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Flags

- `--min-age DURATION`: min_age of every dataset, this run only (e.g. 2h, 7d, 0)
- `--emergency`: emergency run: oldest files of pools above stop_at
- `-v, --verbose`: list every file
- `--lock PATH`: mover lock file (default: /run/zfs-tierd.lock)

Global flags: `--config`, `--state-dir`, `--log-format`, `--debug`, `--allow-unsafe-paths`; see [zfs-tierd](README.md).
<!-- END GENERATED flags -->

## Flags in detail

- `--min-age DURATION`: what `run-once --min-age` would move.
- `--emergency`: what `run-once --emergency` would move on pools above
  `emergency.stop_at`, oldest files first. A real run stops earlier,
  once the fill is below `stop_at`.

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
