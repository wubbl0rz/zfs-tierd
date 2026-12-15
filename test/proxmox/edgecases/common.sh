# shellcheck shell=bash
# Guest side of test/proxmox/edgecases.sh: shared helpers, sourced by the others.
# Sourced by the guest scripts. Refuses to run anywhere but the PVE test guest.
[[ $(hostname) == pve && -d /etc/pve ]] || { echo "NOT THE PVE GUEST - abort" >&2; exit 99; }
set -uo pipefail
Z=/opt/zfs-tierd/zfs-tierd
ts() { date '+%H:%M:%S'; }
note() { echo "=== $(ts) $*"; }
config() { # <schedule> <min_age>
	cat >/opt/zfs-tierd/config.yaml <<EOF
schedule: "$1"
batch:
  max_bytes: 512MiB
  max_seconds: 5
  max_open_ratio: 0.5
datasets:
  - name: tank/data
    enabled: true
    ssd_value: 16M
    rules:
      min_age: $2
EOF
}
# run_t <seconds> <args...>: run zfs-tierd with a hard limit, report exit and time
run_t() {
	local lim=$1 t=$SECONDS rc
	shift
	note "zfs-tierd $* (limit ${lim}s)"
	timeout -s KILL "$lim" $Z --log-format text "$@" 2>&1 | tail -n "${TAIL:-25}"
	rc=${PIPESTATUS[0]}
	note "exit=$rc after $((SECONDS - t))s $([[ $rc == 137 ]] && echo 'HUNG (killed by timeout)')"
}
# where <file>: HDD/special allocation of a file (zdb block DVAs vdev ids)
vdevs() { # <dataset> <file>
	local obj
	obj=$(stat -c %i "$2")
	zdb -ddddd "$1" "$obj" 2>/dev/null | awk '/ L0 /{split($3,a,":"); n[a[1]]++} END {for (v in n) printf "vdev%s=%d ", v, n[v]; print ""}'
}
# Clock jumps: bash's SECONDS follows the wall clock, so remember the real
# time with the boot-time clock (/proc/uptime) and restore it from there.
clock_mark() { echo "$(date +%s) $(cut -d. -f1 /proc/uptime)" >/root/t/clock.mark; }
clock_restore() { local e u; read -r e u </root/t/clock.mark; date -s "@$((e + $(cut -d. -f1 /proc/uptime) - u))" >/dev/null; echo "clock restored: $(date)"; }
# daemon_run: start the unit, wait for its first "run finished", stop it, print its log
# (by invocation ID: --since is useless after clock jumps)
daemon_run() {
	cp /root/t/zfs-tierd.service /etc/systemd/system/zfs-tierd.service
	systemctl daemon-reload
	systemctl start zfs-tierd
	local inv
	inv=$(systemctl show -p InvocationID --value zfs-tierd)
	for _ in $(seq 1 150); do
		journalctl _SYSTEMD_INVOCATION_ID=$inv | grep -q 'run finished' && break
		sleep 2
	done
	systemctl stop zfs-tierd
	journalctl _SYSTEMD_INVOCATION_ID=$inv --no-pager -o cat | grep -E "${1:-.}" | cut -c1-600
}
