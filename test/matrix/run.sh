#!/usr/bin/env bash
# Run the integration tests against the OpenZFS versions users get from their
# distribution and collect one result table.
#   u2604  Ubuntu 26.04 guest (setup-u2604.sh), zfsutils-linux from the archive
#   pve    the nested Proxmox VE VM (test/proxmox/setup.sh)
#   bpo    this machine, through test/run-integration.sh
# Usage: test/matrix/run.sh [--quick] [--only NAME,...] [-- TEST-ARGS]
#   test/matrix/run.sh --quick
#   test/matrix/run.sh --only u2604,bpo -- -run 'Check|Config'
# --quick skips the slow tests. TEST-ARGS go to the test binary, with the same
# short names as run-integration.sh (-run, -v, -count, ...). Guests are reset
# to their base image before and stopped after their run; a guest without a
# base image is reported as "not set up". The table and the raw logs go to
# /var/tmp/matrix/results/TIMESTAMP/ (results.txt, TARGET.log).
# Run as a user in the group kvm with sudo (bpo). One run at a time.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
repo=$(cd "$here/../.." && pwd)
. "$here/lib.sh"

all=(u2604 pve bpo)
quick='' only='' targs=()
while (( $# )); do
  case $1 in
    --quick) quick=1 ;;
    --only) only=${2:?--only needs NAME,...}; shift ;;
    --only=*) only=${1#*=} ;;
    --) shift; targs=("$@"); break ;;
    -h | --help) sed -n '2,/^set -euo/{/^set -euo/d;s/^# \{0,1\}//;p}' "$0"; exit 0 ;;
    *) echo "unknown argument $1 (see $0 --help)" >&2; exit 2 ;;
  esac
  shift
done
targets=("${all[@]}")
if [[ -n $only ]]; then
  IFS=, read -ra targets <<<"$only"
  for t in "${targets[@]}"; do
    [[ " ${all[*]} " == *" $t "* ]] || die "unknown target $t (known: ${all[*]})"
  done
fi

mkdir -p "$MX_DIR/results"
exec 9>"$MX_DIR/run.lock"
flock -n 9 || die "another run.sh is running"

res=$MX_DIR/results/$(date +%Y%m%d-%H%M%S)
mkdir -p "$res"
bin=$(mktemp -d "${TMPDIR:-/tmp}/matrix-bin.XXXXXX")
trap 'rm -rf "$bin"' EXIT

# The same translation as run-integration.sh, for the guests.
go_args=(-test.timeout 20m)
[[ -n $quick ]] && go_args+=(-test.short)
for a in "${targs[@]}"; do
  case $a in
    -run | -v | -count | -failfast | -short | -parallel | -run=* | -v=* | -count=* | -failfast=* | -short=* | -parallel=*) a="-test.${a#-}" ;;
  esac
  go_args+=("$a")
done

need_build=
for t in "${targets[@]}"; do [[ $t != bpo ]] && need_build=1; done
if [[ -n $need_build ]]; then
  log "building zfs-tierd and integration.test"
  # Static, so the binaries run on any guest userland.
  (cd "$repo" &&
    CGO_ENABLED=0 go build -tags testhook -o "$bin/zfs-tierd" ./cmd/zfs-tierd &&
    CGO_ENABLED=0 go test -c -tags integration -o "$bin/integration.test" ./test) ||
    die "build failed"
fi

# "zfs-2.4.1-1ubuntu1" + "zfs-kmod-2.4.1-1ubuntu1" -> "2.4.1-1ubuntu1 / 2.4.1-1ubuntu1"
zfs_versions() { sed -n 's/^zfs-kmod-//p; s/^zfs-//p' | paste -sd/ - | sed 's|/| / |'; }

u2604_ready() { [[ -f $U_BASE ]]; }
u2604_up() { vm_reset && vm_start && wait_ssh 300; }
u2604_ssh() { vm_ssh "$@"; }
u2604_copy() { vm_copy "$@"; }
u2604_down() { vm_stop; }

pve_ready() { [[ -d ${PVE_DIR:-/var/tmp/pve}/base ]]; }
pve_up() { "$repo/test/proxmox/reset.sh" && "$repo/test/proxmox/start.sh"; }
pve_ssh() { "$repo/test/proxmox/ssh.sh" "$@"; }
pve_copy() { "$repo/test/proxmox/copy.sh" "$@"; }
pve_down() { "$repo/test/proxmox/stop.sh"; }

# Every target leaves TARGET.version, TARGET.rc (test exit code) and
# TARGET.log; a missing TARGET.rc means the run did not get to the tests.
run_guest() {
  local t=$1 log=$res/$1.log
  "${t}_ready" || { echo "not set up" >"$res/$t.state"; return 0; }
  set +e
  (
    set -e
    trap '"${t}_down" >>"$log" 2>&1 || true' EXIT
    {
      "${t}_up"
      "${t}_ssh" 'rm -rf /root/it && install -d -m 0700 /root/it'
      "${t}_copy" "$bin/zfs-tierd" "$bin/integration.test" /root/it/
    } >>"$log" 2>&1
    "${t}_ssh" 'modprobe zfs && zfs version' 2>>"$log" | zfs_versions >"$res/$t.version"
    log "$t: running the tests"
    rc=0
    # shellcheck disable=SC2029 # expanded here on purpose
    "${t}_ssh" "cd /root/it && ZFS_TIERD_BIN=/root/it/zfs-tierd ./integration.test$(printf ' %q' "${go_args[@]}")" \
      >>"$log" 2>&1 || rc=$?
    echo "$rc" >"$res/$t.rc"
  )
  set -e
}

# Waits (up to 30 min) for a foreign integration run to finish: two runs on one
# machine get in each other's way. The process name is cut to 15 characters.
wait_idle() {
  local start=$SECONDS
  while pgrep -x integration.tes >/dev/null; do
    (( SECONDS - start > 1800 )) && return 1
    log "bpo: another integration run is active, waiting"
    sleep 30
  done
}

run_bpo() {
  local log=$res/bpo.log rc=0
  sudo -n true 2>/dev/null || { echo "sudo needs a password: run sudo -v first" >>"$log"; return 0; }
  wait_idle || { echo "another integration run was still active after 30 min" >>"$log"; return 0; }
  zfs version 2>/dev/null | zfs_versions >"$res/bpo.version"
  log "bpo: running the tests"
  "$repo/test/run-integration.sh" ${quick:+--quick} "${targs[@]}" >>"$log" 2>&1 || rc=$?
  echo "$rc" >"$res/bpo.rc"
}

fmt_dur() { printf '%dm%02ds' $(($1 / 60)) $(($1 % 60)); }

rows=() bad=0
for t in "${targets[@]}"; do
  log "$t: start"
  start=$SECONDS
  : >"$res/$t.log"
  if [[ $t == bpo ]]; then run_bpo; else run_guest "$t"; fi
  dur=$(fmt_dur $((SECONDS - start)))
  ver=$(cat "$res/$t.version" 2>/dev/null || true)
  failed=
  if [[ -f $res/$t.state ]]; then
    result=$(cat "$res/$t.state") dur=-
  elif [[ ! -f $res/$t.rc ]]; then
    result=ERROR failed="see $t.log: $(grep -v '^\s*$' "$res/$t.log" | tail -1 | cut -c1-80)"
  elif [[ $(cat "$res/$t.rc") == 0 ]]; then
    result=PASS
  else
    result=FAIL
    failed=$(awk '/^--- FAIL: /{print $3}' "$res/$t.log" | paste -sd' ' -)
    # The tests still running when -test.timeout hit.
    stuck=$(awk '/^panic: test timed out/ {p = 1; next}
      p && /^\t\t/ {printf "%s(timeout) ", $1; next}
      p && /^$/ {exit}' "$res/$t.log")
    failed+="${failed:+ }$stuck"
    failed=${failed% }
    [[ -n $failed ]] || failed="exit $(cat "$res/$t.rc"), see $t.log"
  fi
  rows+=("$(printf '| %-6s | %-36s | %-10s | %-8s | %s |' "$t" "${ver:--}" "$result" "$dur" "${failed:--}")")
  [[ $result == FAIL || $result == ERROR ]] && bad=1
  log "$t: $result ($dur)"
done

{
  echo "zfs-tierd $(git -C "$repo" describe --always --dirty 2>/dev/null || echo unknown)," \
    "$(date '+%Y-%m-%d %H:%M'), args: ${quick:+--quick }${targs[*]}"
  echo
  printf '| %-6s | %-36s | %-10s | %-8s | %s |\n' target "zfs userland / kmod" result duration "failed tests"
  printf '|%s|%s|%s|%s|%s|\n' -------- -------------------------------------- ------------ ---------- --------------
  printf '%s\n' "${rows[@]}"
} | tee "$res/results.txt"
log "results and logs: $res"
exit "$bad"
