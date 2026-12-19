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

<div align="center">
<a target="_blank" href="https://github.com/wubbl0rz/zfs-tierd/releases"><img src="https://img.shields.io/github/v/release/wubbl0rz/zfs-tierd?display_name=tag&include_prereleases" /></a>
<a href="guide/install.md#from-the-apt-repository"><img src="https://img.shields.io/badge/deb-apt%20repo-A81D33?logo=debian" /></a>
<img src="https://img.shields.io/badge/OpenZFS-2.4.1%2B-2A667F" />
<a target="_blank" href="https://github.com/wubbl0rz/zfs-tierd/blob/master/LICENSE"><img src="https://img.shields.io/github/license/wubbl0rz/zfs-tierd" /></a>
<a target="_blank" href="https://github.com/wubbl0rz/zfs-tierd/commits/master"><img src="https://img.shields.io/github/last-commit/wubbl0rz/zfs-tierd" /></a>
</div>

## 🔧 Prerequisites

Needs a pool with a special vdev, OpenZFS 2.4.1+ (2.4.5 for HDD spin-down) and root.

**Experimental** until Proxmox VE ships OpenZFS 2.4.5.

## 👀 How it works

New files land on the SSD: the dataset gets `special_small_blocks=16M`. This means ZFS will put all its data and not only the metadata on the SSD. At night zfs-tierd moves older files to the HDDs via `zfs rewrite`.

```
writes ──▶ SSD (special vdev) ── every night ──▶ HDDs
              ▲                                   │
              └────────── move --to ssd ──────────┘
```

If the SSD fills up during the day (90% by default) then an emergency run moves files older than an hour until it is below 75%.

It works a bit like the Unraid Mover (if you know it) but stays inside
ZFS and uses only ZFS features. No extra layer: no FUSE, no overlay, no
copies. Paths stay the same. It is all plain ZFS.

## 🚀 Quick start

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

### Usage and Docs

```
zfs-tierd dataset                     # what can be tiered
zfs-tierd dataset add tank/data
zfs-tierd check
zfs-tierd run-once --dry-run          # what tonight would move
zfs-tierd status                      # the next morning
```

See [full guide](./guide/README.md).

Settings live in one YAML file: see the [config guide](./guide/config.md).
