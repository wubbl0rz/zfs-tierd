#!/bin/bash
# Guest side of test/proxmox/edgecases.sh (runs in the PVE test VM only).
# In the PVE guest: NFS mounts inside the tiered tree, server unreachable.
. /root/t/common.sh
DIR=/tank/data/nfs
MNT=$DIR/nfsmnt          # directly in the tree
MNT2=$DIR/deep/a/b/nfs3  # deeper, NFSv3
SRV=/srv/nfsexp          # on rpool: ZFS object numbers collide with tank/data's

note "setup"
DEBIAN_FRONTEND=noninteractive apt-get install -y -q nfs-kernel-server >/dev/null 2>&1 || { echo "apt failed"; exit 1; }
mkdir -p $SRV $DIR/deep/a/b
grep -q nfsexp /etc/exports || echo "$SRV 10.10.10.1(rw,no_root_squash,sync,no_subtree_check)" >>/etc/exports
systemctl restart nfs-server
exportfs -ra
for i in $(seq 1 40); do head -c 4M /dev/urandom >$DIR/f$i; done
zpool sync tank
(cd $DIR && sha256sum f* >/root/t/nfs.sha)
mkdir -p $MNT $MNT2
mount -t nfs -o hard,vers=4.2 10.10.10.1:$SRV $MNT || exit 1
mount -t nfs -o hard,vers=3,nolock 10.10.10.1:$SRV $MNT2 || exit 1
findmnt -t nfs,nfs4

# (a) a writer on NFS whose inode equals a tier file's inode (other device)
python3 - $DIR $MNT >/root/t/nfs-in-tree-writer.log 2>&1 <<'EOF' &
import os, sys, time
d, m = sys.argv[1], sys.argv[2]
tier = {os.lstat(os.path.join(d, f)).st_ino: f for f in os.listdir(d) if f.startswith('f')}
fds = []
for i in range(200000):
    p = os.path.join(m, 'w%d' % i)
    fd = os.open(p, os.O_WRONLY | os.O_CREAT)
    ino = os.fstat(fd).st_ino
    if ino in tier:
        print('collision', p, ino, tier[ino], flush=True)
        os.write(fd, b'x')
        fds.append(fd)
        if len(fds) >= 3: break
        continue
    os.close(fd); os.unlink(p)
print('writer holding', len(fds), flush=True)
time.sleep(7200)
EOF
WPID=$!
for i in $(seq 1 120); do grep -q holding /root/t/nfs-in-tree-writer.log && break; sleep 1; done
cat /root/t/nfs-in-tree-writer.log
# also a writer on the NFSv3 mount and a cwd inside it
( cd $MNT2 && exec 3>$MNT2/v3file && sleep 7200 ) &
V3PID=$!
sleep 1

config "00:00-23:59" 0
note "baseline (server reachable)"
TAIL=8 run_t 120 run-once --dry-run

note "cut the server off (iptables DROP 2049 + rpcbind/mountd ports on vmbr1 address)"
iptables -I INPUT -d 10.10.10.1 -p tcp --dport 2049 -j DROP
iptables -I INPUT -d 10.10.10.1 -p udp --dport 2049 -j DROP
iptables -I OUTPUT -s 10.10.10.1 -p tcp --sport 2049 -j DROP
# prove that the mounts hang now
timeout -s KILL 15 stat -f $MNT >/dev/null 2>&1; echo "stat -f $MNT: exit $? (137 = hung)"
timeout -s KILL 15 ls $MNT2 >/dev/null 2>&1; echo "ls $MNT2: exit $? (137 = hung)"
timeout -s KILL 15 df >/dev/null 2>&1; echo "df: exit $? (137 = hung)"

TAIL=12 run_t 180 run-once --dry-run
TAIL=12 run_t 180 run-once --dry-run -v
TAIL=30 run_t 180 check
TAIL=30 run_t 300 check --full
TAIL=40 run_t 600 run-once --now -v

note "where the tier files are now (vdev0 = HDD, vdev1 = special)"
for f in f1 f2 f3; do echo "$f: $(vdevs tank/data $DIR/$f)"; done
grep collision /root/t/nfs-in-tree-writer.log | while read -r _ _ _ f; do echo "collided $f: $(vdevs tank/data $DIR/$f)"; done

note "daemon (systemd unit) with a hung mount in the tree"
cp /root/t/zfs-tierd.service /etc/systemd/system/zfs-tierd.service
systemctl daemon-reload
for i in $(seq 41 60); do head -c 4M /dev/urandom >$DIR/f$i; done
(cd $DIR && sha256sum f* >/root/t/nfs.sha)
zpool sync tank
since=$(date '+%Y-%m-%d %H:%M:%S')
systemctl start zfs-tierd
t=$SECONDS
until journalctl -u zfs-tierd --since "$since" | grep -q 'run finished'; do
	(( SECONDS - t > 300 )) && { echo "daemon: no 'run finished' within 300s"; break; }
	sleep 2
done
echo "daemon run took about $((SECONDS - t))s"
systemctl kill -s HUP zfs-tierd; sleep 3
t=$SECONDS
timeout -s KILL 400 systemctl stop zfs-tierd
echo "systemctl stop: exit $? after $((SECONDS - t))s"
journalctl -u zfs-tierd --since "$since" --no-pager | cut -c1-400 | tail -40
ps -eo pid,stat,wchan:32,cmd | grep '[z]fs-tierd' || echo "no zfs-tierd process left"
zfs get -H -s local -r zfs-tierd:window tank | grep . && echo "WINDOW LEFT OPEN" || echo "no window open"

note "restore the server"
iptables -D INPUT -d 10.10.10.1 -p tcp --dport 2049 -j DROP
iptables -D INPUT -d 10.10.10.1 -p udp --dport 2049 -j DROP
iptables -D OUTPUT -s 10.10.10.1 -p tcp --sport 2049 -j DROP
timeout -s KILL 120 ls $MNT >/dev/null; echo "mount back: exit $?"
kill $WPID $V3PID 2>/dev/null
sleep 2
umount $MNT2; umount $MNT
(cd $DIR && sha256sum --quiet -c /root/t/nfs.sha) && echo "RESULT: checksums ok" || echo "RESULT: CHECKSUM MISMATCH"
for f in f1 f41; do echo "$f: $(vdevs tank/data $DIR/$f)"; done
