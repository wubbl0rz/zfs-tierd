#!/usr/bin/env bash
# ZFS userland packages upgraded, downgraded or half-installed while the
# mover runs. Runs in the nested Proxmox VE test VM.
#
# Usage (VM in base state, binary built from the tree under test):
#   test/proxmox/reset.sh --start
#   CGO_ENABLED=0 go build -o "$SCRATCH/zfs-tierd" ./cmd/zfs-tierd
#   test/proxmox/zfs-upgrade.sh "$SCRATCH/zfs-tierd" [scenario...]
#   test/proxmox/reset.sh            # afterwards: throw everything away
#
# Scenarios (default: all, in this order):
#   reinstall    run-once; meanwhile `apt-get install --reinstall` of all ZFS
#                userland packages, twice
#   downgrade    run-once; meanwhile downgrade the userland to the previous
#                version (kernel module stays), then upgrade it back
#   stub-open    run-once; /usr/sbin/zfs and zdb replaced by a failing stub
#                for 20 s while no window is open (the next window cannot open)
#   stub-close   run-once; the stub goes in right after a window opened (a
#                wrapper around zfs installs it after the `zfs set` of the
#                window): closing fails at its first command, the window stays
#                open (ErrCloseWindow), the daemon's recover loop must close it
#   stub-journal run-once; the stub goes in right after closing restored
#                special_small_blocks: only removing the journal fails
#   libgone      run-once; libzfs.so.7 moved away for 20 s (zfs, zpool and zdb
#                fail to load, like a half-unpacked library package)
#   daemon-reinstall  the daemon (systemd unit) runs the mover; reinstall as above
#   daemon-stub       the daemon runs the mover; stub right after a window opened
#
# The daemon (zfs-tierd.service, --recover-interval 1m via a drop-in) runs in
# every scenario: in the run-once scenarios its schedule lies outside the
# current time, so it only runs its recover loop. Checks per scenario: exit code
# and log of the run, windows closed within one recover interval
# (`zfs get -s local zfs-tierd:window`, special_small_blocks back to 16M local),
# sha256 of every file unchanged (after dropping caches). A scrub after each scenario must
# find no errors. Results: $OUT (default the scratch directory below /tmp).
# Never touches rpool; only tank/data/upgrade.
set -euo pipefail
cd "$(dirname "$0")"
. ./lib.sh

bin=${1:?usage: $0 <zfs-tierd binary> [scenario...]}
shift
scenarios=("$@")
((${#scenarios[@]})) || scenarios=(reinstall downgrade stub-open stub-close stub-journal libgone daemon-reinstall daemon-stub)
OUT=${OUT:-${TMPDIR:-/tmp}/upgrade-results}
mkdir -p "$OUT"
vm_running || die "VM is not running (test/proxmox/reset.sh --start)"

vm_ssh 'mkdir -p /opt/zfs-tierd /root/upgrade'
./copy.sh "$bin" /opt/zfs-tierd/zfs-tierd >/dev/null
./copy.sh ../../deploy/zfs-tierd.service /etc/systemd/system/zfs-tierd.service >/dev/null

# The guest side: one script with a sub-command per step.
vm_ssh 'cat >/root/upgrade/guest.sh' <<'GUEST'
#!/bin/bash
set -uo pipefail
Z=/opt/zfs-tierd/zfs-tierd
DS=tank/data
DIR=/tank/data/upgrade
W=/root/upgrade
ZFS=$W/zfs.real            # untouched copy of /usr/sbin/zfs for our own checks
NFILES=${NFILES:-320}      # x 8 MiB: a run of about a minute
PKGS="zfsutils-linux zfs-zed zfs-initramfs libzfs7linux libzpool7linux libnvpair3linux libuutil3linux"
APT="apt-get -q -y -o DPkg::Lock::Timeout=300 -o Dpkg::Options::=--force-confold"
export DEBIAN_FRONTEND=noninteractive

ts() { date '+%H:%M:%S.%3N'; }
note() { echo "$(ts) $*" | tee -a "$S/events.log"; }

config() { # <schedule>
	cat >/opt/zfs-tierd/config.yaml <<EOF
schedule: "$1"
batch:
  max_bytes: 16MiB
  max_seconds: 5
  max_open_ratio: 0.33
datasets:
  - name: $DS
    enabled: true
    ssd_value: 16M
    rules:
      min_age: 0
EOF
}

prepare() { # once: daemon unit, copies of the real binaries, debs in the cache
	cp -p /usr/sbin/zfs $ZFS
	mkdir -p /etc/systemd/system/zfs-tierd.service.d
	cat >/etc/systemd/system/zfs-tierd.service.d/upgrade.conf <<EOF
[Service]
ExecStart=
ExecStart=/opt/zfs-tierd/zfs-tierd daemon --recover-interval 1m
EOF
	systemctl daemon-reload
	cur=$(dpkg-query -W -f='${Version}' zfsutils-linux)
	prev=$(apt-cache madison zfsutils-linux | awk -v c="$cur" '$3 != c && $3 ~ /pve/ {print $3}' | sort -V |
		awk -v c="$cur" '{v[NR]=$0} END {for (i = NR; i > 0; i--) if (v[i] != c) {print v[i]; exit}}')
	echo "$cur" >$W/version.cur
	echo "$prev" >$W/version.prev
	echo "userland $cur, previous $prev, kmod $(cat /sys/module/zfs/version)"
	$APT update >/dev/null
	$APT install --reinstall --download-only $PKGS >/dev/null
	$APT install --allow-downgrades --download-only $(for p in $PKGS; do printf '%s=%s ' $p "$prev"; done) >/dev/null
	echo "debs cached: $(ls /var/cache/apt/archives/*.deb | grep -c -E 'zfs|zpool|nvpair|uutil')"
}

data() { # fresh files for one scenario, on the SSD (special_small_blocks=16M)
	rm -rf $DIR; mkdir -p $DIR
	for i in $(seq 1 $NFILES); do
		head -c 8M /dev/urandom >$DIR/f$i
	done
	zpool sync tank
	(cd $DIR && sha256sum f* >$S/sha256.before)
}

window_open() { [[ -n $($ZFS get -H -o value -s local zfs-tierd:window $DS 2>/dev/null) ]]; }
wait_window() { # wait until a window is open (timeout 120 s)
	local t=$SECONDS
	until window_open; do
		(( SECONDS - t > 120 )) && { note "no window seen within 120s"; return 1; }
		sleep 0.05
	done
}
wait_no_window() {
	local t=$SECONDS
	while window_open; do
		(( SECONDS - t > 60 )) && return 1
		sleep 0.05
	done
}

stub_on() { # zfs and zdb fail like a half-installed package
	[[ -f $W/zdb.real ]] || cp -p /usr/sbin/zdb $W/zdb.real
	printf '#!/bin/sh\necho "$0: upgrade stub: half-installed package" >&2\nexit 1\n' >$W/stub
	chmod 755 $W/stub
	cp $W/stub /usr/sbin/zfs.upgrade; mv -f /usr/sbin/zfs.upgrade /usr/sbin/zfs
	cp $W/stub /usr/sbin/zdb.upgrade; mv -f /usr/sbin/zdb.upgrade /usr/sbin/zdb
	note "stub in place (window open: $(window_open && echo yes || echo no))"
}
stub_off() { # <after seconds>
	sleep "$1"
	cp -p $ZFS /usr/sbin/zfs.upgrade; mv -f /usr/sbin/zfs.upgrade /usr/sbin/zfs
	cp -p $W/zdb.real /usr/sbin/zdb.upgrade; mv -f /usr/sbin/zdb.upgrade /usr/sbin/zdb
	note "stub removed"
	touch $W/stub.done
}
stub() { stub_on; stub_off "$1"; } # <seconds>

# stub_after <string>: install a wrapper as /usr/sbin/zfs that runs the real
# zfs and, after the first successful call whose arguments contain <string>,
# puts the stub in place before it returns, and removes it 20 s later
# (detached, so that call returns at once).
stub_after() {
	rm -rf $W/stub.done $W/stub.fired
	echo "$S" >$W/cur
	{
		echo '#!/bin/bash'
		echo "$ZFS \"\$@\"; rc=\$?"
		echo "if [[ \$rc == 0 && \" \$* \" == *\"$1\"* ]] && mkdir $W/stub.fired 2>/dev/null; then"
		echo "	export S=\$(cat $W/cur)"
		echo "	bash $W/guest.sh stub_on >/dev/null 2>&1"
		echo "	setsid bash $W/guest.sh stub_off 20 </dev/null >/dev/null 2>&1 &"
		echo 'fi'
		echo 'exit $rc'
	} >$W/wrapper
	chmod 755 $W/wrapper
	cp $W/wrapper /usr/sbin/zfs.upgrade; mv -f /usr/sbin/zfs.upgrade /usr/sbin/zfs
	note "zfs wrapper in place (stub after: $1)"
	local t=$SECONDS
	until [[ -f $W/stub.done ]]; do
		if (( SECONDS - t > 300 )); then
			cp -p $ZFS /usr/sbin/zfs.upgrade; mv -f /usr/sbin/zfs.upgrade /usr/sbin/zfs
			note "stub never triggered within 300s; real zfs restored"
			return 1
		fi
		sleep 0.5
	done
}

libgone() { # <seconds>
	local lib
	lib=$(readlink -f /lib/x86_64-linux-gnu/libzfs.so.7)
	mv "$lib" $W/libzfs.saved
	note "libzfs moved away ($lib); zfs: $(/usr/sbin/zfs version 2>&1 | head -1)"
	sleep "$1"
	mv $W/libzfs.saved "$lib"
	note "libzfs back"
}

reinstall() {
	for i in 1 2; do
		note "reinstall $i start"
		$APT install --reinstall $PKGS >>$S/apt.log 2>&1; note "reinstall $i done (rc $?)"
	done
}

downgrade() {
	local prev cur
	prev=$(cat $W/version.prev) cur=$(cat $W/version.cur)
	note "downgrade to $prev start"
	$APT install --allow-downgrades $(for p in $PKGS; do printf '%s=%s ' $p "$prev"; done) >>$S/apt.log 2>&1
	note "downgrade done (rc $?): $(zfs version 2>&1 | head -1)"
	sleep 5
	note "upgrade to $cur start"
	$APT install $(for p in $PKGS; do printf '%s=%s ' $p "$cur"; done) >>$S/apt.log 2>&1
	note "upgrade done (rc $?): $(zfs version 2>&1 | head -1)"
}

disrupt() { # <scenario>
	case $1 in
	*reinstall) wait_window; reinstall ;;
	downgrade) wait_window; downgrade ;;
	stub-open) wait_window; wait_no_window; stub 20 ;;
	stub-close | daemon-stub) stub_after "set zfs-tierd:window=" ;;
	stub-journal) stub_after "set special_small_blocks=16777216 $DS" ;;
	libgone) wait_window; wait_no_window; libgone 20 ;;
	esac
}

run() { # <scenario>
	local sc=$1 now end
	S=$W/$sc; rm -rf $S; mkdir -p $S
	if [[ $sc == daemon-* ]]; then
		now=$(date +%H:%M); end=$(date -d '+90 min' +%H:%M)
		config "$now-$end"
	else
		config "02:00-06:00"
	fi
	systemctl stop zfs-tierd 2>/dev/null
	rm -f /opt/zfs-tierd/night-*.jsonl
	data
	note "data: $NFILES files, $(du -sh $DIR | cut -f1); scenario $sc"
	local since; since=$(date '+%Y-%m-%d %H:%M:%S')
	if [[ $sc == daemon-* ]]; then
		systemctl start zfs-tierd; note "daemon started (runs the mover at once)"
		disrupt "$sc"
		# wait for the run to end (lock free = daemon idle)
		local t=$SECONDS
		until journalctl -u zfs-tierd --since "$since" -o cat | grep -qE 'run finished|aborting run|mover run (finished|failed)|run (failed|ended)'; do
			(( SECONDS - t > 900 )) && { note "run did not end within 900s"; break; }
			sleep 1
		done
		note "run ended"
	else
		systemctl start zfs-tierd; note "daemon started (recover loop only)"
		( $Z --log-format text run-once --now >$S/run.log 2>&1; echo $? >$S/rc ) &
		local pid=$!
		disrupt "$sc"
		wait $pid
		note "run-once exit code $(cat $S/rc)"
	fi
	# A window must be closed within one recover interval (1 min) after the run.
	local t=$SECONDS
	while window_open; do
		(( SECONDS - t > 150 )) && break
		sleep 1
	done
	if window_open; then note "RESULT: window STILL OPEN after $((SECONDS - t))s"
	else note "RESULT: no open window ($((SECONDS - t))s after the run)"; fi
	note "special_small_blocks: $($ZFS get -H -o value,source special_small_blocks $DS | tr '\t' ' ')"
	note "local windows on tank: $($ZFS get -H -r -s local -o name,value zfs-tierd:window tank | tr '\n\t' '; ')"
	journalctl -u zfs-tierd --since "$since" -o short-precise >$S/daemon.log
	systemctl stop zfs-tierd
	sync; echo 3 >/proc/sys/vm/drop_caches
	if (cd $DIR && sha256sum --quiet -c $S/sha256.before >$S/sha256.check 2>&1); then
		note "RESULT: checksums ok ($NFILES files)"
	else
		note "RESULT: CHECKSUM MISMATCH: $(head -5 $S/sha256.check)"
	fi
	zpool scrub -w tank
	note "scrub: $(zpool status tank | grep -E 'scan:|errors:' | tr -s ' \n' ' ')"
	note "zfs version now: $(zfs version | tr '\n' ' ')"
}

finish() {
	rm -rf $DIR
	zpool status -x tank
	$Z check 2>&1 | tail -15
}

"$@"
GUEST

log "preparing the guest"
vm_ssh 'bash /root/upgrade/guest.sh prepare'
for sc in "${scenarios[@]}"; do
  log "=== scenario $sc"
  vm_ssh "bash /root/upgrade/guest.sh run $sc" || log "scenario $sc: guest script failed"
  mkdir -p "$OUT/$sc"
  scp "${PVE_SSH_OPTS[@]}" -q -P "$PVE_SSH_PORT" "root@127.0.0.1:/root/upgrade/$sc/*" "$OUT/$sc/" || true
done
log "=== check"
vm_ssh 'bash /root/upgrade/guest.sh finish' || true
log "results in $OUT"
