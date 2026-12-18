# Installing zfs-tierd

zfs-tierd is one static binary for amd64 and arm64. It needs OpenZFS
2.4.1 or newer (userland and kernel module), a pool with a special
vdev, and root, on the host that imports the pool (not in a container:
it needs `/dev/zfs`, every disk of the pool and the host's processes).

- The Debian package (Debian 13, Ubuntu 26.04 LTS, Proxmox VE 9):
  updates come with `apt upgrade`.
- The standalone binary: everything in one directory, such as
  `/opt/zfs-tierd`.

## From the apt repository

### OpenZFS first

The package needs `zfsutils-linux` 2.4.1 or newer; check with
`zfs version`. HDD spin-down needs 2.4.5.

- Proxmox VE 9: `apt update && apt full-upgrade`. Keep Proxmox's own
  ZFS packages: do not install ZFS from Debian's `trixie-backports`
  there, it replaces them.
- Debian 13: OpenZFS from `trixie-backports` (`contrib`), built by DKMS
  for the running kernel:

```
tee /etc/apt/sources.list.d/trixie-backports.sources >/dev/null <<'EOF'
Types: deb
URIs: http://deb.debian.org/debian
Suites: trixie-backports
Components: main contrib
Signed-By: /usr/share/keyrings/debian-archive-keyring.pgp
EOF
apt update && apt install linux-headers-amd64
apt install -t trixie-backports zfsutils-linux zfs-dkms
```

- Ubuntu 26.04 LTS: `apt install zfsutils-linux`.

### The repository

```
apt update && apt install ca-certificates curl
install -d -m 0755 /etc/apt/keyrings
curl -fsSLo /etc/apt/keyrings/zfs-tierd.asc https://wubbl0rz.github.io/zfs-tierd/zfs-tierd.asc
tee /etc/apt/sources.list.d/zfs-tierd.sources >/dev/null <<'EOF'
Types: deb
URIs: https://wubbl0rz.github.io/zfs-tierd/deb/
Suites: ./
Signed-By: /etc/apt/keyrings/zfs-tierd.asc
EOF
apt update && apt install zfs-tierd
```

The key's fingerprint is `B735D2CC447D7990B194DF6DD57995D272BD46AC`;
compare it with `gpg --show-keys /etc/apt/keyrings/zfs-tierd.asc`.
The key is also in the source tree (`deploy/apt/zfs-tierd.asc`). It
never leaves the maintainer's machine. Each release is built from its
tag in a container, reproducibly: the same tag gives the same files,
bit for bit. GitHub only checks the signatures before it publishes the
repository. The repository holds the last five releases, pre-releases
(`0.1.0-beta.1`) included: `apt upgrade` installs a pre-release when it
is the newest.

### What the package does

It installs `/usr/sbin/zfs-tierd` (config `/etc/zfs-tierd/config.yaml`,
state `/var/lib/zfs-tierd`), the unit `zfs-tierd.service`, the man
pages, the completions for bash, zsh and fish, and
`/usr/share/doc/zfs-tierd/config.example.yaml`, the commented default
config.

It starts the daemon with tiering off (`datasets: []`); the daemon then
only closes windows left open by a crash. To turn tiering on:

```
zfs-tierd dataset
zfs-tierd dataset add tank/data
zfs-tierd check
zfs-tierd run-once --dry-run
```

The daemon reads the changed config within a minute.

Upgrades never change the config.

### Upgrade, remove, purge

- `apt upgrade` restarts the daemon; a running night stops cleanly and
  goes on if the schedule has not ended.
- `apt remove zfs-tierd` stops the daemon and keeps the config and the
  state directory.
- `apt purge zfs-tierd` also deletes `/etc/zfs-tierd` and
  `/var/lib/zfs-tierd`.

## From a GitHub release

https://github.com/wubbl0rz/zfs-tierd/releases has the .debs, the
standalone tarballs and `SHA256SUMS`, signed with the repository key
(`SHA256SUMS.asc`):

```
curl -fsSLO https://wubbl0rz.github.io/zfs-tierd/zfs-tierd.gpg
gpgv --keyring ./zfs-tierd.gpg SHA256SUMS.asc SHA256SUMS
```

### A .deb by hand

The package of the repository, without automatic updates:

```
sha256sum -c --ignore-missing SHA256SUMS
apt install ./zfs-tierd_1.0.0_amd64.deb
```

### The standalone binary

The binary keeps its config and state next to itself; the directory
must belong to root and not be writable by others.

```
sha256sum -c --ignore-missing SHA256SUMS
mkdir -p /opt/zfs-tierd
tar -xzf zfs-tierd_1.0.0_linux_amd64.tar.gz -C /opt/zfs-tierd --strip-components=1
cp /opt/zfs-tierd/zfs-tierd.service /etc/systemd/system/
/opt/zfs-tierd/zfs-tierd dataset
/opt/zfs-tierd/zfs-tierd dataset add tank/data
/opt/zfs-tierd/zfs-tierd check
/opt/zfs-tierd/zfs-tierd run-once --dry-run
systemctl daemon-reload
systemctl enable --now zfs-tierd
```

Completions: see [zfs-tierd completion](completion.md).

Moving to the package later: stop the daemon and remove
`/etc/systemd/system/zfs-tierd.service` (it would hide the package's
unit); copy the config to `/etc/zfs-tierd/config.yaml` and the state
directory to `/var/lib/zfs-tierd`.

## Troubleshooting

Every command that reads ZFS checks it first and stops with one error
(exit 1); the daemon waits and looks again every 2 minutes.

| Error | What to do |
|---|---|
| `zfs not found` (or `zpool`, `zdb`) | Install OpenZFS, see [OpenZFS first](#openzfs-first). |
| `ZFS kernel module not loaded` | `modprobe zfs`; with `zfs-dkms`, check that the module built for the running kernel (`dkms status`). |
| `OpenZFS 2.3.9 is too old` | Upgrade OpenZFS, see [OpenZFS first](#openzfs-first). |
| `OpenZFS kernel module 2.3.9 is too old` | The new module loads at the next reboot. |
