# zfs-tierd help

<!-- BEGIN GENERATED synopsis: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Synopsis

```
zfs-tierd help [FLAGS]
```
<!-- END GENERATED synopsis -->

## Description

`help` prints the general help: the commands and the global flags, the
same text as `zfs-tierd --help`. For the help of one command, run
`zfs-tierd COMMAND --help` (for example `zfs-tierd move --help`); `help`
takes no command.

With `--guide`, `help` shows the guide pages of all commands in one
piece, in the order of the command list: the same text as the man pages
`zfs-tierd-COMMAND`(8), as Markdown, built into the binary. A line of `=`
separates the pages.

On a terminal the text goes through a pager: the command in `PAGER` if
set (split at white space, without shell quoting), otherwise `less -FRX`,
otherwise `more`. If none of them starts, or stdout is not a terminal
(a pipe or a file), the text goes to stdout as it is.

Like `completion`, `help` runs without root.

<!-- BEGIN GENERATED flags: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Flags

- `--guide`: show the guide pages of all commands

Global flags: `--config`, `--state-dir`, `--log-format`, `--debug`, `--allow-unsafe-paths`; see [zfs-tierd](README.md).
<!-- END GENERATED flags -->

## Examples

Show the general help, read all guide pages, or save them as a file:

```
zfs-tierd help
zfs-tierd help --guide
zfs-tierd help --guide > zfs-tierd-guide.txt   # plain text, no pager
```

## Environment

- `PAGER`: the pager for `--guide` on a terminal.

## Exit status

- 0: the help was shown.
- 1: the guide pages could not be read or the pager failed (quitting it
  with Ctrl-C is no failure).
- 2: usage error, for example a command name after `help`.

## See also

[zfs-tierd](README.md), less(1), more(1).
