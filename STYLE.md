# Style

How zfs-tierd talks to its users: messages, `--help`, guide pages and the
config file. Most users read only the nightly log, so every line counts.

## Words

- Same thing, same words, everywhere: `--yes` is always "do not ask",
  `skipped` is always "skipped" (not "left alone", "the mover skips it").
- "SSD" and "HDDs" for where data is. "special vdev" only for pool layout
  and redundancy.
- `window`, `schedule`, `correction marker`, `dataset tree`,
  `kept on SSD`: no variants. A `window` is the few seconds
  `special_small_blocks` is 0 for one batch (not "tiering window");
  the `schedule` is the night's time range (not "schedule window"):
  `in the schedule until 06:00`.
- Placeholders in UPPERCASE: `DATASET`, `FILE`, `DIR`, `DURATION`.
- Plain English, no shouting. The log level carries the urgency;
  the only UPPERCASE phrase is `WHOLE POOL` (and table headers and
  section titles such as `CAN BE ADDED`).
- Times on a terminal: `Thu 17 Dec 02:00`, with the year only when it
  is not the current one (`ui.When`). Durations: `41s`, `2m04s`,
  `1h12m`, `3d04h` (`ui.Duration`); config values as written (`24h`,
  `7d`). Log attributes keep `logx.Minute`/`logx.Second`.
- Sizes as `zfs list` writes them: `512B`, `16M`, `1.20G`, `505M`
  (`ui.Bytes`); recordsize and special_small_blocks as `zfs get` does:
  `0`, `512`, `4K` (`ui.Prop`). The config takes the form of `zfs set`
  only: `512M`, `1.5G`, `4096`; `512MiB` is an error naming `512M`.
- A switch shows as `yes`/`no`; only the config file says `true`/`false`.
  Commands that take a switch accept and show `yes`/`no`
  (`config set DATASET enabled yes`); `rewrite_flags` keeps
  `auto`/`on`/`off`.
- A question says what happens: `Move 3 files (1.20G) to the HDDs? [y/N]`.

### Table headers

Upper case, words separated by spaces; a header that is a config key
keeps the key's underscore. One header per concept (`TestTableHeaders`):

- `SIZE`: bytes of the row (moved, to move, of a file); `FILES`: count.
- `ON SSD`, `ON HDD`: where the bytes are now.
- `SSD FILL`, `HDD FILL`: used of size with the share,
  `101M of 2.91G (3%)` (`ui.Fill`); the SSD's size is its data limit.
- `STATUS`: how the row or run ended; `REASON`: why, per file.
- `UNTIL`: when a keep entry ends, `pinned` for a pin.
- `ALREADY`: files already where they should go.
- `SMALL BLOCKS`: the `special_small_blocks` property now.
- Config keys: `ENABLED`, `SSD_VALUE`, `MIN_AGE`, `PINNED`, `SNAPSHOT_SHARED`,
  `CLONE_SHARED`;
  `FILE SIZE` is `min_size`–`max_size`.
- The others: `ACTION`, `DATASET`, `DURATION`, `EMERGENCY RUNS (ND)`,
  `ERRORS`, `FILE`, `FILESYSTEMS`, `KIND`, `MOVE`, `NAME`,
  `OPEN`, `OTHER`, `POOL`, `PROPERTY`, `ROOM`, `SKIPPED`, `SOURCE`,
  `SPECIAL`, `SSD FULL`, `STARTED`, `TARGET`, `TO SSD`, `TREE`,
  `TYPE`, `VALUE`, `WINDOWS`, `WRITES/DAY`, `YOUNG`.

## Messages

Log lines, errors, `check` findings, notes, prompts.

1. One line, the fact first: `tank/data: not mounted, skipped`.
   About 70 characters of prose; exact data (paths, sizes, counts) stays.
2. No background: no "why" asides, mechanisms, issue numbers or examples.
   They go to the guide page, or into an attribute only `-v`/`--debug` shows.
3. The consequence in two or three words after a colon, only when it is
   not obvious: `skipped`, `skipped tonight`, `nothing moved`
   (`config unreadable: recovering windows on all pools`). After a
   scope prefix a comma: `tank/data: not mounted, skipped`.
4. A fix line only for the one obvious next step: one command, or one
   per affected item, at most three lines; each comment at most five
   words. An irreversible fix keeps a short warning. No alternatives,
   no prose ("plan the replacement").
5. An error names what fixes it: the command or flag, in one or two lines.
   A question without a terminal is an error naming the flag that
   answers it (`--yes`).
6. A note `check` shows every time only when the user can act on it.
7. Whatever `check` reports, `run-once` (also with `--dry-run`) and the
   daemon also log (WARN/ERROR).
8. No explaining asides: no "(…)" or "; …" that says why or what to do.
   Never repeat what the fix line below already says. Status lines and
   table cells give the fact and a date or number, not a sentence
   (`until Fri 18 Dec 02:00`, not `moved back to the HDDs on …`).
   The why belongs to `explain` or the guide.

## --help

- Imperative, short sentences, at most 80 columns. At most 24 lines for
  each command's help, 48 for the general help (`zfs-tierd --help`).
- The general help lists the commands by group (Set up, Day to day,
  Other); every command names its group in the table.
- One to three examples.
- Generated from `cmd/zfs-tierd/commands.go`, like the guide's usage block,
  the man pages and the completions. Never write one of them by hand.
- Tests: `TestHelpShape`, `TestCommandGroups`, `TestFlagWordsSame`,
  `TestGuides`.

## Guide pages

One page per command in `guide/COMMAND.md`; `--help` is its short form.

- Each page stands on its own; link to another page instead of repeating it.
- Sections: Synopsis, Description, Flags, then the topics the command needs
  (Environment too), Examples, What it changes, Exit status, See also.
- "What it changes" on every command's page; `Nothing.` for a
  read-only command.
- Say what happens and what the user does about it. Mechanism only as far
  as the user needs it to decide something.
- Short paragraphs, lists and tables over prose. If a sentence can go
  without losing a decision, it goes.

## Config file

The comments in the shipped config template:

- One comment per option, one or two lines: what it does, the default,
  the unit. Details go to the guide.
- A short header: what the file is, the units (`512M`, `30m`), how to
  apply a change. No product tour.

## Code

- Comments: short, why not what, no history.
- No compatibility shims before a stable release.
- Output only through `log/slog` (`internal/logx`).
- A run's lines carry `run=KIND` (`runlog.Kind*`), set once where the
  run starts (`newRunSum`, `runLog`), never per line.
