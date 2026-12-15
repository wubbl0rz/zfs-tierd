# shellcheck shell=bash disable=SC2034,SC2054,SC2120
# Shared settings and helpers for the version matrix (run.sh) and its
# Ubuntu 26.04 guest (setup-u2604.sh, start.sh, stop.sh, reset.sh, ssh.sh,
# copy.sh). Paths, ports and sizes can be overridden through the environment.

MX_DIR=${MX_DIR:-/var/tmp/matrix}
MX_KEY=$MX_DIR/id_ed25519

U_DIR=${U_DIR:-$MX_DIR/u2604}
U_SSH_PORT=${U_SSH_PORT:-2223}
U_CPUS=${U_CPUS:-4}
U_MEM=${U_MEM:-6144}              # MiB
U_DISK_SIZE=${U_DISK_SIZE:-30G}
U_HOSTNAME=u2604

# The release channel, not the dailies: the image only changes with point
# releases and SRU rebuilds.
U_IMAGE_URL=${U_IMAGE_URL:-https://cloud-images.ubuntu.com/releases/resolute/release}
U_IMAGE=ubuntu-26.04-server-cloudimg-amd64.img
# From the Debian package ubuntu-keyring; without it only the checksum is checked.
U_KEYRING=/usr/share/keyrings/ubuntu-cloudimage-keyring.gpg

U_PIDFILE=$U_DIR/vm.pid
U_MONITOR=$U_DIR/monitor.sock
U_CONSOLE=$U_DIR/console.log
U_DISK=$U_DIR/disk.qcow2
U_BASE=$U_DIR/base/disk.qcow2
U_SEED=$U_DIR/seed.iso

log() { printf '[%(%H:%M:%S)T] %s\n' -1 "$*" >&2; }
die() { log "ERROR: $*"; exit 1; }

# The guest host key changes with every rebuild, so it is not stored.
U_SSH_OPTS=(
  -i "$MX_KEY"
  -o StrictHostKeyChecking=no
  -o UserKnownHostsFile=/dev/null
  -o LogLevel=ERROR
  -o ConnectTimeout=5
  -o ServerAliveInterval=15
  -o BatchMode=yes
)

vm_running() {
  [[ -f $U_PIDFILE ]] && kill -0 "$(cat "$U_PIDFILE")" 2>/dev/null
}

vm_ssh() {
  ssh "${U_SSH_OPTS[@]}" -p "$U_SSH_PORT" root@127.0.0.1 "$@"
}

vm_copy() {
  local args=("$@") dest
  dest=${args[-1]}
  unset 'args[-1]'
  scp "${U_SSH_OPTS[@]}" -r -P "$U_SSH_PORT" "${args[@]}" "root@127.0.0.1:$dest"
}

# Wait until sshd in the guest accepts our key (default 300 s).
wait_ssh() {
  local timeout=${1:-300} start=$SECONDS
  while ! vm_ssh true 2>/dev/null; do
    vm_running || die "VM is not running (see $U_CONSOLE)"
    (( SECONDS - start > timeout )) && die "ssh not reachable after ${timeout}s (see $U_CONSOLE)"
    sleep 3
  done
}

vm_monitor() {
  printf '%s\n' "$*" | socat - "UNIX-CONNECT:$U_MONITOR" >/dev/null 2>&1
}

# vm_start [--seed]: boot from the disk; with --seed also attach the
# cloud-init seed ISO (first boot in setup-u2604.sh).
vm_start() {
  if vm_running; then
    log "VM already running (pid $(cat "$U_PIDFILE"))"
    return 0
  fi
  [[ -f $U_DISK ]] || die "no disk $U_DISK - run setup-u2604.sh (or reset.sh) first"
  local args=(
    -name matrix-u2604
    -machine q35,accel=kvm
    -cpu host
    -smp "$U_CPUS"
    -m "$U_MEM"
    -rtc base=utc
    -drive "if=none,id=os,file=$U_DISK,format=qcow2,discard=unmap,cache=writeback"
    -device virtio-blk-pci,drive=os,bootindex=0
    # A fixed MAC: the netplan config cloud-init writes on the first boot
    # matches on it.
    -netdev "user,id=net0,hostname=$U_HOSTNAME,hostfwd=tcp:127.0.0.1:$U_SSH_PORT-:22"
    -device virtio-net-pci,netdev=net0,mac=52:54:00:26:04:01
    -serial "file:$U_CONSOLE"
    -monitor "unix:$U_MONITOR,server,nowait"
    -display none
    -daemonize
    -pidfile "$U_PIDFILE"
  )
  if [[ ${1:-} == --seed ]]; then
    # NoCloud finds the seed by its volume label "cidata" on any block device.
    args+=(-drive "if=virtio,file=$U_SEED,format=raw,readonly=on")
  fi
  rm -f "$U_MONITOR"
  log "starting VM (ssh 127.0.0.1:$U_SSH_PORT, $U_CPUS CPUs, $U_MEM MiB)"
  qemu-system-x86_64 "${args[@]}" || die "qemu failed to start"
}

# Shut the guest down cleanly: ssh poweroff, after 60 s ACPI powerdown over the
# QEMU monitor, after the timeout (default 120 s) "quit".
vm_stop() {
  local timeout=${1:-120} start pid acpi=
  vm_running || { log "VM is not running"; rm -f "$U_PIDFILE"; return 0; }
  pid=$(cat "$U_PIDFILE")
  log "shutting down guest"
  vm_ssh 'systemctl poweroff' 2>/dev/null || vm_monitor system_powerdown || true
  start=$SECONDS
  while kill -0 "$pid" 2>/dev/null; do
    if (( SECONDS - start > timeout )); then
      log "guest did not power off within ${timeout}s - quitting QEMU"
      vm_monitor quit || true
      sleep 3
      kill "$pid" 2>/dev/null || true
      break
    fi
    if [[ -z $acpi ]] && (( SECONDS - start >= 60 )); then
      acpi=1
      vm_monitor system_powerdown || true
    fi
    sleep 1
  done
  rm -f "$U_PIDFILE"
  log "VM stopped after $(( SECONDS - start ))s"
}

# Recreate the thin overlay on top of the read-only base image.
vm_reset() {
  [[ -f $U_BASE ]] || die "no base image $U_BASE - run setup-u2604.sh first"
  if vm_running; then vm_stop; fi
  qemu-img create -q -f qcow2 -F qcow2 -b "$U_BASE" "$U_DISK"
  log "reset to base image"
}
