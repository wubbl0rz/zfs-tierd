# zfs-tierd config

<!-- BEGIN GENERATED synopsis: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Synopsis

```
zfs-tierd config
zfs-tierd config add [FLAGS] DATASET ...
zfs-tierd config remove DATASET ...
zfs-tierd config edit
zfs-tierd config set [DATASET] KEY VALUE ...
```
<!-- END GENERATED synopsis -->

## Description

`config` shows the config, changes its list of datasets and edits it.
Start here.

- `zfs-tierd config`: show the config and the datasets that can be
  added. Writes nothing, never asks.
- `zfs-tierd config add DATASET ...`: add datasets; without a config,
  write one from the template.
- `zfs-tierd config remove DATASET ...`: remove datasets.
- `zfs-tierd config edit`: edit the config in an editor; save it only
  if it is valid.
- `zfs-tierd config set [DATASET] KEY VALUE ...`: change one option.

The options are described under Options below.

<!-- BEGIN GENERATED flags: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Flags

`config add`:

- `--yes`: do not ask

Global flags: `--config`, `--state-dir`, `--log-format`, `--debug`, `--allow-unsafe-paths`; see [zfs-tierd](README.md).
<!-- END GENERATED flags -->

## The overview

- the config's path and the global options in effect (defaults
  included), and the hooks that are set;
- a table of the configured datasets with their rules and TREE (its
  filesystems, or why it is no tree root any more, such as `missing`);
- the pool findings of `check`, if any;
- CAN BE ADDED: datasets in pools with a special vdev that are not
  configured. Ready ones first, then those that only lack
  `special_small_blocks` ("config add asks to set it"), then the others
  with reason and fix.

Tree roots can be added: filesystems with their own
`special_small_blocks` above 0, and children of a pool root that set
nothing. A filesystem that inherits the value is in its parent's tree;
a local 0 opts it out.

Without a config the overview says `no config yet (PATH)` and lists what
can be added. With `--log-format text` or `json` each item is a log
record.

## Adding datasets

`config add` adds the datasets with the default rules and their current
`ssd_value`; configured ones are skipped. If one is not ready, it prints
the reason and fix and writes nothing (exit 1).

If a dataset only lacks `special_small_blocks`, add shows the
`zfs set special_small_blocks=16M` commands, the children that join the
tree, and the zvols below with commands to exclude them (else their
writes stay on the SSD for good). Then it asks `Continue? [y/N]`;
`--yes` does not ask. Without a terminal and without `--yes`: exit 2.

16M sends every block of any recordsize to the SSD first. It is the only
ZFS change zfs-tierd makes outside the night's windows.

## Removing datasets

`config remove` removes the entries; a dataset not in the config is an
error and nothing is written. It never asks and never changes ZFS: new
writes still go to the SSD. Undo the SSD setting with the printed
`zfs inherit special_small_blocks DATASET`.

## Editing the config

`config edit` opens a copy of the config in an editor: `$SUDO_EDITOR`
(kept by `sudo`), else `$VISUAL`, else `$EDITOR` (split at spaces, no shell), else the first of `editor`,
`nano`, `vi`. Without a config the copy is the template. The copy is a
file next to the config, readable by root only.

After the editor exits:

- no changes: nothing is written;
- valid (the checks of the daemon when it loads the config): the copy
  replaces the config, which keeps its owner and mode;
- invalid: the errors are shown and it asks `What now? (e)dit again,
  (q)uit without saving [e]:`. Quit writes nothing (exit 1).

Datasets are not checked against ZFS: run `zfs-tierd check`, then
`systemctl reload zfs-tierd`.

A second `config edit` at the same time is refused. If the config
changed on disk while the editor was open (say by `config add`), it is
not overwritten: the message names the kept copy; merge it by hand.

It needs a terminal. Without one, edit the file directly, then run
`zfs-tierd check` (exit 2).

## Setting options

`config set KEY VALUE` changes a global option, `config set DATASET KEY
VALUE` an option of a configured dataset. KEY is the option's path in
the file:

- global: `schedule`; `batch.max_bytes`, `batch.max_seconds`,
  `batch.max_open_ratio`; `emergency.enabled`, `emergency.start_at`,
  `emergency.stop_at`, `emergency.min_age`, `emergency.cooldown`;
  `rewrite_flags.physical`, `rewrite_flags.skip_cloned`; `hooks.before`,
  `hooks.after`, `hooks.timeout`; `metrics.textfile_dir`;
- dataset: `enabled`, `ssd_value`, `rules.min_age`, `rules.min_size`,
  `rules.max_size`, `rules.pinned`, `rules.snapshot_shared`.

- `rules.pinned` takes one VALUE per pattern and writes them as a list;
  no VALUE empties it. Quote patterns with `*` for the shell.
- Only the option's value changes; a missing option is added at its
  place. A block list (`- pattern` lines) becomes a list on one line.
- The new config is checked like the daemon does it. An invalid value
  is an error naming the key and its form; nothing is written (exit 1).
  An unknown key exits 2 and names the keys it may mean.
- A dataset not in the config is an error: add it with `config add`.
- `ssd_value` only changes what `check` expects; set the property with
  `zfs set special_small_blocks=VALUE DATASET`.

## Writing the config

- A new config comes from the template: each option with a short
  comment and its default. The Debian package installs it with
  `datasets: []` (tiering off).
- An existing config is edited, not rewritten: only the `datasets:`
  list changes; a removed entry takes the comment lines above it.
  Other comments and the file mode stay.
- Each new entry gets a comment naming its tree when added; children
  created later join by themselves.
- `config set` edits the option's line the same way.
- No command reloads the daemon: run `check` and `run-once --dry-run`, then
  `systemctl reload zfs-tierd`.

## Options

Each option has a one-line comment in the file. The details:

- `schedule`: the mover stops at the window's end, after the running
  batch.
- `batch`: during a window other programs' writes go to the HDDs too;
  the correction run brings them back. Short batches keep this rare.
- `batch.max_seconds`: the batch size adapts to the measured speed; a
  rewrite still running 10 s past `max_seconds` is stopped.
- `batch.max_open_ratio`: 0.5 = after each batch a pause as long as the
  batch; 1 is faster but sends more foreign writes to the HDDs.
- `emergency`: checked every 5 minutes outside the window, against the
  SSD's data limit (its size less the 25 % kept for metadata). A normal
  run, oldest files first. On by default: a full SSD sends all new
  writes to the HDDs.
- `emergency.min_age`: replaces each dataset's `min_age`.
- `emergency.cooldown`: if runs are frequent, the SSD is too small, the
  night too short or `min_age` too long; `check` says so.
- `rewrite_flags.physical`: with `-P`, moved data is not sent again by
  incremental sends. Needs the pool feature `physical_rewrite`. Not used
  on encrypted datasets (it breaks `zfs send -w`); `on` refuses them.
- `rewrite_flags.skip_cloned`: `-C` needs the ZFS kernel module 2.4.5+.
  Without it, cloned blocks (`cp` clones by default on Debian 13) are
  copied apart and take space once per copy.
- `enabled: false`: skipped; crashed windows are still closed.
- `ssd_value`: 16M = every block of any recordsize lands on the SSD.
- `min_age`: from the last change (ctime). With 24h a file written at
  22:00 is 4 h old at 02:00 and moves a night later, so the SSD holds
  about two days of writes. 0 = move all every night; 7d keeps a week
  on the SSD.
- `pinned`: pinned blocks that reach the HDDs are brought back.
- `snapshot_shared`: `move` suits rolling snapshots: the snapshot keeps
  the old copy on the SSD until it is destroyed. `skip` keeps blocks
  older than the newest snapshot on the SSD; with daily snapshots the
  SSD fills up. Blocks shared with a clone's origin never move.

### Pinned patterns

Patterns as in `.gitignore`, relative to the dataset's mountpoint:

- `*.tmp`: that name in any directory;
- `cache/`: every directory named `cache`, with everything below it;
- `projects/current`: that file or directory, with everything below it;
- `*`, `?`, `[a-z]`, `**` as usual; no leading `/` or `./`, no `!`.

Child filesystems match by their path below the dataset. Matching is
case-insensitive on datasets with `casesensitivity` `insensitive` or
`mixed`. Every run logs the matches per pattern and warns if a pattern
with a `/` matches none.

## Hooks

`hooks.before` and `hooks.after` are scripts of your own, e.g. to send a
notification (ntfy, Gotify, mail). They run for every mover run:

- the daemon's nightly run and its emergency runs (one pair for all
  pools of an emergency check);
- `run-once`, also with `--emergency`.

Not for a dry run, `check`, `move`, `recover` or the daemon's
correction of an unfinished night at its start; not without datasets.

- `before`: once the run holds the mover lock and has read the config,
  before it changes anything.
- `after`: at the end, also after a failure or a stop (SIGTERM, Ctrl-C;
  then for at most 30 s). Not if zfs-tierd is killed.

A hook never stops or fails the run. A script that cannot run is
skipped; a non-zero exit, a timeout (its process group is killed) or a
start error is a warning; the run's exit status stays. Its stdout is
logged as INFO, its stderr as WARN, the first 20 lines or 4 KiB each.
`check` warns about a hook that would be skipped.

The script:

- an absolute path to an executable file with a `#!` line; no shell
  runs it;
- owned by root and not writable by others, nor any directory above it,
  like the config; `--allow-unsafe-paths` allows it with a warning;
- runs as root in `/`, stdin `/dev/null`, with zfs-tierd's environment
  less systemd's sockets and credentials and names with `SECRET`,
  `TOKEN`, `PASSWORD`, `PASSWD`, `CREDENTIAL` or ending in `_KEY`.

Variables of both hooks (lists one per line):

- `ZFS_TIERD_HOOK`: `before` or `after`;
- `ZFS_TIERD_KIND`: `night`, `emergency` or `manual` (run-once);
- `ZFS_TIERD_COMMAND`: `daemon` or `run-once`;
- `ZFS_TIERD_POOLS`: the pools of the run;
- `ZFS_TIERD_DATASETS`: the enabled datasets of those pools;
- `ZFS_TIERD_START`: start of the run, Unix seconds;
- `ZFS_TIERD_CONFIG`: path of the config.

Only `after`:

- `ZFS_TIERD_STATUS`: `ok`, `partial` (failed after moving files),
  `failed` or `stopped` (by a signal or the end of the schedule
  window); the result [status](status.md) shows;
- `ZFS_TIERD_EXIT_CODE`: `0` or `1`, run-once's exit status unless
  stopped;
- `ZFS_TIERD_MOVED_FILES`, `ZFS_TIERD_MOVED_BYTES`: moved to the HDDs;
- `ZFS_TIERD_CORRECTED_FILES`: brought back to the SSD;
- `ZFS_TIERD_SKIPPED_FILES`: files skipped;
- `ZFS_TIERD_WARNINGS`, `ZFS_TIERD_ERRORS`: WARN and ERROR lines of
  the run; a failed run has at least one error;
- `ZFS_TIERD_DURATION`: seconds.

Under `zfs-tierd.service` a hook has the unit's limits: no network,
no setuid programs (`sendmail` fails), no JIT. Send from a unit of its
own with `systemd-run`:

```
#!/bin/sh
# /usr/local/sbin/zfs-tierd-ntfy: report every run that is not ok.
[ "$ZFS_TIERD_HOOK" = after ] && [ "$ZFS_TIERD_STATUS" != ok ] || exit 0
msg="$ZFS_TIERD_KIND run $ZFS_TIERD_STATUS: $ZFS_TIERD_ERRORS errors"
exec systemd-run --quiet --collect \
  curl -fsS -m 30 -d "$msg" https://ntfy.sh/TOPIC
```

## Metrics

`metrics.textfile_dir` names the directory of node_exporter's textfile
collector (its `--collector.textfile.directory`). zfs-tierd then writes
`zfs_tierd.prom` there; Prometheus gets it through node_exporter, no
port of its own. `""` (the default) writes nothing.

When it is written:

- at the end of every mover run, after `runs.jsonl` (the runs that get
  the hooks, see above);
- after every fill check of the daemon outside the window (every
  5 minutes, only with `emergency.enabled: true`).

The file is replaced at once (a temporary file and a rename), mode
0644. The directory must exist and, like the state directory, be owned
by root and not writable by others, nor any directory above it;
`--allow-unsafe-paths` allows it with a warning. A file that cannot be
written is a warning, never a failure of the run; `check` reports it.

Debian's default, `/var/lib/prometheus/node-exporter`, fails this:
`/var/lib/prometheus` belongs to the user `prometheus`. Give
node_exporter a root-owned directory instead, e.g.
`ARGS="--collector.textfile.directory=/var/lib/node-exporter"` in
`/etc/default/prometheus-node-exporter`.

All metrics are gauges. Run metrics have the label `kind` (`night`,
`emergency`, `manual`) and describe the last run of that kind:

- `zfs_tierd_last_run_timestamp_seconds`: its end, Unix time;
- `zfs_tierd_last_run_duration_seconds`;
- `zfs_tierd_last_run_result`: one series per `result` (`ok`,
  `partial`, `failed`, `stopped`, as [status](status.md) shows them),
  1 for the run's result, 0 for the others;
- `zfs_tierd_last_run_moved_files`, `zfs_tierd_last_run_moved_bytes`:
  moved to the HDDs;
- `zfs_tierd_last_run_corrected_files`: brought back to the SSD;
- `zfs_tierd_last_run_skipped_files`;
- `zfs_tierd_last_run_warnings`, `zfs_tierd_last_run_errors`: WARN and
  ERROR lines of the run.

Pool metrics have the label `pool`:

- `zfs_tierd_ssd_used_bytes`, `zfs_tierd_ssd_data_limit_bytes`: the
  SSD fill and its data limit when the file was written; missing if
  the fill could not be read;
- `zfs_tierd_ssd_full_days`: days until the fill after the nightly runs
  reaches the data limit (`FULL IN` of `status`); only when known, 0
  when full;
- `zfs_tierd_emergency_runs_7d`: emergency runs in the last 7 days.

`zfs_tierd_build_info{version}` is always 1. node_exporter's own
`node_textfile_mtime_seconds` tells when the file was written last.
Example alert: `zfs_tierd_last_run_result{kind="night",result="ok"} == 0`.

## Examples

```
zfs-tierd config
zfs-tierd config add tank/data
zfs-tierd config add --yes tank/vm   # also set special_small_blocks
zfs-tierd config remove tank/old
zfs-tierd config edit
EDITOR=vim zfs-tierd config edit
zfs-tierd config set schedule 01:00-05:00
zfs-tierd config set tank/data rules.min_age 7d
zfs-tierd config set tank/data rules.pinned "*.iso" cache/
zfs-tierd config set tank/data rules.pinned   # no pinned files
zfs-tierd --config /etc/zfs-tierd/config.yaml config add tank/data
```

## What it changes

`add` and `remove` change only the `datasets:` list of the config;
`add` also sets `special_small_blocks` after asking. `edit` replaces the
config with the edited copy, `set` changes one option; neither changes
ZFS.

## Exit status

- 0: success, also when nothing had to change.
- 1: a dataset is not ready or not in the config, a value is invalid,
  the answer was no, `edit` quit without saving or refused (another
  edit, config changed meanwhile), or an error; the config stays as it
  was.
- 2: usage error (also an unknown key of `set`), a question without a
  terminal (pass `--yes`), `edit` without a terminal, or a start inside
  a container.

## See also

[zfs-tierd check](check.md), [zfs-tierd run-once](run-once.md),
[zfs-tierd](README.md).
