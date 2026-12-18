# zfs-tierd completion

<!-- BEGIN GENERATED synopsis: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Synopsis

```
zfs-tierd completion bash|zsh|fish
```
<!-- END GENERATED synopsis -->

## Description

`completion` prints a completion script for bash, zsh or fish. It
completes commands, flags and their values, paths, dataset names
(from `zfs list`) for `dataset add`, `dataset remove` and `--dataset`,
and the keys and datasets of `config get` and `config set`. It runs
without root.

<!-- BEGIN GENERATED flags: go test ./cmd/zfs-tierd -run TestGuides -update -->
## Flags

No flags of its own.

Global flags: `--config`, `--state-dir`, `--log-format`, `--debug`, `--lock`, `--allow-unsafe-paths`, `--version`; see [zfs-tierd](README.md).
<!-- END GENERATED flags -->

## Installing the script

Write the script where the shell loads it (see Examples). The bash
example is for all users; for yourself, use
`~/.local/share/bash-completion/completions/zfs-tierd` (create the
directory if it is missing). Then open a new shell. For the current
bash only:

```
source <(./zfs-tierd completion bash)
```

The bash script also completes paths to the binary, such as
`./zfs-tierd`.

## Examples

```
zfs-tierd completion bash > /etc/bash_completion.d/zfs-tierd
zfs-tierd completion bash > ~/.local/share/bash-completion/completions/zfs-tierd
zfs-tierd completion zsh > "${fpath[1]}/_zfs-tierd"
zfs-tierd completion fish > ~/.config/fish/completions/zfs-tierd.fish
```

## What it changes

Nothing; it prints the script.

## Exit status

- 0: the script was printed.
- 2: no shell or an unknown shell given.

## See also

[zfs-tierd](README.md), bash(1), zsh(1), fish(1).
