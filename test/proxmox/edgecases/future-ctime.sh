#!/bin/bash
# Guest side of test/proxmox/edgecases.sh (runs in the PVE test VM only).
# In the PVE guest: files with a ctime and an age (newer of btime and
# mtime) in the future.
. /root/t/common.sh
DIR=/tank/data/future-ctime
rm -rf $DIR; rm -f /opt/zfs-tierd/keep.json; mkdir -p $DIR
note "setup: clock +2 days, write future files, clock back"
timedatectl set-ntp false
clock_mark
date -s '+2 days' >/dev/null
head -c 64M /dev/urandom >$DIR/future-ssd.bin   # stays on the SSD until moved
head -c 32M /dev/urandom >$DIR/future-2.bin
head -c 32M /dev/urandom >$DIR/future-3.bin
head -c 32M /dev/urandom >$DIR/future-4.bin
zpool sync tank
clock_restore
head -c 32M /dev/urandom >$DIR/normal.bin
head -c 32M /dev/urandom >$DIR/future-mtime.bin
touch -d '+1 year' $DIR/future-mtime.bin        # mtime in the future (the age), ctime now
zpool sync tank
stat -c '%n ctime=%z mtime=%y' $DIR/*
(cd $DIR && sha256sum *.bin >/root/t/future-ctime.sha)

config "00:00-23:59" 1h
note "night 1, min_age 1h: future files and future-mtime.bin must move (not young), normal.bin stays (young)"
TAIL=20 run_t 300 run-once --dry-run -v
TAIL=30 run_t 300 check --full
TAIL=40 run_t 600 run-once --now -v
for f in $DIR/*.bin; do echo "$(basename $f): $(vdevs tank/data $f)"; done
note "night 2, --min-age 0: the rest moves"
TAIL=10 run_t 600 run-once --now --min-age 0
for f in $DIR/*.bin; do echo "$(basename $f): $(vdevs tank/data $f)"; done
note "night 3, min_age 1h: future files on the HDD must not come back (not young)"
TAIL=30 run_t 600 run-once --now -v
for f in $DIR/*.bin; do echo "$(basename $f): $(vdevs tank/data $f)"; done

note "daemon log names the future files"
daemon_run 'future|run finished|WARN|ERROR'

note "the clock passes the age of the future files: only future-mtime.bin is still warned about"
date -s '+2 days 1 hour' >/dev/null
TAIL=8 run_t 300 run-once --dry-run
clock_restore
timedatectl set-ntp true
echo "clock: $(date)"
(cd $DIR && sha256sum --quiet -c /root/t/future-ctime.sha) && echo "RESULT: checksums ok" || echo "RESULT: CHECKSUM MISMATCH"
