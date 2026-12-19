#!/usr/bin/env bash
# Edge cases in the nested Proxmox VE test VM: hung NFS mounts in and over
# the tiered tree, files with a ctime in the future, VM and CT
# disk images on a directory storage in the tree. The guest side
# lives in test/proxmox/edgecases/*.sh; they are copied to /root/t in the
# guest and run there (never on this host: each one refuses to run
# anywhere but the PVE guest).
#
# Usage (VM in base state, binary built from the tree under test):
#   test/proxmox/reset.sh --start
#   CGO_ENABLED=0 go build -o "$SCRATCH/zfs-tierd" ./cmd/zfs-tierd
#   test/proxmox/edgecases.sh "$SCRATCH/zfs-tierd" <step>...
#   test/proxmox/reset.sh            # afterwards: throw everything away
#
# Steps (in this order on a fresh VM; output goes to stdout):
#   nfs-in-tree  NFS mounts inside tank/data (v4.2 and v3, deep), writers on
#                them, server cut off with iptables: dry run, check, run-once,
#                the daemon (HUP, stop) must not hang
#   nfs-inode-clash  100 writers on a hung NFS mount whose inode numbers equal tier
#                files' (export from a fresh dataset): the tier files still move
#   nfs-over-member-child   hard NFS mount over a member's mountpoint, server cut off
#   nfs-over-member-parent  the same over a parent directory of a member
#   future-ctime files with a ctime and age 2 days ahead (clock moved, written,
#                moved back), one with a future mtime (touch -d): moved, not
#                young, WARN in dry run/check/run-once/daemon
#   guest-disks-setup guest-disks-open guest-disks-nights
#   guest-disks-stopmove guest-disks-verify
#                cirros VM (qcow2 + raw) and an Alpine CT (raw, loop) on a
#                directory storage in tank/data: skipped while running, the
#                open-for-nights warning from the third night (clock moved
#                forward), moved after the stop, checksums equal, both boot
#   ksmbd-writers  ksmbd share in tank/data, cifs mount in the guest: files an
#                SMB client holds open for writing, reading, both, a local
#                writer; dry run, check, run-once while held and after
#   linked-clones  CT templates in and outside tank/data with linked clones, a
#                full clone, a VM (zvol) template with a linked clone: only what
#                the clones wrote moves, HDD/special allocation before and after
#   dst-daemon   the running daemon across the DST changes of Europe/Berlin
#                (clock moved), the clock moved back, a time zone change (~20 min)
#   samba-xattr-ctime  Samba share with fruit/streams_xattr: which client
#                actions (list, read, EA, streams) change a file's ctime and
#                which make it young (a new mtime: stream writes)
set -euo pipefail
cd "$(dirname "$0")"
. ./lib.sh

bin=${1:?usage: $0 <zfs-tierd binary> <step>...}
shift
(($#)) || die "no step given"
vm_running || die "VM is not running (test/proxmox/reset.sh --start)"

vm_ssh 'mkdir -p /opt/zfs-tierd /root/t'
./copy.sh "$bin" /opt/zfs-tierd/zfs-tierd >/dev/null
./copy.sh ../../deploy/zfs-tierd.service /root/t/zfs-tierd.service >/dev/null
./copy.sh edgecases/*.sh /root/t/ >/dev/null

for step in "$@"; do
	case $step in
	nfs-in-tree | nfs-inode-clash | future-ctime | ksmbd-writers | linked-clones | dst-daemon | samba-xattr-ctime) cmd="bash /root/t/$step.sh" ;;
	nfs-over-member-child | nfs-over-member-parent) cmd="bash /root/t/nfs-over-member.sh ${step#nfs-over-member-}" ;;
	guest-disks-*) cmd="bash /root/t/guest-disks.sh ${step#guest-disks-}" ;;
	*) die "unknown step $step" ;;
	esac
	log "step $step"
	vm_ssh "$cmd"
done
