#!/bin/bash
# Guest side of test/proxmox/edgecases.sh (runs in the PVE test VM only).
# In the PVE guest: the running daemon across DST changes (Europe/Berlin,
# schedule 02:00-06:00). The clock jumps while the daemon runs:
#   spring forward 2027-03-28 01:55 CET   -> run at 03:00 CEST, until 06:00 CEST
#   fall back 2027-10-31 02:52 CEST (1st) -> no run before 02:00 CET (2nd), until 06:00 CET
#   clock back to now                     -> WARN "the clock went back", next run tomorrow
#   time zone changed to UTC              -> reload keeps the old zone, restart picks it up
# Takes about 20 minutes (the daemon notices a clock jump at its next wake,
# at most --recover-interval = 5 min later).
. /root/t/common.sh
DIR=/tank/data/dst
up() { cut -d. -f1 /proc/uptime; }
log_inv() { journalctl _SYSTEMD_INVOCATION_ID="$INV" --no-pager -o short-iso; }
wait_log() { # <pattern> <count> <timeout s>: wait (boot-time clock) for count matches
	local t; t=$(up)
	until (($(log_inv | grep -cE "$1") >= $2)); do
		(($(up) - t > $3)) && { echo "TIMEOUT after $3 s waiting for '$1' x$2"; return 1; }
		sleep 5
	done
	echo "'$1' x$2 after $(($(up) - t)) s (real)"
}
show() { log_inv | grep -E 'daemon started|next_run|run started|run finished|clock went back|config reloaded|WARN|ERROR' |
	grep -v zvols | sed -E 's/^([^ ]+) [^ ]+ [^:]+: /\1 /' | cut -c1-260; }
files() { mkdir -p $DIR; for i in 1 2 3; do head -c 32M /dev/urandom >"$DIR/$1-$i.bin"; done; zpool sync tank; }

note "setup: ntp off, Europe/Berlin, schedule 02:00-06:00, daemon started now"
timedatectl set-ntp false
timedatectl set-timezone Europe/Berlin
clock_mark
config "02:00-06:00" 0
files spring
cp /root/t/zfs-tierd.service /etc/systemd/system/zfs-tierd.service
systemctl daemon-reload
systemctl restart zfs-tierd
INV=$(systemctl show -p InvocationID --value zfs-tierd)
wait_log 'next_run' 1 60

note "spring forward: clock to 2027-03-28 01:55 CET (00:55 UTC) with the daemon running"
date -s '2027-03-28 00:55:00 UTC' >/dev/null; date
wait_log 'run finished' 1 900
show | tail -n 4
for f in $DIR/spring-*.bin; do echo "$(basename "$f"): $(vdevs tank/data "$f")"; done

note "fall back: clock to 2027-10-31 02:52 CEST, the first 02:52 (00:52 UTC)"
files fall
date -s '2027-10-31 00:52:00 UTC' >/dev/null; date
wait_log 'run finished' 2 1200
show | tail -n 4
for f in $DIR/fall-*.bin; do echo "$(basename "$f"): $(vdevs tank/data "$f")"; done

note "clock back to the real time with the daemon running"
clock_restore
wait_log 'clock went back' 1 420
sleep 3; show | tail -n 3

note "time zone to UTC without restart: reload, then restart"
timedatectl set-timezone UTC
systemctl reload zfs-tierd
wait_log 'config reloaded' 1 60
systemctl restart zfs-tierd
show
INV=$(systemctl show -p InvocationID --value zfs-tierd)
wait_log 'next_run' 1 60
show

note "cleanup"
systemctl stop zfs-tierd
timedatectl set-timezone Europe/Berlin
timedatectl set-ntp true
zfs get -s local -r zfs-tierd:window tank
echo "clock: $(date)"
