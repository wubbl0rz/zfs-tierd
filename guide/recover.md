# zfs-tierd recover

<!-- BEGIN GENERATED synopsis: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Synopsis

```
zfs-tierd recover [FLAGS]
```
<!-- END GENERATED synopsis -->

## Description

`recover` closes tiering windows left open by a crash. While a window is
open, a dataset has `special_small_blocks=0` and every new write goes to
the HDDs. The value from before the window is kept in the dataset's
`zfs-tierd:window` property (the journal); recover restores it and
removes the journal.

You rarely need it: `run-once`, `move` and the daemon recover at their
start, the daemon every few minutes, and the systemd unit runs
`zfs-tierd recover` after the daemon stops (`ExecStopPost=`), even after
a crash.

recover does nothing while a mover holds the lock: its windows are
legitimate. A value someone set while the window was open is kept; only
the journal is removed.

## Scope

recover closes the windows on the pools of the config's datasets only.
With `--all`, or when the config cannot be read, it closes them on all
pools: crash safety never depends on a valid config. It reports pools it
cannot look into (not imported, suspended) and journals received with
`zfs receive` from another host; it never closes those (the warning
names the commands that do). A window on a pool that is not in the config
(a pool imported under another name after a crash) is a warning and is
not closed; `--all` closes it.

<!-- BEGIN GENERATED flags: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Flags

- `--all`: close windows on all pools, not only the config's
- `--lock PATH`: mover lock file (default: /run/zfs-tierd.lock)

Global flags: `--config`, `--state-dir`, `--log-format`, `--debug`, `--allow-unsafe-paths`; see [zfs-tierd](README.md).
<!-- END GENERATED flags -->

`--lock` must be the same for every zfs-tierd of the host: recover takes
a mover holding another lock file for a crash and closes its window.

## Examples

```
zfs-tierd recover
zfs-tierd recover --all
```

## Exit status

- 0: every window on the readable pools is closed, there was none, or a
  mover is running. A configured pool that is not imported is only a
  warning.
- 1: an imported pool cannot be read (suspended, faulted), a journal
  cannot be read, a window could not be closed, or a window stays open on
  a pool that is not in the config.
- 2: usage error or a start inside a container.

## See also

[zfs-tierd daemon](daemon.md), [zfs-tierd check](check.md),
[zfs-tierd](README.md).
