# Installing zfs-tierd

zfs-tierd is one static binary for amd64 and arm64. It needs OpenZFS
2.4.1 or newer (userland and kernel module), a pool with a special
vdev, and root. It runs on the host that imports the pool, not in a
container.

Two ways to install it:

- the Debian package from the apt repository: updates come with
  `apt upgrade`; for Debian 13, Ubuntu 26.04 LTS and Proxmox VE 9;
- the standalone binary from a GitHub release: everything in one
  directory, for example `/opt/zfs-tierd`.

## From the apt repository

### OpenZFS first

The package depends on `zfsutils-linux` 2.4.1 or newer.

- Proxmox VE 9: ZFS comes with Proxmox; keep the host up to date
  (`apt full-upgrade`) until `zfs version` shows 2.4.1 or newer.
- Debian 13 (trixie): trixie itself has an older OpenZFS. Enable
  `trixie-backports` (with the `contrib` component) and install ZFS from
  there first:

```
apt install -t trixie-backports zfsutils-linux zfs-dkms
```

- Ubuntu 26.04 LTS: `apt install zfsutils-linux`; `zfs version` must show
  2.4.1 or newer for the userland and the kernel module.

### The repository

Download the signing key and add the repository:

```
install -d -m 0755 /etc/apt/keyrings
curl -fsSL https://wubbl0rz.github.io/zfs-tierd/zfs-tierd.gpg -o /etc/apt/keyrings/zfs-tierd.gpg
echo 'deb [signed-by=/etc/apt/keyrings/zfs-tierd.gpg] https://wubbl0rz.github.io/zfs-tierd/ ./' > /etc/apt/sources.list.d/zfs-tierd.list
apt update
apt install zfs-tierd
```

The key's fingerprint is `FINGERPRINT-TO-BE-FILLED-IN`. To compare it
before you trust the key: `gpg --show-keys /etc/apt/keyrings/zfs-tierd.gpg`.
The same key is in the source tree as `deploy/apt/zfs-tierd.asc`.

The repository is signed offline: the key never leaves the maintainer's
machine. For every release GitHub only rebuilds the packages from the
tag, checks that they are the uploaded ones bit for bit and that the
signatures are good, and then publishes the repository. The repository
holds the last five releases; release candidates (`1.0.0-rc1`) are only
on the release page.

### What the package does

It installs:

- `/usr/sbin/zfs-tierd`, built with the config `/etc/zfs-tierd/config.yaml`
  and the state directory `/var/lib/zfs-tierd` as defaults;
- the systemd unit `zfs-tierd.service`;
- the man pages (`man zfs-tierd`) and the completions for bash, zsh and
  fish;
- `/usr/share/doc/zfs-tierd/config.example.yaml`, a config that explains
  every option.

Then it enables and starts the daemon with tiering off: the new
`/etc/zfs-tierd/config.yaml` is that example, with an empty list of
datasets. The daemon only closes tiering windows left open by a crash
and logs `no datasets configured: tiering is off; run zfs-tierd config
add DATASET`. To turn tiering on:

```
zfs-tierd config
zfs-tierd config add tank/data
zfs-tierd check
zfs-tierd dry-run
systemctl reload zfs-tierd
```

`zfs-tierd config` lists the datasets that can be tiered; `config add`
fills the list and keeps every comment. The config is yours: upgrades
never change it.

### Upgrade, remove, purge

- `apt upgrade` restarts the daemon. A running night stops cleanly: the
  mover closes its window first; the restarted daemon runs again if the
  schedule window is still open.
- `apt remove zfs-tierd` stops the daemon (its `ExecStopPost=zfs-tierd
  recover` closes any window left open) and keeps the config and the
  state directory.
- `apt purge zfs-tierd` also deletes `/etc/zfs-tierd` and
  `/var/lib/zfs-tierd`.

## From a GitHub release

Every release on https://github.com/wubbl0rz/zfs-tierd/releases has the
.debs, the standalone tarballs, `SHA256SUMS` and its signature
`SHA256SUMS.asc`, made with the key of the apt repository. To check the
signature (key from above, or `deploy/apt/zfs-tierd.asc` through
`gpg --dearmor`):

```
gpgv --keyring /etc/apt/keyrings/zfs-tierd.gpg SHA256SUMS.asc SHA256SUMS
```

### A .deb by hand

The same package as in the repository, without automatic updates:

```
sha256sum -c --ignore-missing SHA256SUMS
apt install ./zfs-tierd_1.0.0_amd64.deb
```

### The standalone binary

The tarball holds the binary, the systemd unit and the example config.
The binary keeps its config and state next to itself:

```
sha256sum -c --ignore-missing SHA256SUMS
mkdir -p /opt/zfs-tierd
tar -xzf zfs-tierd_1.0.0_linux_amd64.tar.gz -C /opt/zfs-tierd --strip-components=1
cp /opt/zfs-tierd/zfs-tierd.service /etc/systemd/system/
/opt/zfs-tierd/zfs-tierd config
/opt/zfs-tierd/zfs-tierd config add tank/data
/opt/zfs-tierd/zfs-tierd check
/opt/zfs-tierd/zfs-tierd dry-run
systemctl daemon-reload
systemctl enable --now zfs-tierd
```

The directory and the binary must belong to root and must not be
writable by other users. Moving to the package later: stop the daemon and
remove `/etc/systemd/system/zfs-tierd.service` first, it would hide the
package's unit (the package warns about it); copy the config to
`/etc/zfs-tierd/config.yaml` and the state directory to
`/var/lib/zfs-tierd`. The completions:
`zfs-tierd completion bash > /etc/bash_completion.d/zfs-tierd` (see
[zfs-tierd completion](completion.md)).
