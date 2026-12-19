#!/bin/bash
# Guest side of test/proxmox/edgecases.sh (runs in the PVE test VM only).
# In the PVE guest: which SMB client actions on a Samba share with
# vfs_fruit + streams_xattr (macOS settings) change a file's ctime and
# which make it young again for min_age: the age is the newer of btime and
# mtime, so only an action that sets the mtime counts (streams_xattr does
# for a stream write; a plain xattr changes only the ctime). Files are
# written with the clock two days back (old times), then a client lists,
# reads, writes an xattr/EA or a stream (macOS Finder data, last-used date)
# on each.
. /root/t/common.sh
DIR=/tank/data/mac
MNT=/mnt/mac
U=(-U smbt%smbtpw)

note "setup: samba with fruit/streams_xattr sharing $DIR, cifs mount on $MNT"
DEBIAN_FRONTEND=noninteractive apt-get install -y -q samba smbclient >/dev/null 2>&1 || { echo "apt failed"; exit 1; }
id smbt >/dev/null 2>&1 || useradd -M -s /usr/sbin/nologin smbt
mkdir -p $DIR $MNT
chown smbt: $DIR
cat >/etc/samba/smb.conf <<EOF
[global]
	workgroup = TEST
	server min protocol = SMB2_10
	vfs objects = catia fruit streams_xattr
	fruit:metadata = stream
	fruit:resource = stream
	fruit:posix_rename = yes
	fruit:veto_appledouble = no
	fruit:wipe_intentionally_left_blank_rfork = yes
	fruit:delete_empty_adfiles = yes
[mac]
	path = $DIR
	read only = no
	force user = smbt
EOF
printf 'smbtpw\nsmbtpw\n' | smbpasswd -s -a smbt >/dev/null
systemctl restart smbd || exit 1
mountpoint -q $MNT || mount -t cifs //127.0.0.1/mac $MNT -o vers=3.1.1,username=smbt,password=smbtpw || exit 1
dpkg-query -W samba

note "files with old times (clock two days back while writing)"
timedatectl set-ntp false
clock_mark
date -s '-2 days' >/dev/null
for f in ls read ea stream finder tag untouched; do head -c 4M /dev/urandom >$DIR/$f.bin; done
chown smbt: $DIR/*.bin
zpool sync tank
clock_restore
ct() { for f in $DIR/*.bin; do printf '%-14s %s\n' "$(basename "$f")" "$(stat -c %z "$f")"; done; }
ct >/root/t/mac.before

note "client actions"
ls -l $MNT >/dev/null; stat $MNT/ls.bin >/dev/null
smbclient //127.0.0.1/mac "${U[@]}" -c 'ls; allinfo ls.bin' >/dev/null 2>&1
cat $MNT/read.bin >/dev/null
smbclient //127.0.0.1/mac "${U[@]}" -c 'get read.bin /dev/null' >/dev/null 2>&1
setfattr -n user.test -v x $MNT/ea.bin && echo "ea: setfattr over cifs ok"
printf 'lastused' >/root/t/stream.dat
smbclient //127.0.0.1/mac "${U[@]}" -c 'put /root/t/stream.dat "stream.bin:com.apple.lastuseddate#PS"' 2>&1 | tail -n 1
head -c 60 /dev/zero >/root/t/afpinfo.dat
smbclient //127.0.0.1/mac "${U[@]}" -c 'put /root/t/afpinfo.dat "finder.bin:AFP_AfpInfo"' 2>&1 | tail -n 1
smbclient //127.0.0.1/mac "${U[@]}" -c 'put /root/t/stream.dat "tag.bin:com.apple.metadata_kMDItemUserTags"' 2>&1 | tail -n 1
sleep 1
ct >/root/t/mac.after
note "ctime before / after (young again only if the mtime changed too: see the dry run)"
join <(sort /root/t/mac.before) <(sort /root/t/mac.after) | awk '{printf "%-14s %s  %s %s\n", $1, ($2$3 == $5$6 ? "same   " : "CHANGED"), $5, $6}'
for f in $DIR/stream.bin $DIR/finder.bin $DIR/tag.bin $DIR/ea.bin; do echo "$(basename "$f"): $(getfattr -d -m - "$f" 2>/dev/null | grep -v '^#' | cut -d= -f1 | tr '\n' ' ')"; done

config "00:00-23:59" 1h
note "run-once --dry-run -v, min_age 1h"
timeout -s KILL 300 $Z run-once --dry-run -v 2>&1 | grep -E '^ACTION|mac/' | cut -c1-200
note "files already on the HDD, then a stream write (new mtime) and an xattr (ctime only): do they come back?"
timeout -s KILL 600 $Z run-once --now --min-age 0 2>&1 | tail -n 1
smbclient //127.0.0.1/mac "${U[@]}" -c 'put /root/t/stream.dat "untouched.bin:com.apple.lastuseddate#PS"' 2>&1 | tail -n 1
setfattr -n user.test2 -v y $MNT/read.bin
stat -c '%n ctime=%z' $DIR/untouched.bin $DIR/read.bin
timeout -s KILL 600 $Z run-once --now -v 2>&1 | grep -E '^ACTION|mac/|^moved|nothing' | cut -c1-200
for f in $DIR/*.bin; do echo "$(basename "$f"): $(vdevs tank/data "$f")"; done
umount $MNT
systemctl stop smbd
timedatectl set-ntp true
