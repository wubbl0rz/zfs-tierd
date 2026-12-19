# Release notes

What each zfs-tierd release brings, newest first: what you need to do,
then what you can try. Every change is in [CHANGELOG.md](CHANGELOG.md).
A release's notes on GitHub are its section here; links in a section
are absolute.

## Unreleased

## 0.1.0-beta.3 - 2026-12-19

Since 0.1.0-beta.2: pin files on the SSD, Prometheus metrics, config
changes apply at once, `min_age` from creation time, and block clones
moved correctly.

### ⚠️ Before you update

Remove `skip_cloned` from `rewrite_flags` in the config, or the
daemon does not start (the error names the field):

```
zfs-tierd config edit
```

Block clones (`cp` makes them by default on Debian 13) now move to the
HDDs by default, each file with its own copy. To keep them on the SSD,
per dataset:

```
zfs-tierd config set DATASET rules.clone_shared skip
```

Files next to a block clone now move to the HDDs; with ZFS 2.4.5 they
stayed on the SSD while the log counted them as moved.

### 📌 Pin files on the SSD

```
zfs-tierd pin /tank/data/db      # moves it to the SSD now, keeps it there
zfs-tierd pins                   # what is pinned, and where its files are
zfs-tierd unpin /tank/data/db    # the nightly runs move it by the rules again
```

No pattern needed for one file or directory; a pin follows `mv` and
`zfs rename` and ends when the file is deleted. Writes that land on the
HDDs during the night come back to the SSD at its end. `move --to hdd`
refuses pinned paths: unpin them first. See
[pin](https://github.com/wubbl0rz/zfs-tierd/blob/HEAD/guide/pin.md).

### 🔄 Config changes apply at once

Change the config with `zfs-tierd config edit` (recommended) or
`config set`: the daemon reads it at once, and so after `dataset add`
and `dataset remove`; no reload needed. Edited another way (an editor,
Ansible): run `systemctl reload zfs-tierd`. Until then `status`,
`check` and the nightly log warn `config changed since the daemon read
it`. The log names each change:

```
INFO config reloaded changes=1 schedule=02:00-06:00 ...
INFO config changed dataset=tank/data option=rules.min_age old=24h new=7d
```

### 🕰️ Renaming a file no longer keeps it on the SSD

`min_age` now counts from when a file was created or last written,
not from its last change of any kind. Moving files into another folder,
sorting a photo collection or a recursive `chmod` no longer keeps them
on the SSD for another `min_age`; a fresh copy (`cp -a`, `rsync -a`)
still counts as new. `explain` shows which time counts:

```
  next run    stays: young, created Tue 15 Dec 18:00
```

### 📈 Prometheus metrics

The daemon can serve metrics for Prometheus: SSD and HDD fill, the
forecast, what is where, the last runs, moved files and bytes,
problems and open windows. Off by default; turn it on with

```
zfs-tierd config set metrics.listen 0.0.0.0:9567
curl -s http://127.0.0.1:9567/metrics
```

and scrape it:

```yaml
scrape_configs:
  - job_name: zfs-tierd
    static_configs:
      - targets: ["HOST:9567"]
```

A scrape wakes no disk and changes nothing; restrict access with a
firewall if wanted. For example alerts and the list of metrics see
[the daemon guide](https://github.com/wubbl0rz/zfs-tierd/blob/HEAD/guide/daemon.md#metrics).

### 🩹 Fixed

- A daemon restarted during the schedule no longer runs that night
  again.
- A pinned file replaced by an editor or `rsync` keeps its pin in the
  same night.
- A dry run while another run has a window says so instead of
  planning.
- `explain` shows a file time in the future (counted as old).
- Metrics: a client that sends nothing is dropped after 1 s.

### 📦 Which file?

- Debian 13, Proxmox VE 9, Ubuntu 26.04: the apt repository, see
  [the install guide](https://github.com/wubbl0rz/zfs-tierd/blob/HEAD/guide/install.md).
- A `.deb` by hand: `zfs-tierd_VERSION_amd64.deb` (or `arm64`).
- Anything else: `zfs-tierd_VERSION_linux_amd64.tar.gz`, one static
  binary.
- Check downloads with `SHA256SUMS`, signed with the repository key
  (`SHA256SUMS.asc`, see the install guide).

## 0.1.0-beta.2 - 2026-12-18

Since 0.1.0-beta.1: `status` shows what is where, `move --to ssd --until`,
safer windows, and many fixes from chaos and Proxmox tests.

### ⚠️ Before you update

Only for scripts and hooks; the config needs no change.

- "correct" is "to SSD" everywhere: `correct_files` and
  `corrected_files` in the JSON output are `to_ssd_files`, the after
  hook's `ZFS_TIERD_CORRECTED_FILES` is `ZFS_TIERD_TO_SSD_FILES`.
- A command stopped with Ctrl-C or SIGTERM exits 130 or 143.

### 📊 What is where

```
zfs-tierd status            # SSD and HDD fill, data per dataset, problems
zfs-tierd status --short    # one line per pool
zfs-tierd dataset --json    # dataset, config and check take --json too
```

### 📌 Keep files on the SSD for a while

```
zfs-tierd move --to ssd --until 30d ~/projects/current
zfs-tierd move --to ssd --until 2027-01-31 /tank/data/games
```

Kept files stay on the SSD through a `zfs rename` of their dataset.

### 🛡️ Safer windows

- Files a program holds a lease on (Samba with oplocks) or runs are
  skipped at once, and the dry run plans them the same way.
- No window opens unless the night state was saved; `check` tests that
  the state directory is writable.
- The correction run stops when the SSD is full instead of sending
  files to the HDDs.
- Windows left behind by a crash on a renamed dataset or a pool imported
  under another name are found and closed by `zfs-tierd recover --all`.

### 🩹 Fixed

- `config set` and `dataset add` run at the same time no longer lose
  changes.
- `dataset add` and `explain` no longer wake the HDDs of other pools.
- Error messages of `zfs`, `zpool` and `zdb` are short; `--debug` shows
  the full command.

### 📦 Which file?

- Debian 13, Proxmox VE 9, Ubuntu 26.04: the apt repository, see
  [the install guide](https://github.com/wubbl0rz/zfs-tierd/blob/HEAD/guide/install.md).
- A `.deb` by hand: `zfs-tierd_VERSION_amd64.deb` (or `arm64`).
- Anything else: `zfs-tierd_VERSION_linux_amd64.tar.gz`, one static
  binary.
- Check downloads with `SHA256SUMS`, signed with the repository key
  (`SHA256SUMS.asc`, see the install guide).
