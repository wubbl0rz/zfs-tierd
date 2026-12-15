#!/bin/bash
# Guest side of test/proxmox/edgecases.sh (runs in the PVE test VM only).
# In the PVE guest: does the open-file probe see files that an SMB client
# holds open through ksmbd? ksmbd shares /tank/data/smb, mounted with cifs
# (vers=3.1.1) on /mnt/smb outside the tree; client shells hold files open.
. /root/t/common.sh
DIR=/tank/data/smb
MNT=/mnt/smb
PIDS=()

note "setup: ksmbd-tools, share $DIR, cifs mount on $MNT"
DEBIAN_FRONTEND=noninteractive apt-get install -y -q ksmbd-tools >/dev/null 2>&1 || { echo "apt failed"; exit 1; }
id smbt >/dev/null 2>&1 || useradd -M -s /usr/sbin/nologin smbt
mkdir -p $DIR $MNT
chown smbt: $DIR
cat >/etc/ksmbd/ksmbd.conf <<EOF
[global]
	workgroup = TEST
[smb]
	path = $DIR
	read only = no
	force user = smbt
EOF
ksmbd.adduser -a smbt -p smbtpw >/dev/null 2>&1 || ksmbd.adduser -u smbt -p smbtpw >/dev/null
systemctl restart ksmbd || exit 1
mountpoint -q $MNT || mount -t cifs //127.0.0.1/smb $MNT -o vers=3.1.1,username=smbt,password=smbtpw || exit 1
findmnt $MNT
dpkg-query -W ksmbd-tools

note "files (4 MiB each, on the SSD); client holders through the mount, a local writer as control"
for f in w-idle w-periodic rw r-only closed untouched local-w; do head -c 4M /dev/urandom >$DIR/$f.bin; done
chown smbt: $DIR/*.bin
zpool sync tank
hold() { # <mode> <file> [periodic]: a client shell holding the file open
	if [[ ${3:-} ]]; then
		setsid bash -c "exec 3$1$2; i=0; while :; do printf '%08d\n' \$i >&3; i=\$((i + 1)); sleep 1; done" </dev/null >/dev/null 2>&1 &
	else
		setsid bash -c "exec 3$1$2; exec sleep 7200" </dev/null >/dev/null 2>&1 &
	fi
	PIDS+=($!)
}
hold '>>' $MNT/w-idle.bin
hold '>>' $MNT/w-periodic.bin periodic
hold '<>' $MNT/rw.bin
hold '<' $MNT/r-only.bin
echo appended >>$MNT/closed.bin # written and closed by the client
hold '>>' $DIR/local-w.bin       # local writer on the server side (must be seen)
sleep 5
cat /proc/fs/ksmbd/files 2>/dev/null
cat /sys/class/ksmbd-control/stats 2>/dev/null

config "00:00-23:59" 0
show() { grep -E '^(ACTION|move|skip|error|warning)|smb/|moved' | grep -vE 'subvol-|zvols' | cut -c1-200; }
note "run-once --dry-run -v (expected open: w-idle w-periodic rw local-w; move: r-only closed untouched)"
timeout -s KILL 300 $Z run-once --dry-run -v 2>&1 | show
note "check"
timeout -s KILL 300 $Z --log-format text check 2>&1 | grep -E 'open|ERROR|WARN|smb' | cut -c1-300
note "run-once --now -v"
timeout -s KILL 600 $Z run-once --now -v 2>&1 | show
for f in $DIR/*.bin; do echo "$(basename "$f"): $(vdevs tank/data "$f")"; done
note "client holders still alive and the periodic writer still writing?"
sleep 3
for p in "${PIDS[@]}"; do kill -0 "$p" 2>/dev/null && echo "pid $p alive" || echo "pid $p GONE"; done
n1=$(wc -c <$DIR/w-periodic.bin); sleep 3; n2=$(wc -c <$DIR/w-periodic.bin)
echo "w-periodic.bin size $n1 -> $n2"
kill "${PIDS[@]}" 2>/dev/null
sleep 2
note "periodic writer's lines are complete (counter without gaps)?"
tail -c +$((4 * 1024 * 1024 + 1)) $DIR/w-periodic.bin | awk '$1 + 0 != NR - 1 {bad++} END {print NR " lines, " (bad + 0) " out of order"}'
note "after the holders closed: everything moves"
timeout -s KILL 600 $Z run-once --now -v 2>&1 | show
for f in $DIR/*.bin; do echo "$(basename "$f"): $(vdevs tank/data "$f")"; done
umount $MNT
systemctl stop ksmbd
