<div align="center" width="100%">
    <img src="./assets/zfscat.png" width="250" />
</div>

<div align="center" width="100%">
    <h1>zfs-tierd</h1>
    <p>
    Lightweight write-back SSD tiering for ZFS: new writes land on the special vdev, older data moves to the HDDs with zfs rewrite. Written in Go 🐹 (not in Rust 🦀). </p>
</div>

## ✨ What?

**Experimental** until Proxmox VE ships OpenZFS 2.4.5. Works on OpenZFS 2.4.1+. HDD spin-down needs 2.4.5. Use at your own risk.

For the brave: see [guide](./guide/README.md).

## 🚀 Quick start

Needs a pool with a special vdev, OpenZFS 2.4.1+ and root.

### Install

```bash
apt update && apt install ca-certificates curl
install -d -m 0755 /etc/apt/keyrings
curl -fsSLo /etc/apt/keyrings/zfs-tierd.asc https://wubbl0rz.github.io/zfs-tierd/zfs-tierd.asc
tee /etc/apt/sources.list.d/zfs-tierd.sources >/dev/null <<'EOF'
Types: deb
URIs: https://wubbl0rz.github.io/zfs-tierd/deb/
Suites: ./
Signed-By: /etc/apt/keyrings/zfs-tierd.asc
EOF
tee /etc/apt/sources.list.d/debian-backports.sources >/dev/null <<'EOF'
Types: deb
URIs: http://deb.debian.org/debian
Suites: trixie-backports
Components: main contrib
Signed-By: /usr/share/keyrings/debian-archive-keyring.gpg
EOF
apt update && apt install linux-headers-amd64
apt install -t trixie-backports zfs-dkms zfs-tierd
```

### Example ZFS Pool

```bash
zpool create -o ashift=12 -o autotrim=on \
  -O compression=lz4 -O atime=off -O xattr=sa -O acltype=posixacl -O dnodesize=auto \
  tank mirror /dev/disk/by-id/ata-HDD1 /dev/disk/by-id/ata-HDD2 \
  special mirror /dev/disk/by-id/nvme-SSD1 /dev/disk/by-id/nvme-SSD2
zfs create tank/data
```

### Usage

```
zfs-tierd dataset                     # what can be tiered
zfs-tierd dataset add tank/data
zfs-tierd check
zfs-tierd run-once --dry-run          # what tonight would move
zfs-tierd status                      # the next morning
```

