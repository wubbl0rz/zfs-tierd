<div align="center" width="100%">
    <picture>
        <source media="(prefers-color-scheme: dark)" srcset="./assets/zfscat-dark.png" />
        <img src="./assets/zfscat.png" width="250" alt="Two cats in a box" />
    </picture>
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

Debian 13, Proxmox VE 9 and Ubuntu 26.04 LTS: see the
[install guide](./guide/install.md). OpenZFS comes first, and the way
to get 2.4.1+ differs: on Proxmox VE keep its own ZFS packages.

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

