# zfs-tierd config

<!-- BEGIN GENERATED synopsis: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Synopsis

```
zfs-tierd config [FLAGS]
zfs-tierd config edit
zfs-tierd config get [DATASET] KEY
zfs-tierd config set [DATASET] KEY VALUE ...
```
<!-- END GENERATED synopsis -->

## Description

`config` says how datasets are tiered: it shows the config, edits it and
sets its options. Which datasets are tiered is
[dataset](dataset.md).

- `zfs-tierd config`: show the config's path, the global options in
  effect and the hooks. Writes nothing, never asks.
- `zfs-tierd config edit`: edit the config in an editor; save it only
  if it is valid.
- `zfs-tierd config get [DATASET] KEY`: print one option's value, for
  scripts.
- `zfs-tierd config set [DATASET] KEY VALUE ...`: change one option.

The options are described under Options below.

<!-- BEGIN GENERATED flags: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Flags

`config`:

- `--json`: print one JSON document for scripts

Global flags: `--config`, `--state-dir`, `--log-format`, `--debug`, `--lock`, `--allow-unsafe-paths`, `--version`; see [zfs-tierd](README.md).
<!-- END GENERATED flags -->

## The file

One YAML file: `config.yaml` next to the binary, or the path the build
set (the Debian package: `/etc/zfs-tierd/config.yaml`). `zfs-tierd
config` shows the path in use; `--config PATH` names another.

The global options come first, the datasets last. `dataset add` and
`dataset remove` change the `datasets` list; `config edit` and `config
set` change the rest. Each option has a one-line comment in the file and
is described under Options below. The layout, without the comments:

<!-- BEGIN GENERATED file: go test ./cmd/zfs-tierd -run TestGuides -update -->
```yaml
schedule: "02:00-06:00"

batch:
  max_bytes: 512M
  max_seconds: 5
  max_open_ratio: 0.5

emergency:
  enabled: true
  start_at: 90%
  stop_at: 75%
  min_age: 1h
  cooldown: 2h

rewrite_flags:
  physical: auto

hooks:
  before: ""
  after: ""
  timeout: 60s

metrics:
  listen: ""

datasets:
  - name: tank/data
    enabled: true
    ssd_value: 16M
    rules:
      min_age: 24h
      min_size: 0
      max_size: 0
      pinned: ["*.tmp", "*.part"]
      snapshot_shared: move
      clone_shared: move
```
<!-- END GENERATED file -->

## The overview

- the config's path;
- the global options in effect, defaults included;
- the hooks that are set, and the metrics address if set;
- a `datasets` line: how many there are and their names, or `none` with
  `zfs-tierd dataset add DATASET` below.

It does not look at ZFS. Without a config it says `no config yet: PATH`
with `zfs-tierd dataset` below. With `--log-format text` or `json` each
item is a log record.

## JSON

`config --json` prints the overview as one JSON document on stdout, for
scripts; `config edit`, `get` and `set` have no `--json`. The values
are those in effect, defaults included. Sizes are bytes, times RFC 3339 with the offset, durations seconds,
percentages numbers; a value that is not known is `null`, an empty
list `[]`. The document is one line; shown indented here. Logs
(warnings and errors only) go to stderr. `version` is 1; it changes only
when a field is renamed, removed or changes its meaning. When the
command stops before it has an answer (the config cannot be read, a
signal), stdout stays empty; the exit status is the same as without
`--json`.

```json
{
  "version": 1,
  "time": "2026-12-16T21:04:00+01:00",
  "path": "/etc/zfs-tierd/config.yaml",
  "exists": true,
  "schedule": "02:00-06:00",
  "batch": {
    "max_bytes": 536870912,
    "max_seconds": 5,
    "max_open_ratio": 0.5
  },
  "emergency": {
    "enabled": true,
    "start_at_percent": 90,
    "stop_at_percent": 75,
    "min_age_seconds": 3600,
    "cooldown_seconds": 7200
  },
  "rewrite_flags": {
    "physical": "auto"
  },
  "hooks": {
    "before": null,
    "after": "/usr/local/sbin/zfs-tierd-ntfy",
    "timeout_seconds": 60
  },
  "metrics": {
    "listen": "127.0.0.1:9567"
  },
  "datasets": ["tank/data", "tank/media"]
}
```

- `path`; `exists` false without a config: then every option is
  `null` and `datasets` is `[]`.
- `schedule`; `batch`, `emergency`, `rewrite_flags`, `hooks`,
  `metrics`: the options of the same name (see [Options](#options)),
  `emergency` also when it is off; `hooks.before`, `hooks.after` and
  `metrics.listen` are `null` if not set.
- `datasets`: the names in config order, `[]` if tiering is off. Their
  rules: [dataset --json](dataset.md#json).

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

Datasets are not checked against ZFS: run `zfs-tierd check`. The daemon
reads the saved config at once.

A second `config edit` at the same time is refused. If the config
changed on disk while the editor was open (say by `dataset add`), it is
not overwritten: the message names the kept copy; merge it by hand.

It needs a terminal (exit 2 without one): use `config set` instead, or
edit the file directly and run `zfs-tierd check`. Without any of these
editors it fails (exit 1): set `EDITOR`.

## Getting an option

`config get KEY` prints the value of a global option in effect,
`config get DATASET KEY` one of a configured dataset; the keys are
those of `config set` below. For scripts: the bare value, alone on a
line, as `config` and `config set` show it, defaults included.

```
$ zfs-tierd config get schedule
02:00-06:00
$ zfs-tierd config get tank/data rules.min_age
24h
```

- A list (`rules.pinned`) prints one item per line.
- An option without a value or default (`hooks.before`) prints
  nothing; the exit status is 0.
- A dataset not in the config is an error (exit 1); an unknown key
  exits 2 and names the keys it may mean.
- DATASET may be given as its mountpoint, like for `config set`.

## Setting options

`config set KEY VALUE` changes a global option, `config set DATASET KEY
VALUE` an option of a configured dataset. KEY is the option's path in
the file:

- global: `schedule`; `batch.max_bytes`, `batch.max_seconds`,
  `batch.max_open_ratio`; `emergency.enabled`, `emergency.start_at`,
  `emergency.stop_at`, `emergency.min_age`, `emergency.cooldown`;
  `rewrite_flags.physical`; `hooks.before`, `hooks.after`,
  `hooks.timeout`; `metrics.listen`;
- dataset: `enabled`, `ssd_value`, `rules.min_age`, `rules.min_size`,
  `rules.max_size`, `rules.pinned`, `rules.snapshot_shared`,
  `rules.clone_shared`.

- `rules.pinned` takes one VALUE per pattern and writes them as a list;
  no VALUE empties it. Quote patterns with `*` for the shell.
- A size takes the form of `zfs set`: `512M`, `1.5G`, `4096`.
- A switch (`enabled`, `emergency.enabled`) takes `yes` or `no`, also
  `true`/`false` or `on`/`off`; the file gets `true` or `false`.
- Only the option's value changes; a missing option is added at its
  place. A block list (`- pattern` lines) becomes a list on one line.
- The new config is checked like the daemon does it. An invalid value
  is an error naming the key and its form; nothing is written (exit 1).
  An unknown key exits 2 and names the keys it may mean.
- It prints the old and the new value:

  ```
  schedule: 02:00-06:00 → 01:00-05:00
  ```

  An option not set before shows its default, or `(unset)`.
- A dataset not in the config is an error: add it with `dataset add`.
- DATASET may be given as its mountpoint; see [dataset](dataset.md).
- `ssd_value` only changes what `check` expects; set the property with
  `zfs set special_small_blocks=VALUE DATASET`.

## Writing the config

- `config set` edits the option's line, not the file: other comments
  and the file mode stay.
- Without a config, `config edit` starts from the template: each option
  with a short comment and its default.
- Commands that change the config (`config set`, `config edit` when it
  saves, `dataset add`, `dataset remove`) take turns: run at the same
  time, each applies on top of the one before. One that waits more
  than 10 seconds (another is still asking a question) writes nothing
  and names the command to run again (exit 1); `config edit` keeps its
  copy.
- The daemon reads the config at once after these commands; no
  `systemctl reload` needed. Edited another way (an editor, Ansible):
  run `systemctl reload zfs-tierd` (see
  [daemon](daemon.md#config-changes)). Run `check` and
  `run-once --dry-run` to see what it will do.

## Options

Each option has a one-line comment in the file. The details:

- Sizes (`batch.max_bytes`, `ssd_value`, `rules.min_size`,
  `rules.max_size`) are written as for `zfs set`: bytes (`4096`) or a
  number with `K`, `M`, `G`, `T`, `P` or `E` (`512M`, `1.5G`). `512MiB`
  or `512 MB` is an error that names the form to write.
- `schedule`: the mover stops at the schedule's end, after the running
  batch.
- `batch`: during a window other programs' writes go to the HDDs too;
  the correction run brings them back. Short batches keep this rare.
- `batch.max_seconds`: the batch size adapts to the measured speed; a
  rewrite still running 10 s past `max_seconds` is stopped.
- `batch.max_open_ratio`: 0.5 = after each batch a pause as long as the
  batch; 1 is faster but sends more foreign writes to the HDDs.
- `emergency`: checked every 5 minutes outside the schedule, against the
  SSD's data limit (its size less the 25% kept for metadata). A normal
  run, oldest files first. On by default: a full SSD sends all new
  writes to the HDDs.
- `emergency.min_age`: replaces each dataset's `min_age`.
- `emergency.cooldown`: if runs are frequent, the SSD is too small, the
  night too short or `min_age` too long; `check` says so.
- `rewrite_flags.physical`: with `-P`, moved data is not sent again by
  incremental sends. Needs the pool feature `physical_rewrite`. Not used
  on encrypted datasets (it breaks `zfs send -w`); `on` refuses them.
- `metrics.listen`: `HOST:PORT` where the daemon serves Prometheus
  metrics at `/metrics`, e.g. `127.0.0.1:9567`; `""` (the default)
  serves none. Another address applies with the config, no restart.
  For a Prometheus on another host `0.0.0.0:9567` (IPv4), `[::]:9567`
  (IPv6 and IPv4) or a host IP; see
  [daemon](daemon.md#metrics).
- `enabled: false`: skipped; crashed windows are still closed.
- `ssd_value`: 16M = every block of any recordsize lands on the SSD.
- `min_age`: from the newest of creation and modification time. With
  24h a file written at 22:00 is 4 h old at 02:00 and moves a night
  later, so the SSD holds about two days of writes. 0 = move all every
  night; 7d keeps a week on the SSD. Renaming, moving within the
  dataset, `chmod` or `chown` do not make a file young; a copy
  (`cp -a`, `rsync -a`) is a new file and is young. Samba with
  `streams_xattr` (macOS clients) sets the modification time when a
  client writes Finder info, tags or the last-used date: such a file
  counts as modified; a plain xattr does not. A time in the future
  counts as old.
- `pinned`: pinned blocks that reach the HDDs are brought back, as
  for the pins of [`zfs-tierd pin`](pin.md).
- `snapshot_shared`: `move` suits rolling snapshots: the snapshot keeps
  the old copy on the SSD until it is destroyed. `skip` keeps blocks
  older than the newest snapshot on the SSD; with daily snapshots the
  SSD fills up. Blocks shared with a clone's origin never move.
- `clone_shared`: for block-cloned data (`cp` clones by default on
  Debian 13). `move` (the default) moves it: each file gets its own
  copy on the HDDs, so the space the clones saved is used again; the
  space guard counts it. `skip` keeps it on the SSD, shared; a file
  moves by its other blocks. zfs-tierd never passes `zfs rewrite -C`:
  it would also keep unshared files next to a clone on the SSD.

### Pinned patterns

Patterns as in `.gitignore`, relative to the dataset's mountpoint:

- `*.tmp`: that name in any directory;
- `cache/`: every directory named `cache`, with everything below it;
- `projects/current`: that file or directory, with everything below it;
- `*`, `?`, `[a-z]`, `**` as usual; no leading `/` or `./`, no `!`.

For single files and directories, [`zfs-tierd pin`](pin.md) needs no
pattern; [`zfs-tierd pins`](pins.md) lists the patterns and the pins.

Child filesystems match by their path below the dataset. Matching is
case-insensitive on datasets with `casesensitivity` `insensitive` or
`mixed`. Every run (and `check --full`) warns if a pattern with a `/`
matches no file, and notes the other patterns that match none.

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
logged as INFO, its stderr as WARN, the first 20 lines or 4K each.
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
- `ZFS_TIERD_KIND`: `night`, `emergency` or `manual` (run-once), as
  `run=` in the log;
- `ZFS_TIERD_COMMAND`: `daemon` or `run-once`;
- `ZFS_TIERD_POOLS`: the pools of the run;
- `ZFS_TIERD_DATASETS`: the enabled datasets of those pools;
- `ZFS_TIERD_START`: start of the run, Unix seconds;
- `ZFS_TIERD_CONFIG`: path of the config.

Only `after`:

- `ZFS_TIERD_STATUS`: `ok`, `partial` (failed after moving files),
  `failed` or `stopped` (by a signal or the end of the schedule); the
  result [status](status.md) shows;
- `ZFS_TIERD_EXIT_CODE`: `0` or `1`, run-once's exit status unless
  stopped;
- `ZFS_TIERD_MOVED_FILES`, `ZFS_TIERD_MOVED_BYTES`: moved to the HDDs;
- `ZFS_TIERD_TO_SSD_FILES`: brought back to the SSD;
- `ZFS_TIERD_SKIPPED_FILES`: files skipped;
- `ZFS_TIERD_WARNINGS`, `ZFS_TIERD_ERRORS`: WARN and ERROR lines of
  the run; a failed run has at least one error;
- `ZFS_TIERD_DURATION`: seconds.

Under `zfs-tierd.service` a hook has the unit's limits: no setuid
programs (`sendmail` fails), no JIT. Send from a unit of its own with
`systemd-run`:

```
#!/bin/sh
# /usr/local/sbin/zfs-tierd-ntfy: report every run that is not ok.
[ "$ZFS_TIERD_HOOK" = after ] && [ "$ZFS_TIERD_STATUS" != ok ] || exit 0
msg="$ZFS_TIERD_KIND run $ZFS_TIERD_STATUS: $ZFS_TIERD_ERRORS errors"
exec systemd-run --quiet --collect \
  curl -fsS -m 30 -d "$msg" https://ntfy.sh/TOPIC
```

## Examples

```
zfs-tierd config
zfs-tierd config --json | jq '.emergency'
zfs-tierd config edit
EDITOR=vim zfs-tierd config edit
zfs-tierd config get schedule
zfs-tierd config get tank/data rules.min_age
zfs-tierd config set schedule 01:00-05:00
zfs-tierd config set tank/data rules.min_age 7d
zfs-tierd config set tank/data rules.pinned "*.iso" cache/
zfs-tierd config set tank/data rules.pinned   # no pinned files
zfs-tierd --config /etc/zfs-tierd/config.yaml config set schedule 01:00-05:00
```

## What it changes

`edit` replaces the config with the edited copy, `set` changes one
option; neither changes ZFS. `get` changes nothing.

## Exit status

- 0: success, also when nothing had to change.
- 1: a value is invalid, a dataset is not in the config (also for
  `get`), there is no config or it is invalid (`get`), `edit` quit
  without saving or was refused (another edit, config changed
  meanwhile), or an error; the config stays as it was.
- 2: usage error (also an unknown key of `get` or `set`), `edit` without a
  terminal, or a start inside a container.
- 129, 130 or 143: stopped by SIGHUP, SIGINT or SIGTERM.

## See also

[zfs-tierd dataset](dataset.md), [zfs-tierd check](check.md),
[zfs-tierd run-once](run-once.md), [zfs-tierd](README.md).
