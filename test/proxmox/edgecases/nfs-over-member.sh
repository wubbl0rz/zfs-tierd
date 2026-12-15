#!/bin/bash
# Guest side of test/proxmox/edgecases.sh (runs in the PVE test VM only).
# In the PVE guest: a hard NFS mount OVER a member's mountpoint
# (and over a parent directory of one), server unreachable.
# Usage: nfs-over-member.sh child|parent
. /root/t/common.sh
SRV=/srv/nfsA
zfs list tank/machines/nfsA >/dev/null 2>&1 || zfs create -o mountpoint=$SRV tank/machines/nfsA
grep -q nfsA /etc/exports || echo "$SRV 10.10.10.1(rw,no_root_squash,sync,no_subtree_check,fsid=77)" >>/etc/exports
systemctl start nfs-server; exportfs -ra
zfs list tank/data/child >/dev/null 2>&1 || zfs create tank/data/child
zfs list tank/data/p >/dev/null 2>&1 || { zfs create tank/data/p; zfs create tank/data/p/inner; }
head -c 8M /dev/urandom >/tank/data/child/c1
head -c 8M /dev/urandom >/tank/data/p/inner/i1
zpool sync tank
case $1 in
child) MNT=/tank/data/child ;;       # NFS over a member's mountpoint
parent) MNT=/tank/data/p ;;          # NFS over the parent dir of member tank/data/p/inner
esac
mount -t nfs -o hard,vers=4.2 10.10.10.1:$SRV $MNT || exit 1
config "00:00-23:59" 0
note "server reachable, NFS over $MNT"
TAIL=6 run_t 120 run-once --dry-run
iptables -I INPUT -d 10.10.10.1 -p tcp --dport 2049 -j DROP
iptables -I OUTPUT -s 10.10.10.1 -p tcp --sport 2049 -j DROP
sleep 5
timeout -s KILL 15 stat -f $MNT >/dev/null 2>&1; echo "stat -f $MNT: exit $? (137 = hung)"
# let the attribute cache run out (acregmax/acdirmax 60 s)
sleep 65
note "server cut off"
TAIL=6 run_t 90 run-once --dry-run
TAIL=8 run_t 90 check
TAIL=6 run_t 90 run-once --now
TAIL=6 run_t 90 recover
iptables -D INPUT -d 10.10.10.1 -p tcp --dport 2049 -j DROP
iptables -D OUTPUT -s 10.10.10.1 -p tcp --sport 2049 -j DROP
timeout -s KILL 120 ls $MNT >/dev/null; echo "mount back: exit $?"
umount $MNT
