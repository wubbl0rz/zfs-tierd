# zfs-tierd recover

<!-- BEGIN GENERATED synopsis: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Synopsis

```
zfs-tierd recover [FLAGS]
```
<!-- END GENERATED synopsis -->

## Description

`recover` closes windows left open by a crash: it restores the
dataset's `special_small_blocks` from its `zfs-tierd:window` property.
While a window is open, all new writes go to the HDDs.

You rarely need it: `run-once`, `move` and the daemon recover at start,
the daemon also every few minutes, and the unit runs it after the
daemon stops. It does nothing while a zfs-tierd run is in progress. A
value set by hand during the window is kept.

<!-- BEGIN GENERATED flags: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Flags

- `--all`: close windows on all pools, not only the config's

Global flags: `--config`, `--state-dir`, `--log-format`, `--debug`, `--lock`, `--allow-unsafe-paths`, `--version`; see [zfs-tierd](README.md).
<!-- END GENERATED flags -->

## Scope

- Only the windows of the config's dataset trees; all pools with
  `--all` or when the config cannot be read.
- A window of zfs-tierd outside the trees is an error and stays open;
  `--all` closes it. zfs-tierd knows its windows by the night state:
  a configured dataset renamed (`zfs rename -u`) or its pool imported
  under another name while a window was open, or a dataset removed
  from the config.
- Any other journal (`zfs-tierd:window`) outside the trees, or an
  unreadable one in them, is a warning: anyone allowed to set user
  properties can write one. Its fix only removes it
  (`zfs inherit zfs-tierd:window DATASET`); an unreadable one on a
  configured dataset is an error with the steps to restore the value.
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
  zfs-tierd run is in progress (a configured pool not imported is a
  warning).
- 1: an imported pool or a window property cannot be read, a window
  could not be closed, or a window of zfs-tierd stays open outside the
  trees (the unit's `ExecStopPost` and the package removal show it).
- 2: usage error or a start inside a container.
- 129, 130 or 143: stopped by SIGHUP, SIGINT or SIGTERM.

## See also

[zfs-tierd daemon](daemon.md), [zfs-tierd check](check.md),
[zfs-tierd](README.md).
