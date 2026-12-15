#!/bin/bash
# Guest side of test/proxmox/edgecases.sh (runs in the PVE test VM only).
# In the PVE guest: writers on a hung NFS mount whose inode numbers
# equal tier files' inode numbers (open-file detection must not mix them up,
# nothing may stat the hung mount). Export from a fresh dataset: small object
# numbers.
. /root/t/common.sh
DIR=/tank/data/nfs
MNT=$DIR/nfsA
zfs create -o mountpoint=/srv/nfsA tank/machines/nfsA 2>/dev/null
grep -q nfsA /etc/exports || echo "/srv/nfsA 10.10.10.1(rw,no_root_squash,sync,no_subtree_check,fsid=77)" >>/etc/exports
exportfs -ra
for i in $(seq 61 100); do head -c 4M /dev/urandom >$DIR/f$i; done
zpool sync tank
(cd $DIR && sha256sum f* >/root/t/nfs.sha)
mkdir -p $MNT
mount -t nfs -o hard,vers=4.2 10.10.10.1:/srv/nfsA $MNT || exit 1
python3 - $DIR $MNT >/root/t/nfs-inode-clash-writer.log 2>&1 <<'EOF' &
import os, sys, time
d, m = sys.argv[1], sys.argv[2]
tier = {os.lstat(os.path.join(d, f)).st_ino: f for f in os.listdir(d) if f.startswith('f')}
fds = []
for i in range(3000):
    p = os.path.join(m, 'w%d' % i)
    fd = os.open(p, os.O_WRONLY | os.O_CREAT)
    ino = os.fstat(fd).st_ino
    if ino in tier:
        print('collision', p, ino, tier[ino], flush=True)
        os.write(fd, b'x'); fds.append(fd)
    else:
        os.close(fd)
print('writer holding', len(fds), flush=True)
time.sleep(7200)
EOF
WPID=$!
for i in $(seq 1 300); do grep -q holding /root/t/nfs-inode-clash-writer.log && break; sleep 1; done
grep -c collision /root/t/nfs-inode-clash-writer.log; tail -3 /root/t/nfs-inode-clash-writer.log
config "00:00-23:59" 0
note "server reachable: collided tier files must not count as open"
TAIL=4 run_t 120 run-once --dry-run
iptables -I INPUT -d 10.10.10.1 -p tcp --dport 2049 -j DROP
iptables -I OUTPUT -s 10.10.10.1 -p tcp --sport 2049 -j DROP
timeout -s KILL 15 stat -f $MNT >/dev/null 2>&1; echo "stat -f $MNT: exit $? (137 = hung)"
note "server cut off"
TAIL=4 run_t 180 run-once --dry-run
TAIL=8 run_t 180 check --full
TAIL=6 run_t 600 run-once --now
grep collision /root/t/nfs-inode-clash-writer.log | head -5 | while read -r _ _ _ f; do echo "collided $f: $(vdevs tank/data $DIR/$f)"; done
ps -eo pid,stat,wchan:30,cmd | grep '[p]ython3'
iptables -D INPUT -d 10.10.10.1 -p tcp --dport 2049 -j DROP
iptables -D OUTPUT -s 10.10.10.1 -p tcp --sport 2049 -j DROP
timeout -s KILL 120 ls $MNT >/dev/null; echo "mount back: exit $?"
kill $WPID; sleep 2; umount $MNT
(cd $DIR && sha256sum --quiet -c /root/t/nfs.sha) && echo "RESULT: checksums ok" || echo "RESULT: CHECKSUM MISMATCH"
