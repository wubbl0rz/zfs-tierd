# zfs-tierd completion

<!-- BEGIN GENERATED synopsis: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Synopsis

```
zfs-tierd completion bash|zsh|fish
```
<!-- END GENERATED synopsis -->

## Description

`completion` prints a completion script for bash, zsh or fish to stdout.
It completes the commands and the subcommands of `config`, the flags of
each, the values of `--log-format` and `--target`, files for
`--config`, `--lock` and the paths of `move`, directories for
`--state-dir`, and dataset names (from `zfs list`) for `config add`,
`config remove` and `--dataset`.

Like `help`, it runs without root.

<!-- BEGIN GENERATED flags: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Flags

No flags of its own.

Global flags: `--config`, `--state-dir`, `--log-format`, `--debug`, `--allow-unsafe-paths`; see [zfs-tierd](README.md).
<!-- END GENERATED flags -->

## Examples

Install the script for all users (first line) or for yourself (bash,
zsh, fish; create the directory first if it is missing):

```
zfs-tierd completion bash > /etc/bash_completion.d/zfs-tierd
zfs-tierd completion bash > ~/.local/share/bash-completion/completions/zfs-tierd
zfs-tierd completion zsh > "${fpath[1]}/_zfs-tierd"
zfs-tierd completion fish > ~/.config/fish/completions/zfs-tierd.fish
```

Open a new shell afterwards. For the current bash only, for example with
a binary that is not installed:

```
source <(./zfs-tierd completion bash)
```

The bash script completes the name `zfs-tierd` and any path to it, such
as `./zfs-tierd`, also after a TAB that bash-completion answered with
file names before the script was loaded.

## Exit status

- 0: the script was printed.
- 2: no shell or an unknown shell given.

## See also

[zfs-tierd](README.md), bash(1), zsh(1), fish(1).
