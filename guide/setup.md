# zfs-tierd setup

<!-- BEGIN GENERATED synopsis: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Synopsis

```
zfs-tierd setup [FLAGS] [DATASET ...]
```
<!-- END GENERATED synopsis -->

## Description

`setup` creates the config (`config.yaml`) or edits its list of datasets.
Run it first, and again whenever you want to add or drop a dataset.

Without arguments it looks at every pool with a special vdev, prints the
pool findings of `check`, and shows a checklist of the datasets that can
be tiered:

- Datasets ready for tiering. With an existing config the configured ones
  are selected; without one all ready ones are, except pool roots
  (tiering a whole pool is rarely meant).
- Configured datasets that are missing, no longer a tree root or not
  ready are listed selected, with a note. Deselect them to drop them.
- "not ready, select to set up": datasets whose only problem is a
  missing or too small `special_small_blocks`. Selecting one makes setup
  run `zfs set special_small_blocks=16M DATASET` after you confirm.

Below the checklist setup lists the datasets it cannot offer, with the
reason and the command that fixes it (locked, not mounted, an open
tiering window, and so on).

Keys: up/down or j/k move, space toggles, `a` toggles all, enter
confirms, q, Esc or Ctrl-C abort without writing anything.

Datasets given as arguments are added without a checklist. Only ready
datasets are accepted; for any other one setup prints the reason and the
fix and writes nothing.

<!-- BEGIN GENERATED flags: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Flags

- `--yes`: do not ask

Global flags: `--config`, `--state-dir`, `--log-format`, `--debug`, `--allow-unsafe-paths`; see [zfs-tierd](README.md).
<!-- END GENERATED flags -->

## Writing the config

A new config is written from the template: every option has a comment
that explains it. An existing config is edited, not rewritten: only the
`datasets:` list changes. New entries get the default rules; deselected
entries are removed together with the comment lines right above them.
Everything else, comments included, stays as it is.

Each entry gets a comment with its tree at setup time (the dataset and
the child filesystems that inherit its `special_small_blocks`). Children
created later join the tree by themselves.

The default config of the Debian package (tiering off: nothing but an
empty `datasets:` list) counts as no config: setup replaces it with the
template. If no dataset is ready, it stays as it is.

After writing, setup prints what changed and the next steps. A running
daemon reads the change after `systemctl reload zfs-tierd`; setup does
not reload it, so the new config can pass `check` and `dry-run` first.

## Changes to ZFS

The only ZFS change setup ever makes is `special_small_blocks=16M` on the
datasets you selected under "not ready, select to set up". Before it
runs anything it shows:

- the `zfs set` commands it will run,
- the child filesystems that join each tree,
- zvols below that would inherit the value (their writes would stay on
  the SSD for good), with the commands to exclude them first,

and asks `Continue? [y/N]`. Only `y` or `yes` runs the commands and
writes the config; anything else writes nothing (exit 1).

Deselecting a dataset never changes ZFS: setup prints the command that
undoes the SSD setting (`zfs inherit special_small_blocks DATASET`)
instead. Datasets given as arguments never change ZFS either.

## Without a terminal, or with --yes

The checklist is a question and needs a terminal on stdin and stdout
(and the default output, not `--log-format text` or `json`). Without
one, setup needs `--yes` or dataset names; otherwise it stops with exit
2 and says so. With `--yes` (on a terminal too):

- no config yet: setup writes one with the ready datasets that the
  checklist would preselect, and lists the others with the reason. If
  none is ready, it writes the placeholder `tank/data` and warns.
- a config exists: it stays unchanged (exit 0). Name datasets to add
  them.

With `--yes` setup never changes ZFS.

## Examples

Pick the datasets from the checklist:

```
zfs-tierd setup
```

Take every ready dataset without asking (scripts):

```
zfs-tierd setup --yes
```

Add one dataset without the checklist:

```
zfs-tierd setup tank/data
```

Write a config somewhere else:

```
zfs-tierd --config /etc/zfs-tierd/config.yaml setup tank/data
```

## Exit status

- 0: the config was written or updated, or nothing had to change.
- 1: aborted, nothing selected, a dataset given as argument is not
  ready, or an error (the config stays as it was).
- 2: usage error or a start inside a container.

## See also

[zfs-tierd check](check.md), [zfs-tierd dry-run](dry-run.md),
[zfs-tierd](README.md).
