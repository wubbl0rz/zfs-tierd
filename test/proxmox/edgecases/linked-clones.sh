#!/bin/bash
# Guest side of test/proxmox/edgecases.sh (runs in the PVE test VM only).
# In the PVE guest: Proxmox linked clones. CT 101 (tank/data, in the tree)
# becomes a template with three linked clones and one full clone; CT 102
# (tank/machines, outside the tree) a template with one linked clone; VM 201
# (zvol in tank/data) a template with one linked clone. The mover must move
# only what the clones wrote themselves: no second copy of the template's
# blocks on the HDD.
. /root/t/common.sh

alloc() { # HDD and special ALLOC of tank in bytes
	zpool sync tank
	zpool list -v -Hp tank | awk '/PVEHDD1/ {h=$3} /^\tmirror/ {s=$3} END {printf "hdd=%d special=%d\n", h, s}'
}
mib() { echo "$(( ($2 - $1) / 1048576 )) MiB"; }
bymember() { # count moved/skipped files of a -v table by top directory and reason
	awk '($1 == "moved" || $1 == "skip") && $2 ~ /\// {split($2, a, "/"); k = $1 " " a[1] " " ($1 == "skip" ? $NF : ""); n[k]++} END {for (k in n) print n[k], k}' | sort -k2
}

note "setup: 64 MiB into CT 101, templates 101 (in the tree) and 102 (outside), VM template 201"
pct exec 101 -- dd if=/dev/urandom of=/root/big bs=1M count=64 status=none
pct exec 101 -- sync
pct stop 101
pct template 101
pct stop 102
pct template 102
qm template 201
note "linked clones 111 112 113 (of 101), 122 (of 102), VM 211 (of 201); full clone 114 (of 101)"
for id in 111 112 113; do pct clone 101 $id --hostname lc$id >/dev/null; done
pct clone 102 122 --hostname lc122 >/dev/null
qm clone 201 211 --name lc211 >/dev/null
pct clone 101 114 --hostname fc114 --full >/dev/null
pct start 111; pct start 112; pct start 122; sleep 10
pct exec 111 -- dd if=/dev/urandom of=/root/own bs=1M count=8 status=none
pct exec 111 -- sync
zfs list -r -o name,origin,used,refer,readonly tank
zfs list -t snapshot -r -o name,clones tank
pct exec 111 -- sha256sum /root/big /root/own >/root/t/lc111.sha
pct exec 112 -- sha256sum /root/big >/root/t/lc112.sha

config "00:00-23:59" 0
a0=$(alloc); echo "before: $a0"
note "check (names origins and clones)"
timeout -s KILL 300 $Z --log-format text check 2>&1 | grep -E 'clone|origin|ERROR|WARN' | cut -c1-400
note "run-once --dry-run"
timeout -s KILL 300 $Z run-once --dry-run 2>&1 | tail -n 8
note "run-once --now -v (per member: moved / skipped with reason)"
timeout -s KILL 900 $Z run-once --now -v >/root/t/lc-run1.txt 2>&1
bymember </root/t/lc-run1.txt
grep -E '^(moved|error|warning)' /root/t/lc-run1.txt | grep -vE '^moved +[a-z]' | cut -c1-300
a1=$(alloc); echo "after: $a1"
read -r h0 s0 <<<"$(sed 's/[a-z]*=//g' <<<"$a0")"
read -r h1 s1 <<<"$(sed 's/[a-z]*=//g' <<<"$a1")"
echo "RESULT: HDD +$(mib "$h0" "$h1"), special $(mib "$s0" "$s1") (64 MiB template data, 8 MiB written in 111, full clone 114 ~74 MiB)"
note "second night: nothing new expected"
timeout -s KILL 600 $Z run-once --now 2>&1 | tail -n 3
a2=$(alloc); echo "after night 2: $a2"
note "clones intact and bootable"
pct exec 111 -- sha256sum -c </root/t/lc111.sha
pct exec 112 -- sha256sum -c </root/t/lc112.sha
pct stop 111; pct start 111 && pct exec 111 -- sha256sum -c </root/t/lc111.sha
pct start 114 && pct exec 114 -- sha256sum /root/big
zfs get -s local -r zfs-tierd:window tank
