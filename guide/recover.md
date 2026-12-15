# zfs-tierd recover

<!-- BEGIN GENERATED synopsis: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Synopsis

```
zfs-tierd recover [FLAGS]
```
<!-- END GENERATED synopsis -->

## Description

`recover` closes tiering windows left open by a crash: it restores the
dataset's `special_small_blocks` from its `zfs-tierd:window` property.
While a window is open, all new writes go to the HDDs.

You rarely need it: `run-once`, `move` and the daemon recover at start,
the daemon also every few minutes, and the unit runs it after the
daemon stops. It does nothing while a mover holds the lock. A value set
by hand during the window is kept.

<!-- BEGIN GENERATED flags: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Flags

- `--all`: close windows on all pools, not only the config's
- `--lock PATH`: mover lock file (default: /run/zfs-tierd.lock)

Global flags: `--config`, `--state-dir`, `--log-format`, `--debug`, `--allow-unsafe-paths`; see [zfs-tierd](README.md).
<!-- END GENERATED flags -->

`--lock` must be the same for every zfs-tierd on the host: recover
takes a mover with another lock file for a crash.

## Scope

- Only the pools of the config's datasets; all pools with `--all` or
  when the config cannot be read.
- A window on a pool not in the config (say, imported under another
  name) is a warning; `--all` closes it.
- Pools it cannot read and windows received from another host are
  reported, never closed; the warning names the fix.

## Examples

```
zfs-tierd recover
zfs-tierd recover --all
```

## What it changes

Only `special_small_blocks` and the `zfs-tierd:window` property of
datasets with an open window.

## Exit status

- 0: every window on the readable pools is closed, there was none, or a
  mover is running (a configured pool not imported is a warning).
- 1: an imported pool or a window property cannot be read, a window
  could not be closed, or one stays open on a pool not in the config.
- 2: usage error or a start inside a container.

## See also

[zfs-tierd daemon](daemon.md), [zfs-tierd check](check.md),
[zfs-tierd](README.md).
