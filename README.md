# zfs-tierd
Lightweight write-back SSD tiering for ZFS: new writes land on the special vdev, older data moves to the HDDs with zfs rewrite.

**experimental** until Proxmox VE ships OpenZFS 2.4.5. Works from OpenZFS 2.4.1. HDD spin-down needs 2.4.5. Use at your own risk.
