# zfs-tierd help

<!-- BEGIN GENERATED synopsis: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Synopsis

```
zfs-tierd help [FLAGS]
```
<!-- END GENERATED synopsis -->

## Description

`help` prints the same text as `zfs-tierd --help`. For one command run
`zfs-tierd COMMAND --help`; `help` takes no command.

`--guide` shows the guide pages of all commands in one piece, built
into the binary and formatted as text like a man page. On a terminal it
goes through `PAGER` (split at white space, no shell quoting), else
`less -FRX`, else `more`, with bold and underlined words. Without a
terminal, or if no pager starts, the text goes to stdout as plain text.

It runs without root.

<!-- BEGIN GENERATED flags: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Flags

- `--guide`: show the guide pages of all commands

Global flags: `--config`, `--state-dir`, `--log-format`, `--debug`, `--lock`, `--allow-unsafe-paths`, `--version`; see [zfs-tierd](README.md).
<!-- END GENERATED flags -->

## Examples

```
zfs-tierd help
zfs-tierd help --guide
zfs-tierd help --guide > zfs-tierd-guide.txt   # plain text, no pager
```

## Environment

- `PAGER`: the pager for `--guide` on a terminal.

## Exit status

- 0: the help was shown.
- 1: the guide pages could not be read or the pager failed (Ctrl-C in
  it is no failure).
- 2: usage error, for example a command name after `help`.

## See also

[zfs-tierd](README.md), less(1), more(1).
