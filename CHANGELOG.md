# Changelog

## Unreleased

## 0.1.0-beta.3 - 2026-12-19

- New commands `pin`, `unpin` and `pins`: `pin PATH` moves files and
  directories to the SSD now (like `move --to ssd`) and keeps them
  there until `unpin PATH`, which moves nothing and leaves them to the
  nightly rules. `pins` lists the pins and the paths kept by
  `move --to ssd` with where their files were at the last run, and the
  `rules.pinned` patterns; `--json` too. A pin is an entry of the keep
  list without expiry (`"pinned": true`); lists written before load as
  they were.
- The nights skip pinned files with their own reason, `pinned on SSD`
  (`pinned_on_ssd`); `status` shows `pinned on SSD:` apart from
  `kept on SSD:` (`--json`: `pinned_on_ssd`), `explain` names the pin.
  The correction run of a night brings the blocks of a pin that
  reached the HDDs back, like those of `rules.pinned` (same SSD data
  limit, log lines and counters); `pinned files do not fit on the SSD`
  counts the pins too, in the nights and in `check --full`.
- Runs that hold the mover lock (nights, `run-once`, emergency runs)
  remove keep entries and pins whose file or directory is gone, or
  whose filesystem is destroyed (`pinned path gone: pin removed`,
  `kept path gone: entry removed`, INFO), and record the path after a
  `mv` and where the files are. A pinned file replaced by a new file at
  its path (an editor saving by rename, `rsync` without `--inplace`)
  keeps its pin: it moves to the new file (`pinned file replaced: pin
  moved to the new file`, INFO), which that night already plans as
  pinned (not moved to the HDDs; `run-once --dry-run` and `explain`
  show it pinned).
- `move --to ssd` of a pinned target keeps the pin. `move --to hdd`
  of a pinned target, a path inside a pin or one holding a pin is an
  error (exit 1, also with `--dry-run`) naming `zfs-tierd unpin`;
  nothing moves.
- Prometheus metrics: with `metrics.listen` set (e.g. `127.0.0.1:9567`,
  `0.0.0.0:9567` for a remote Prometheus; off by default) the daemon
  serves `/metrics`: SSD and HDD fill, the SSD forecast, the data of
  each dataset on SSD and HDDs, the last run of each kind, files and
  bytes moved and emergency runs as counters (`to_ssd` with the
  corrections of unfinished nights, also at the daemon's start, and of
  filesystems back since a night), skipped files, problems,
  open windows and the keep list. A scrape runs what `status` runs and
  wakes no disk; answers are reused for 10 s. It serves at most 8
  connections at once, one request each; `0.0.0.0` is IPv4 only,
  `[::]` IPv6 and IPv4. A changed address applies
  with the config; one the daemon cannot use is an error in its log,
  retried every 30 s, shown by `status`, an error in `check` and a
  warning in `run-once` and the dry run. The counters live in
  `metrics-totals.json` in the state directory. `status` and `config`
  show the address, `config --json` has `metrics.listen`,
  `status --json` has `metrics` (address, URL, served, error);
  `status --short` says `metrics not served` while the daemon cannot
  listen.
- `zfs-tierd.service`: no `PrivateNetwork=` any more; IP sockets are
  allowed for the metrics endpoint, so hooks have the network too.
- The daemon no longer looks at its config file every minute.
  `config edit`, `config set`, `dataset add` and `dataset remove` make
  it read the config at once (SIGHUP to the daemon that reads that
  file); no reload needed after them. Edited another way (an editor,
  Ansible): `systemctl reload zfs-tierd`. Until then `status`
  (`running, config changed since read`; `--short`: `config changed`;
  `--json`: `daemon.config_changed`), `check`, `run-once` (also with
  `--dry-run`) and the nightly run warn
  `config changed since the daemon read it` with that fix. The daemon
  records the file it read in `zfs-tierd-config.json` next to its lock
  (was `zfs-tierd-config-invalid.json`, only while invalid).
  A path through a symlink to the same file counts as that file.
- The reload log names what changed: `config reloaded changes=N`, then
  one `config changed` record per option (`option=`, `old=`, `new=`,
  `dataset=` for a dataset's option) and per dataset added or removed
  (`change=added`/`removed`).

- `move --to ssd` and `pin` with several targets: a target whose files
  the space guard cut entirely no longer gets a keep entry or pin when
  it is not the first target.
- Files next to a block clone (`cp --reflink`, `cp` on Debian 13) move
  to the HDDs again. `zfs rewrite -C` (used with a ZFS 2.4.5 kernel
  module) skips every block in a 16 MiB range of the special vdev that
  holds a cloned block, so unshared files there stayed on the SSD while
  the run counted them as moved, and every night tried again.
  zfs-tierd no longer passes `-C`: the plan leaves the cloned blocks
  out itself (block reference table) and rewrites a file by its other
  ranges; a file with only cloned blocks on the SSD is skipped
  `block_cloned` as before (with `clone_shared: skip`). The no-effect
  check runs with `skip` too.
- Changed: the global `rewrite_flags.skip_cloned` is replaced by the
  dataset rule `rules.clone_shared: move|skip`. `move` (the default)
  moves block-cloned data, each file with its own copy on the HDDs
  (the space guard counts it); `skip` keeps it on the SSD. A config
  with `skip_cloned` fails to load (unknown field). It works with every
  supported ZFS; `check` no longer reports `skip_cloned is on, but zfs
  rewrite -C needs ZFS 2.4.5`. `config`, `dataset` and their `--json`
  show `clone_shared` per dataset (`CLONE_SHARED` column) instead of
  `skip_cloned`; the `config` log record loses `rewrite_skip_cloned`,
  the `rewrite available` and `rewrite mode` log lines lose
  `skip_cloned_C`. If the block reference table cannot be read, the
  datasets with `skip` are skipped tonight (error); those with `move`
  go on (warning). `check` and the plan note block clones per setting:
  `block clones in the pool: moves copy them apart on the HDDs` or
  `block clones in the pool: kept on the SSD`, naming the datasets.
- Changed: `min_age` counts from the newest of a file's creation and
  modification time (its age), not from its ctime. `mv`, `chmod`,
  `chown`, links and xattrs no longer make a file young again; a copy
  (`cp -a`, `rsync -a`) is still young. Where the filesystem reports no
  creation time the ctime counts as before. The moves of a night and an
  emergency run go oldest age first. An age more than 5 minutes ahead
  of the clock counts as old: the warning is now
  `files created or modified in the future: treated as old` (nights,
  dry run, `check --full`); a ctime in the future alone gives none.
  `explain` says `young, created ...` or `young, modified ...`;
  `explain --json` has `age` and `age_from`. Detecting changes (files
  changed since the inventory, before a batch, since the first window)
  stays on the ctime.

- Guide and man pages: every command's exit status names 129, 130 and
  143 (stopped by SIGHUP, SIGINT, SIGTERM); `zfs-tierd` lists the files
  next to the config and in `/run` and the commands with `--json`;
  `status` describes the `--days` table; `daemon` names its warning
  without datasets; `completion` names the keys of `config get`/`set`.

- `explain` of a file whose creation or modification time lies in the
  future says so: `age  modified Tue 1 Jan 2030 00:00, in the future:
  treated as old`; `explain --json` has `age_future`.
- `move --to ssd` of a pinned target (also with `--until`) says
  `pinned on SSD: stays until zfs-tierd unpin` in its overview instead
  of `kept on SSD until ...`; the pin stays as before.
- `move --dry-run` and `pin --dry-run` while another run has a window
  open on the dataset: `another zfs-tierd run is in progress: not
  planned` (exit 1, no overview) instead of `window still open` with
  the fix `zfs-tierd recover`.
- `dataset remove` of a dataset in a window of a run in progress:
  `window of the run in progress` with the `zfs inherit` to run after
  it, instead of a warning with the fix `zfs-tierd recover --all`.
- Metrics: a client that sends no request within 1 s (was 5 s) loses its
  connection, so a few idle connections no longer delay a scrape past
  Prometheus' 10 s timeout.
- The daemon restarted in the schedule after that night's run finished
  (a package upgrade) waits for the next night instead of running the
  night again; it reads the run history. A night stopped by the restart
  goes on as before.
- Guide: an ERROR in the log of a run that moved what it should (a
  DEGRADED special vdev) leaves the run `ok` and exit 0; `status` and
  the metrics show it, `check` exits 1 on any error (`run-once`,
  `daemon`, `check`). `config`: Samba with `streams_xattr` sets the
  modification time when a macOS client writes Finder info or tags.

## 0.1.0-beta.2 - 2026-12-18

- Commands that change the config (`config set`, `dataset add`,
  `dataset remove`, the save of `config edit`) take turns: run in
  parallel, each now applies on top of the one before (before, all
  said done and only one change was kept). One that waits more than
  10 seconds writes nothing and names the command to run again.

- Paths and datasets kept on the SSD by `move --to ssd` follow a
  `zfs rename` of their filesystem: the nights keep them on the SSD,
  and `explain` and `status` show the new path (before, the nights
  moved them to the HDDs while `status` still listed them). An entry
  whose filesystem is destroyed no longer counts as kept on SSD.
  Entries written before this version still match by name.

- `status` answers how full the disks are, what is where and whether
  the last run found problems; its line in the general help says so:
  - `SSD FILL` shows used of the data limit with the percent,
    `101M of 2.91G (3%)`; the new column `HDD FILL` does the same for
    the HDDs. `check`'s `SSD FILL` uses the same form.
  - A table with the data of each dataset on the SSD and the HDDs
    (`ON SSD`, `ON HDD`), in config order, from the last run that
    planned it, less what it moved; `-` until a run did, `disabled` for
    a disabled dataset. `-v` adds the run's start. It replaces the
    `datasets:` line. Runs record these numbers from now on; runs
    recorded before have none.
  - `problems:` shows the warnings and errors of the last run (nightly
    run, emergency run or `run-once`): one problem as its message with
    all its own fixes below, several as counts; without an own fix the
    line below is `zfs-tierd status -v`, which lists every message with
    its error and fixes. Runs keep them in `problems.json` in the state
    directory, dry runs apart in `problems-dry-run.json`: a dry run's
    show only while no real run recorded any, never instead of the
    night's. So `--dry-run` (of `run-once` and `move`) now says "change
    nothing in ZFS".
  - A pool that is SUSPENDED (FAULTED, UNAVAIL) gets the line
    `pool: tank is SUSPENDED: its windows are closed once it is back`
    with `zpool status -v tank` below, `pool SUSPENDED` in `--short`,
    `state`, `problem` and `fixes` per pool in `--json`, and exit
    status 1, like `recover`. Status reads it from `zpool status` only.
  - The forecast cells show `-` instead of `after 2 nights`; a
    `forecast:` line below the table says after which nightly run each
    column is known, or `needs nightly runs` without a running daemon.
  - `--short` adds `HDDs 10%` and the last run's warnings and errors
    (`1 error, 2 warnings`; `dry run: 1 error` while only a dry run
    recorded any).
  - `--json` adds `hdd_size_bytes`, `hdd_used_bytes`,
    `hdd_fill_percent` per pool, `placement[]` per dataset (with
    `enabled`) and `problems` (each message with `fixes[]`); `check --json` adds `ssd_used_bytes` and
    `data_limit_bytes` per pool row.

- `move --to ssd --until 30d|2027-01-31` keeps the files on the SSD
  until then instead of for `min_age`, also with `min_age: 0`. A date
  shows as the last day kept: `kept on SSD through Sun 31 Jan 2027`.
  More than 100 years ahead is a usage error, before anything moves.

- `move`: a keep list that cannot be written after the move is an
  ERROR with exit status 1 (was a warning, exit 0); its fix repeats the
  move. A `move --to ssd` stopped by a signal shows `stopped`, not
  `done`.

- A command stopped by SIGINT or SIGTERM always exits 130 or 143, also
  if it logged an ERROR before (was 1 then): scripts tell "stopped"
  from "failed" by the code alone.

- A `run-once` without `--now` outside the schedule with nothing to
  correct is no run: no hooks, no history entry, and the problems of
  the last run stay.

- Durations (`min_age`, `--until 30d`, …) longer than `106751d` are an
  error instead of wrapping around to a short or negative one;
  `1d-1h` is an error.

- Control characters (escape sequences, carriage returns) in a log
  message, scope or fix on a terminal, in `check`'s findings and in
  hook output are written as `\x1b`, `\r`; a symlink target in a
  `move` error is quoted. A file name could change the terminal or
  fake a line before.

- `run-once` (also with `--dry-run`) and the daemon's nightly run log
  what only `check` reported before, with its fix: `special_small_blocks`
  or recordsize against `ssd_value`, a special vdev not ONLINE, the SSD
  at its data limit, pool errors that do not stop the run, the feature
  `physical_rewrite` and `rewrite_flags` the kernel module lacks.
  The runs, `recover` and the daemon now log at `check`'s level: a
  window open on a pool not in the config and a tree member `zfs
  rewrite` cannot process (dedup, checksum, encrypted with -P) are
  errors; the daemon warns when no dataset is configured.

- `dataset`, `config` and `check` take `--json`, like `status`,
  `explain` and `run-once --dry-run`: one JSON document on stdout with
  what the screen shows. `dataset --json`: the configured datasets with
  their rules and tree, the pool findings and the datasets that can be
  added; `config --json`: the options in effect, defaults included;
  `check --json` (also with `--full`): the table, every finding with
  level, scope, message and fixes, and the counts, with the exit status
  of `check`. `dataset add`/`remove` and `config edit`/`get`/`set` have
  no `--json`. See the JSON section of each guide page.

- `run-once` says where files go instead of "correct": `would move 300
  files, 1.2G to the HDDs, 2001 files back to the SSD`, `nothing to move,
  would bring 2001 files back to the SSD`, `moved …, 3 files back to the
  SSD`; the table column `CORRECT` is now `TO SSD`. Renamed with it:
  `correct_files` in `run-once --dry-run --json` and `corrected_files`
  in `status --json` and the run history are `to_ssd_files`; the after
  hook's `ZFS_TIERD_CORRECTED_FILES` is `ZFS_TIERD_TO_SSD_FILES`; the
  log groups `correct` (plan) and `corrected` (mover done) are
  `to_ssd`; the file action `correct` of `run-once --dry-run -v` (and
  `corrected` of `run-once -v`) is `to ssd`, `to_ssd` in `--json`.
  `explain --json`'s `back_to_ssd_files` and `back_to_ssd_bytes` are
  `to_ssd_files` and `to_ssd_bytes`, its log attribute and group
  `back_to_ssd` is `to_ssd`.
  Runs recorded before show no count of files back to the SSD.

- `zfs-tierd --help` lists the commands in groups: Set up, Day to day,
  Other.

- A failed `zfs`, `zpool` or `zdb` reads as the tool's own message:
  `zfs: cannot open 'tank/x': dataset does not exist`. `--debug` adds
  the command line and exit status (`command=`, `exit=`).

- Every log line of a run carries `run=night`, `emergency`, `manual`,
  `move` or `dry-run` (hidden on a terminal); an emergency run logs
  only `emergency run started: ...`, no second `run started`.

- Windows outside the configured trees get the fix that works and the
  level they deserve:
  - A window of zfs-tierd outside the trees (a configured dataset
    renamed with `zfs rename -u`, its pool imported under another name,
    found by the dataset GUID in the night state) is an ERROR with
    `zfs-tierd recover --all` in the runs, `recover`, `check` and
    `status`. A run that cannot close a window because its dataset was
    renamed says `recover --all` too.
  - Any other journal outside the trees, and an unreadable one on a
    tree member, is a WARN whose fix only removes it
    (`zfs inherit zfs-tierd:window DATASET`): anyone allowed to set user
    properties can write one. Before, a forged journal on any pool
    added an ERROR to every run and suggested `recover --all` or
    `zfs set special_small_blocks=…`, which would apply its value.
  - `recover` exits 1 while it leaves a window of zfs-tierd open, and
    says `left 1 open window outside the configured trees` with the fix
    instead of `no open windows`.
  - A dataset removed from the config with its window still open keeps
    its night state until the window is closed. Before, the next run
    dropped it; then `recover` called the window not its own, exited 0
    and suggested `zfs inherit zfs-tierd:window DATASET`, which leaves
    `special_small_blocks` at 0.
  - `dataset remove` warns about a window still open on the dataset,
    with `zfs-tierd recover --all`.
  - `recover` says `left 1 open window with an unreadable journal: see
    the fixes above` for an unreadable journal on a configured dataset
    (was `ignored 1 window journal`).
- A tree member renamed with `zfs rename -u` during a window: the run
  says `member renamed during a window` with
  `zfs unmount NEW && zfs mount NEW` (was "member unmounted" with
  `zfs mount -a`), records it and sets its correction marker under the
  new name. Later runs no longer say the marker was removed by hand,
  and a member that waits for its correction because of its mountpoint
  is a WARN with its own reason and fix (was INFO "no usable
  filesystem in the tree"). `check` gives the same fix for a member
  mounted elsewhere.
- `move --to ssd` with the SSD at or above its data limit refuses
  (`nothing fits on the SSD`, fix `zfs-tierd run-once --emergency`,
  exit 1) instead of promising a fill above 100 %, moving nothing and
  exiting 0. A target that did not move gets no keep entry, and the
  overview does not say it is kept; a move that found the SSD full
  when it started exits 1.
- `dataset add` and `explain` read only the pool of their dataset:
  they no longer run `zdb` on every imported pool (which woke all
  HDDs). guide/check.md says that `check` reads every disk of the
  configured pools; use `status` for monitoring.
- guide/config.md has a section "The file": where the config is, which
  command changes which part, and its layout (generated from the
  template, so it stays current).

- A file another process holds a lease on (`F_SETLEASE`, Samba with
  kernel oplocks) is skipped as `open` at once; before, each one cost
  3 s, and a few made the watchdog fail the dataset for the night.
- A night state that cannot be written opens no window: ERROR with a
  fix, the dataset fails (exit 1); was a WARN, and a crash then left
  the window writes on the HDDs.
- `check` tests that the state directory is writable (a write that
  leaves no file): ERROR `state directory not writable: nothing can be
  moved` with the fix `df -h DIR; lsattr -d DIR   # full or immutable?`.
  `run-once` (also with `--dry-run`) and the daemon's runs log the same
  ERROR at their start.
- The correction run and `move --to ssd` stop once the SSD reaches its
  data limit: WARN `SSD reached its data limit: correction run stopped`
  (or `move to the SSD stopped`) with the files left. Before, they
  counted every file as back on the SSD, though ZFS had put the rest
  on the HDDs.
- The dry run plans running programs (a container's busybox) as
  `open`, as the real run skips them; before, it planned to move them.
- `last emergency run freed no SSD space` shows only until a later run
  leaves the SSD below the fill that emergency run started at; before,
  every run warned for 7 days.
- The daemon's `config reloaded` line names the time zone in effect
  after a time zone change; before, it named the old one.
- RELEASE-NOTES.md: per release what users must do and what they can
  try. `tools/release.sh` takes a release's notes on GitHub from there
  (with a link to CHANGELOG.md), dates its "## Unreleased" with
  CHANGELOG.md's in the commit "CHANGELOG: VERSION", and stops in the
  preflight while it is empty.

## 0.1.0-beta.1 - 2026-12-16

- Every command that reads ZFS (`dataset`, `check`, `status`, `run-once`,
  `explain`, `move`, `recover`, `daemon`) first checks that zfs, zpool
  and zdb are installed, the kernel module is loaded and OpenZFS is
  2.4.1 or newer. It stops with one error and its fix (`zfs not found`,
  `ZFS kernel module not loaded`, `OpenZFS 2.3.9 is too old`), exit 1
  and nothing on stdout, also with `--json`; before, commands printed Go
  internals or zfs's multi-line output, `status` exited 0 and
  `run-once --dry-run` said nothing about a too old ZFS. The daemon
  waits, shows the error as its status and starts once ZFS is there.
- `dataset`, `dataset add` and `explain`: `part of the tree of X` names
  `zfs-tierd dataset remove Y` before `zfs-tierd dataset add X` when a
  dataset Y in X's tree is configured on its own; adding X alone made
  the trees overlap and the mover refused both.
- `dataset add X` refuses X when a dataset in X's tree is configured on
  its own (`X: Y is in its tree`, with `dataset remove Y` and
  `dataset add X` as fix): it wrote a config the mover refused.
- The daemon reads its config again by itself: it looks at the file
  once a minute (one stat) and loads a change once the file stayed the
  same for 5 seconds. `systemctl reload zfs-tierd` still reads it at
  once, but is no longer needed: `config set`, `config edit`,
  `dataset add`/`remove`, the config template and the guides no longer
  name it. A broken or missing file keeps the previous config and logs
  `config reload failed: keeping the previous config` with its fix once
  per change of the file; a cause without a fix command (the config
  path is a directory) has no fix line.
- `status` shows `daemon: running, config invalid since Wed 16 Dec
  14:02` with `zfs-tierd config edit` below while the daemon keeps a
  previous config; `--short` adds `config invalid`, `--json` the field
  `daemon.config_invalid_since`. The daemon's `systemctl status` line
  ends in `; config invalid: previous config in use`.
- The memory sizing in guide/daemon.md and the unit counts the files of
  all pools together: a run holds the inventories of all pools at once.
- Messages, help and guides follow STYLE.md more closely:
  - One word per thing: the paths of `move --to ssd` are `kept on SSD`
    in `status`, `explain`, the `skipped:` line and the log; the
    `status --json` field `held_on_ssd` is now `kept_on_ssd`. A
    `window` is only the short time `special_small_blocks` is 0 for a
    batch, the `schedule` the night's time range: `status` says
    `02:00-06:00, in the schedule until 06:00` (also `--short`) and
    `02:00-06:00, next Wed 16 Dec 02:00`.
  - Commands stand on a fix line below the fact, never inline:
    `daemon:  not running` with `systemctl enable --now zfs-tierd`
    below, `config set` with `systemctl reload zfs-tierd` below,
    `config edit` with `zfs-tierd check` and the reload, `dataset
    remove` with `zfs inherit ...`, `check` with `zfs-tierd check
    --full`, `recover` with `zfs-tierd recover --all`.
  - Every command without a config says `no config yet: PATH` with
    `zfs-tierd dataset` below; `config` shows `datasets  none` and
    `dataset` the line `no datasets configured: tiering is off`, each
    with `zfs-tierd dataset add DATASET` below.
  - The consequence after a colon (`config unreadable: recovering
    windows on all pools`); `another zfs-tierd run is in progress: not
    starting`, `cannot take the mover lock`, `a zfs-tierd run is in
    progress: recover skipped`; no guesses or asides (`locked,
    skipped`, `pool GUID changed: night still corrected`).
  - `explain` says `not now` (JSON `kind` `not_now`) for a run in
    progress or a skipped pool, `never moves` in a directory summary,
    and names `config set DATASET enabled yes`; `config set` takes and
    names `yes or no` for a switch.
  - `move` without a terminal: `move needs a terminal to ask` with the
    command line with `--yes` below. A value `config set` cannot change
    in place names `zfs-tierd config edit`.
  - Every command's guide page has a "What it changes" section.
- Sizes are written as ZFS writes them, everywhere: `1.20G`, `505M`,
  `512B`, `0B` like `zfs list` (was `1.2 GiB`), recordsize and
  special_small_blocks like `zfs get` (`0`, `512`, `4K`), `512M` in `config`,
  `config get` and `config set` (was `512MiB`). The config takes sizes
  only in the form of `zfs set`: `512M`, `1.5G`, `4096`; `512MiB`,
  `512MB` or `512 M` is an error (`line 22: batch.max_bytes: 512MiB,
  write it as 512M`). Change such values with `zfs-tierd config edit`.
- `status --short`: one line per pool for MOTD, tmux or a status bar
  (`tank: SSD 62%, last run ok 41G, next Thu 17 Dec 02:00`);
  trouble shows as words on the line (`full`, `last run failed`,
  `daemon failed`, `open window`, `state unreadable`).
- `--json` for `status`, `explain` and `run-once --dry-run`: one JSON
  document on stdout for scripts and dashboards (`"version": 1`, sizes
  in bytes, times in RFC 3339, reasons as the keys of the log). The
  schema is on each command's guide page.
- Shorter messages without explaining asides (STYLE rule 8):
  `kept on SSD:  3 paths, until Fri 18 Dec 02:00` in `status`,
  `not running, no zfs-tierd.service`, `ready, sets special_small_blocks`
  and `locked` in `dataset`, `datasets  2: tank/a, tank/b` in `config`,
  `skipped: 107 young, 2 in metadata` in `run-once`, emergency runs as
  `SSD 92% → 75%`. Fixes stand on a line of their own: `dataset add`
  without a terminal names `zfs-tierd dataset add --yes DATASET ...`,
  `config edit` names `config set` and `EDITOR=vim`, an open window
  names `zfs-tierd recover`, an invalid config `zfs-tierd config edit`.
- `explain`: a directory has one line per reason, labeled with the word
  of `run-once` (`young  101 files, 505M, first move Thu 17 Dec
  02:00`, `pinned  12 files, 3.10G, never moves`, `kept on SSD  …,
  until …`); a file says `stays: young, changed DATE` and `moves DATE`.
  `new writes` says `SSD`, `HDDs: recordsize 4M > special_small_blocks
  1M`, or (new) `HDDs: SSD full` when the SSD reached its data limit.
- `move --to ssd` shows how long the files stay: the first schedule
  start after the keep entry expires (was now + min_age). Both
  directions show the SSD fill before and after in percent of the data
  limit: `SSD of tank: 33% → 41% of 2.90G`.
- `check --full` and the runs no longer list the files matched per
  pinned pattern; name patterns that match nothing are one note
  (`pinned "*.tmp", "*.part" match no file`).
- Every skip reason has a word on the terminal (`in snapshot`,
  `in clone origin`, `append-only`, `quota full`, `no access`,
  `read-only`, `remounted`); `permission` and `access_denied` count as
  one `no access`. Log attributes keep the reason keys.
- `move` overview: one line `skipped: 1 open, 1 in snapshot, 2 in
  metadata` replaces the notes on pinned, open, other and metadata
  files; the note on new writes during the windows is gone.
  `explain` shows a file with data in its metadata as `SSD, in metadata`.
- A changed vdev path is one warning per leaf,
  `POOL: vdev path changed: /dev/sdb → /dev/sdc`, with the fix below.
- `zfs-tierd help COMMAND` prints what `zfs-tierd COMMAND --help`
  prints (also `help dataset add`); `help --guide COMMAND` shows only
  that command's guide page.
- An unknown command, subcommand, flag or key names what it may mean:
  `unknown command "statsu"; did you mean status?`.
- New `zfs-tierd config get [DATASET] KEY`: prints the value in effect,
  defaults included, alone on a line for scripts; a list one item per
  line.
- A command's `--help` may have 24 lines, like the general help.
- Clearer lines for `run-once` and `move` in the command list.
- `--version` prints the version of zfs-tierd (a dev build adds its
  revision) and of OpenZFS; it runs without root.
- `--lock` is a global flag: before or after any command.
- `move --target ssd|hdd` is now `move --to ssd|hdd`; hints name the
  direction of the move.
- Errors say the fact first and put the fix on a line of its own:
  `no config yet: PATH` with `zfs-tierd dataset`, `explain needs root`
  with the command line under `sudo`, a wrong `move` target as
  `PATH: mountpoint of DATASET` with the
  command. Config errors read the same in every command; prose hints
  (memory sizing) moved to the guide, an error no longer repeats itself
  in `err=`.
- Log messages put the consequence after a colon
  (`config reload failed: keeping the previous config`); `run-once`
  outside the schedule names `zfs-tierd run-once --now`.
- `config set` shows the old and the new value
  (`schedule: 02:00-06:00 → 01:00-05:00`); the log has an `old` attribute.
- One format for times and durations on a terminal: `Thu 17 Dec 02:00`
  (the year only when not the current one) and `41s`, `2m04s`, `1h12m`
  in `status`, `explain`, `move` and `run-once`; config values as
  written (`min_age 24h`, was `24h0m0s` in the `move --to ssd` overview).
- Table headers use one word per concept: `SMALL BLOCKS` (was `SSB`) in
  `check`; `FILE SIZE`, `SNAPSHOT_SHARED` in `dataset`; `ON SSD` in
  `run-once -v`; `REASON` (was `VERDICT`) in `explain -v`; `ALREADY` (was
  `THERE`) in `move`; `SIZE` and `STATUS` (were `MOVED`, `RESULT`) in
  the `status` history.
- Switches show as `yes`/`no` (`config`: `emergency yes, ...`, was
  `on`); `config set` takes `yes`/`no` and `on`/`off` for `true`/`false`.
- The questions say what happens: `Move 3 files (1.20G) to the HDDs?
  [y/N]` (`move`), `Set special_small_blocks and add 2 datasets? [y/N]`
  (`dataset add`).
- `status --days N` says in its help that it also sets the span of the
  emergency run count.
- The closing log line of `run-once` and the daemon's runs carries the
  result and totals: `run finished: ok, moved 1203 files, 42.1G in
  1h12m` with `skipped`, `errors`, `failed_datasets` and the SSD fill
  before and after (`ssd_fill="tank 82% → 41%"`). The emergency run ends
  with `emergency run finished: ...` (was `emergency run done`).
- `run-once` (also with `--dry-run`) prints the skipped files by reason
  below the table, e.g. `skipped: 101 young, 2 in metadata (too small to
  move)`; this replaces the line about files in metadata.
- `check` shows the SSD fill as `SSD FILL` in percent of the data limit,
  like `status` and `emergency.start_at` (was percent of the raw size);
  the warning reads `SSD at 107% of its data limit: ...`.
- `dataset`: the TREE column of a configured dataset that is no tree
  root gives the reason of `dataset add` (`no such dataset`,
  `special_small_blocks=0: opted out`, `part of the tree of X`) instead
  of `missing` or `no longer a tree root`, with the fix below the table.
- `explain` of a path outside the enabled trees says why, with its
  dataset and fix: not configured (`dataset add`), disabled (`config
  set DATASET enabled yes`), locked or not mounted, what `dataset add`
  refuses, not on ZFS. A mountpoint's summary names its dataset once. A
  path that does not exist or leads through a symlink exits 1 (was 2).
- `run-once` and the daemon read the files and blocks of every pool
  before the first move; each dataset is still planned right before it
  moves. The progress line of `run-once` and `move` shows the dataset's
  place (`[2/5]`), its bytes and the run's total with percent and time
  left (`~`: an estimate); `move --to ssd` now shows its progress
  too. `systemctl status` shows the same place and total.
- `run-once --emergency` no longer crashes when an unfinished night has
  to be corrected first.
- `zfs-tierd run-once --dry-run` replaces `dry-run` (now an unknown
  command): same output and flags, takes no lock, changes nothing;
  `--now` is accepted and has no effect.
- Hooks: `hooks.before` and `hooks.after` in the config run scripts of
  your own before and after every run of `run-once` and the daemon
  (nightly and emergency), e.g. to send a notification. The after hook
  gets the run's summary that `status` shows (`ZFS_TIERD_STATUS`, moved
  files and bytes, errors, duration) and also runs after a failure or a
  stop. `config` lists the hooks that are set. A hook never stops
  or fails the run: a failure, a timeout (`hooks.timeout`, default 60 s;
  its process group is killed) or an unsafe script is a warning. `check`
  warns about a hook that would be skipped.
- New command `zfs-tierd status [--days N] [-v]`: one screen with the SSD
  fill per pool against its data limit and when it fills up (`SSD FULL`:
  `in ~12 days`, `not growing`, or `after 2 nights` while the fill trend
  `check` reports still lacks nightly runs), the emergency runs, the last
  run (kind, result, moved, skipped, errors, duration), the daemon (with
  `systemctl enable --now zfs-tierd` when the unit is installed but
  stopped, `journalctl -u zfs-tierd` when it failed), the next schedule start, open windows, correction markers and the
  paths moved to the SSD by `move --to ssd` with the night they go back
  (`-v`: every path); `--days N` lists the runs of the
  last N days. `run-once` and the daemon (emergency runs included) keep
  the last 200 runs of up to 90 days in `runs.jsonl` in the state
  directory.
- New `zfs-tierd explain PATH...`: says where a file's data is (SSD,
  HDDs, split), what the next run does with it, the rule that keeps it
  on the SSD (pinned pattern, `min_age` with the night it moves, size
  rules, keep entry, open, immutable, data in metadata, shared with a
  snapshot or clone origin) and where new writes go. A directory is
  summed up by reason (`-v`: every file). It uses the mover's own
  selection, takes no lock and changes nothing; a single file is read
  with `zdb` on its own object only.
- `zfs-tierd dataset` and `zfs-tierd config` replace `setup` and its
  checklist: `dataset` is what is tiered, `config` how. `dataset` shows
  a table of the configured datasets, the pool findings and the datasets
  that can be added (with reason and fix for those that are not ready);
  `config` shows the config's path, the global options with their
  defaults and the hooks. Both write nothing and never ask.
  `dataset add DATASET...` creates the config from the template or adds
  to its list and, after `Continue? [y/N]` or with `--yes`, sets
  `special_small_blocks=16M` on a dataset that only lacks it (without a
  terminal and without `--yes`: exit 2 naming `--yes`). A refused
  dataset gets one line with its reason: `no such dataset`, `pool root
  without special_small_blocks`, `part of the tree of Y` with the
  command that adds Y. `dataset remove DATASET...` removes entries with
  their comments and prints the `zfs inherit` that undoes the SSD
  setting. DATASET may end in `/` or be the dataset's mountpoint (also
  for `config set`). The Debian package installs the commented template
  with `datasets: []` as its default config.
- `zfs-tierd config edit` opens a copy of the config in `$SUDO_EDITOR`,
  `$VISUAL`, `$EDITOR`, `editor`, `nano` or `vi` and saves it only if it is valid
  (else: edit again or quit). It keeps owner and mode, refuses a second
  edit at the same time and does not overwrite a config changed
  meanwhile. Without a terminal: exit 2.
- `config set [DATASET] KEY VALUE...` changes one option, global
  (`config set batch.max_seconds 10`) or of a configured dataset
  (`config set tank/data rules.min_age 7d`; `rules.pinned` takes one
  VALUE per pattern, none empties it). Only that line changes, comments
  stay; a missing option is added at its place. An invalid value writes
  nothing (exit 1), an unknown key exits 2 and names the keys it may
  mean. The config commands keep the owner of the config file too.
- Messages are shorter: one line with the fact first (`not mounted,
  skipped`, `pool full: skipped tonight`), "SSD" for where data is, no
  uppercase window errors, fix lines only for the obvious next step; the
  background moved to the guide (`check` has a Findings section).
- Guide pages are about a fifth shorter (prose by a third): lists over
  prose, details linked instead of repeated.
- `help --guide` shows the guide pages formatted like a man page
  (wrapped, indented, bold headings in the pager) instead of raw
  Markdown. `--help` and the config template point to it instead of the
  man pages, which minimal installs often lack.
- Shorter config template: a few header lines and a one-line comment per
  option; the details are in the guide's new Options section of `config`.
- `move` overview: short notes ("2 files younger than min_age: moved anyway",
  "5M, takes under a minute"); details are in the guide. YOUNG no
  longer counts files with nothing to move, and the total row includes
  files that did not fit.
- `run-once` (also `--dry-run`) and `move` report files whose data ZFS
  keeps in the metadata (up to about 112 bytes, stored inside the block
  pointer) as skipped (`in_metadata`), with a line that says why they
  stay on the SSD, instead of leaving them out silently.
- bash completion loaded with `source <(zfs-tierd completion bash)` also
  works for a path like `./zfs-tierd` after an earlier TAB had left
  bash-completion's file-name fallback on it; the guide shows the
  per-user bash directory.
- Unsafe paths are reported in one short line (which path, what is wrong);
  a refused config or state directory adds `--allow-unsafe-paths` for
  test setups instead of `chown`/`chmod` commands.
- `zfs-tierd help` is a command of its own (same as `--help`), with
  `help --guide`: the guide pages of all commands in one piece, in a pager
  (`PAGER`, else `less -FRX`, else `more`) on a terminal, as plain text
  otherwise. `help COMMAND` and `COMMAND help` are gone: use
  `zfs-tierd COMMAND --help`.
- The Proxmox guest storage warning also names linked clones (volumes
  `base-101-disk-0/subvol-111-disk-0`).
- Releases are built in containers from the tag's tree, reproducibly
  (`tools/release.sh`), and signed on the maintainer's machine; the Pages
  workflow holds no secrets, checks every signature of the apt repository
  (`zfs-tierd-repo-vX.Y.Z.tar.gz` on the release) and publishes it. Every
  release carries `SHA256SUMS.asc`. `tools/release.sh` without a
  version releases HEAD's tag or suggests the next versions (counting
  GitHub's latest release); after "go on?" it dates `## Unreleased`,
  commits `CHANGELOG: X.Y.Z` and tags, here only. The repository key is
  `B735D2CC447D7990B194DF6DD57995D272BD46AC`; the install steps write a
  deb822 `zfs-tierd.sources` with the key as `zfs-tierd.asc`. The Pages
  site has no `index.html`; the repository is in `deb/`, the keys at
  the top. Pre-releases are `X.Y.Z-alpha.N`, `-beta.N` or `-rc.N`
  (Debian `X.Y.Z~beta.N`); like a final they date `## Unreleased`, go
  into the apt repository (the last five releases, pre-releases
  counted) and onto the Pages site. Unit:
  `TimeoutStartSec=4min`, `KillMode=mixed`. Package: `apt remove` runs
  `zfs-tierd recover`; a dangling config symlink is kept.
Licensed under the GNU General Public License, version 3 or later.

First release, not yet tagged. zfs-tierd uses the special vdev as an SSD
write cache and moves data to the HDDs at night with `zfs rewrite`.

- CLI and daemon: `config`, `check` (`--full`), `run-once` (`--dry-run`),
  `move --to ssd|hdd`, `recover`; nightly windows with
  `special_small_blocks=0`, correction run for files written during a window.
- Per-dataset rules (min_age, patterns, pinning), `--min-age` override.
- Inventory from `zdb` per pool: already moved blocks are not rewritten,
  changed parts of big files are moved block-exact.
- Safety: pool health gate, space guard, watchdog, crash recovery from the
  journal, refuses to run in containers, OOM protection.
- Open files: read-lease probes skip files open for writing (also across
  mount namespaces and NFS); after-check for OpenZFS #19368 when
  `zfs rewrite -P` is used.
- Emergency run: moves the oldest data when the special vdev fills up
  (default on: start at 90 %, stop at 75 %).
- `check` advises on the special vdev: redundancy, SSD wear, fill trend.
- `zdb` opens every pool from its own vdevs and by pool GUID
  (`zdb -e -p <vdev>… <guid>`), never through a cachefile: pools imported
  with `cachefile=none` (as Proxmox does for its pools on every boot) are
  tiered too, and a stale pool of the same name cannot be opened instead.
- A directory the scan cannot read (I/O error) is skipped with a warning
  in `check --full` and every run; the rest of the dataset is moved.
- `config` skips a pool exported or destroyed while it reads it.
- Security: window journals are read so that a user property value with a
  tab or newline can neither forge the journal of another dataset nor make
  recovery fail; property values are read as JSON (`zfs get -j`). Recovery
  closes only windows in the configured trees and reports others with the
  fix; an invalid journal is reported, never acted on, and no longer stops
  every run.
- Security: SIGHUP (a dropped SSH session) stops `run-once` and `move` like
  SIGTERM, closing the window (exit 129); a closed stdout or stderr
  (`| head`) no longer kills any command with SIGPIPE.
- Security: zfs-tierd and the programs it runs keep only the capabilities
  they need (`CAP_SYS_ADMIN`, `CAP_DAC_OVERRIDE`, `CAP_FOWNER`,
  `CAP_LEASE`, `CAP_SYS_PTRACE`, `CAP_SYS_RAWIO`), also when run from a
  shell; the unit sets the same bounding set, no network and further
  sandboxing.
- Security: the rewrite child finds `zpool` like the main program (falls
  back to `/usr/sbin`, `/sbin`); a failed rewrite without `-P` after a race
  counts as failed (ERROR, exit 1) instead of a warning.
- Only a `zfs send` of root running the real `zfs` binary holds the
  tiering windows back; a process of another user that only looks like
  one is ignored.
- Tree members away at the end of a night (not mounted, `canmount=noauto`,
  key not loaded) get a `zfs-tierd:pending` marker; the first run after
  they are back moves their window writes to the SSD. An unfinished night
  no longer stays open (and warns every run) while such a member is away.
  Replication targets (received backups) get no marker and, like an unmounted
  `canmount=noauto` member, are logged as INFO, not as a warning.
- Security: the members away during a night are recorded in the root-owned
  state directory (`pending.json`, by dataset GUID); the `zfs-tierd:pending`
  property is only a hint. A property without a record (set by anyone
  allowed to set user properties) is a warning with the fix and never
  pulls files back to the SSD. One unreadable or odd marker value no
  longer stops the handling of the others; long values are cut in the log.
- A member with a pending marker correction is not moved (night, emergency
  run, `move`) until that correction finished, so it can no longer pull
  back what was just moved; emergency runs correct such members first.
  Members lost during a run keep the files moved before out of their
  correction. Members with something else on their mountpoint are marked
  too.
- Markers of another pool (received, copied) are removed only inside the
  configured trees and only after the pool passed its health gate.
- `zpool reguid` no longer drops pending corrections: markers and an
  unfinished night are matched by dataset GUID and still corrected, with a
  warning.
- zdb: a leaf vdev path that no longer exists (device renamed after the
  import) no longer stops tiering: zdb is retried once with the device
  udev's database records for the leaf's vdev GUID (no directory is
  searched, no other disk read or woken; the pool still named by GUID),
  with a warning and a fix (`zpool export` + `zpool import -d
  /dev/disk/by-id`); without a udev record, or if that fails too, the
  pool is an error and `check` shows the fix. A leaf added while zdb read the
  pool (`zpool add`/`attach`/`replace`) is noticed: the read is repeated
  with the new leaves and fails clearly if the layout changes again.
- Self-test for `CAP_SYS_ADMIN` and `CAP_DAC_OVERRIDE`: without them every
  run stops before correcting or planning anything with an error naming
  the capability (exit 1),
  and `check` reports it as an error; a missing `CAP_FOWNER` is a warning.
  A file `zfs rewrite` refuses with "Permission denied" is reported as
  such, no longer as an immutable or append-only attribute.
- A tiering window left open on a pool that is not in the config (e.g.
  imported under another name after a crash) is a warning in `recover`,
  `run-once` (also `--dry-run`) and the daemon, an error in `check`, and makes
  `recover` exit 1; the fix names `zfs-tierd recover --all`.
- `check` and `run-once --dry-run` take `--lock` and recognise a run in
  progress: its open windows and night state are reported as INFO instead
  of "window is open (crash?)", and they exit 0; a dry run leaves the
  run's datasets out.
- `check` on a pool imported read-only suggests a read-write import (or
  remount) instead of `zfs set readonly=off`.
- Proxmox guest configs: disks written as `volume=`/`file=` and configs
  with lines longer than 64 KiB are recognised.
- The directory scan holds a bounded number of file descriptors (deep
  directory chains no longer fail the dataset); a member whose scan fails
  is skipped with a warning, the rest of the tree is moved.
- The daemon follows a change of the local time zone without a restart
  (after the current window); times in the log carry the zone offset
  (`2027-10-31 02:00+01:00`).
- `check` and every run warn about Proxmox guest storage inside a tree
  (from `/etc/pve/storage.cfg` and the guest configs), with the fix.
- Re-checks of planned files resolve beneath the member's mountpoint
  without following symlinks or crossing into other filesystems.
- A config file or state directory that other users than root can change
  is refused; a binary others can replace
  gets a warning. State files are created without following symlinks,
  the state directory with mode 0700. `--allow-unsafe-paths` turns the
  refusal into a warning (test setups owned by a normal user).
- Config and state files are written with `fsync` before and after the
  rename: a power cut no longer leaves an empty file.
- Anchored pinned patterns without `**`, `{}`, `[]` or escapes cost one
  glob per file instead of one per directory above it.
- Help: every `--help` fits 20 lines of 80 columns, with examples and
  placeholders in upper case (`PATH`, `DATASET`); usage errors print the
  error, the usage line and where to read more instead of the whole help.
  The full story of each command is in `guide/COMMAND.md` and in the man
  pages of the package (`man zfs-tierd`, `man zfs-tierd-COMMAND`), made
  from it at build time; a test keeps help and guide in step and checks
  that every guide page converts to a clean man page.
- Debian package (amd64, arm64) and a signed apt repository on GitHub
  Pages, built by `tools/release.sh` and published by a Pages workflow;
  standalone tarballs and `SHA256SUMS` on every GitHub release. The
  package installs `/usr/sbin/zfs-tierd` (config
  `/etc/zfs-tierd/config.yaml`, state `/var/lib/zfs-tierd`), the systemd
  unit, man pages and completions, and starts the daemon with tiering
  off. See `guide/install.md`.
- An empty `datasets:` list is valid and means tiering is off: the daemon
  only closes windows left open by a crash (on all pools) and logs that it
  is off; `check` warns with the fix `zfs-tierd dataset add DATASET`;
  `run-once` (also `--dry-run`) says so and exits 0. `dataset add` and
  `dataset remove` name `systemctl reload zfs-tierd` after every write.
- A seccomp filter that blocks `openat2` (systemd's `RestrictSUIDSGID=`)
  stops every run with an error and the fix, and `check` reports it;
  without `CAP_SYS_PTRACE` `check` and every run warn, and a `zfs send` of
  root that cannot be verified is waited for instead of being missed.
