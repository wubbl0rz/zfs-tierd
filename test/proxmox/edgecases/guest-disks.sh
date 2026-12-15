#!/bin/bash
# Guest side of test/proxmox/edgecases.sh (runs in the PVE test VM only).
# In the PVE guest: VM (qcow2 + raw) and CT (raw, loop) disks on a
# Proxmox directory storage inside the tiered dataset. Sub-commands, in order:
# setup open nights stopmove verify
. /root/t/common.sh
ST=/tank/data/dirstore
IMG=$ST/images
SER=/root/t/vm221-serial.log
T=/root/t/guest-disks

serial_wait() { # <timeout>: wait for a login prompt on the serial console of VM 221
	local t=$SECONDS
	until grep -q 'login:' $SER 2>/dev/null; do
		(( SECONDS - t > $1 )) && { echo "VM 221: no login prompt within $1s"; tail -5 $SER; return 1; }
		sleep 2
	done
	echo "VM 221 booted to a login prompt after $((SECONDS - t))s: $(grep -m1 'login:' $SER | tr -d '\r')"
}
sums() { # <out>: checksums of all images (VM and CT stopped)
	(cd $IMG && find . -type f -print0 | sort -z | xargs -0 sha256sum) >"$1"
	cat "$1"
}
where() { find $IMG -type f | sort | while read -r f; do printf '%s size=%s %s\n' "${f#$IMG/}" "$(stat -c %s "$f")" "$(vdevs tank/data "$f")"; done; }

case ${1:?} in
setup)
	mkdir -p $T
	note "cirros image, directory storage, VM 221 (qcow2 + raw), CT 121 (raw)"
	[[ -s $T/cirros.img ]] || curl -fsSL -o $T/cirros.img https://github.com/cirros-dev/cirros/releases/download/0.6.3/cirros-0.6.3-x86_64-disk.img || exit 1
	sha256sum $T/cirros.img
	mkdir -p $ST
	pvesm add dir dirstore --path $ST --content images,rootdir 2>/dev/null || true
	pvesm status --storage dirstore
	qm create 221 --name vm221 --memory 256 --cores 1 --scsihw virtio-scsi-pci --ostype l26 \
		--net0 virtio,bridge=vmbr1 --onboot 0 --args "-serial file:$SER" --vga std
	mkdir -p $IMG/221
	# qcow2 with metadata preallocation: the file is 2 GiB long (>= 1 GiB, the "large open file" limit)
	qemu-img convert -O qcow2 -o preallocation=metadata $T/cirros.img $IMG/221/vm-221-disk-0.qcow2
	qemu-img resize -q --preallocation=metadata $IMG/221/vm-221-disk-0.qcow2 2G
	qm set 221 --scsi0 dirstore:221/vm-221-disk-0.qcow2 --boot order=scsi0
	# raw data disk, 1.5 GiB, 300 MiB of it written
	qm set 221 --scsi1 dirstore:2,format=raw
	raw=$(ls $IMG/221/*.raw)
	truncate -s 1536M "$raw"
	dd if=/dev/urandom of="$raw" bs=1M count=300 conv=notrunc status=none
	tpl=$(pveam list local | awk '/alpine-.*_amd64/ {print $1}' | sort -V | tail -1)
	pct create 121 "$tpl" --hostname rawct --rootfs dirstore:2 --memory 256 --swap 0 --cores 1 \
		--unprivileged 1 --net0 name=eth0,bridge=vmbr1,ip=10.10.10.121/24,gw=10.10.10.1 >/dev/null
	qm config 221; pct config 121
	zpool sync tank
	where
	;;
open)
	note "start VM 221 and CT 121; dry run and run-once while they run"
	rm -f $SER
	qm start 221 && serial_wait 300
	pct start 121; sleep 5
	losetup -l
	ls -l /proc/$(cat /var/run/qemu-server/221.pid)/fd | grep dirstore
	config "00:00-23:59" 0
	TAIL=40 run_t 300 run-once --dry-run -v
	# a writer inside the CT during the run
	pct exec 121 -- sh -c 'dd if=/dev/urandom of=/big bs=1M count=300 2>/dev/null; sync; sha256sum /big >/big.sha' &
	W=$!
	TAIL=50 run_t 600 run-once --now -v
	wait $W
	pct exec 121 -- sh -c 'sha256sum -c /big.sha'
	where
	cat /opt/zfs-tierd/open-files.json
	;;
nights)
	note "open-for-N-nights: next nights by moving the clock forward (VM and CT keep running)"
	timedatectl set-ntp false
	clock_mark
	for n in 2 3 4; do
		date -s '+1 day' >/dev/null
		note "night $n: $(date)"
		TAIL=25 run_t 600 run-once --now
		jq -c '.datasets[] | to_entries[] | {p: .value.path, n: .value.nights, l: .value.last}' /opt/zfs-tierd/open-files.json 2>/dev/null ||
			cat /opt/zfs-tierd/open-files.json
	done
	TAIL=25 run_t 300 run-once --dry-run
	TAIL=40 run_t 300 check
	note "daemon log"
	daemon_run 'WARN|ERROR|run finished'
	;;
stopmove)
	note "stop VM and CT, images must move now"
	clock_restore
	timedatectl set-ntp true
	echo "clock: $(date)"
	qm shutdown 221 --timeout 60 || qm stop 221
	pct stop 121
	losetup -l
	sums $T/sha.before
	where
	TAIL=40 run_t 900 run-once --now -v
	where
	cat /opt/zfs-tierd/open-files.json
	TAIL=20 run_t 300 check
	;;
verify)
	note "checksums after the move, then boot VM and CT again"
	echo 3 >/proc/sys/vm/drop_caches
	sums $T/sha.after >/dev/null
	diff $T/sha.before $T/sha.after && echo "RESULT: image checksums identical" || echo "RESULT: IMAGE CHECKSUM MISMATCH"
	qemu-img check $IMG/221/vm-221-disk-0.qcow2
	zpool scrub -w tank; zpool status -x tank
	rm -f $SER
	qm start 221 && serial_wait 300
	pct start 121; sleep 3
	pct exec 121 -- sh -c 'sha256sum -c /big.sha'
	qm stop 221; pct stop 121
	;;
esac
