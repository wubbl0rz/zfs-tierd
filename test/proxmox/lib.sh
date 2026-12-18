# Shared settings and helpers for the nested Proxmox VE test VM.
# Sourced by setup.sh, start.sh, stop.sh, ssh.sh, copy.sh and reset.sh.
# Paths, ports and sizes can be overridden through the environment.

PVE_DIR=${PVE_DIR:-/var/tmp/pve}
PVE_SSH_PORT=${PVE_SSH_PORT:-2222}
PVE_WEB_PORT=${PVE_WEB_PORT:-8006}
PVE_CPUS=${PVE_CPUS:-8}
PVE_MEM=${PVE_MEM:-10240}         # MiB
PVE_ARC=${PVE_ARC:-3221225472}    # bytes, zfs_arc_max in the guest
PVE_HOSTNAME=pve
PVE_DOMAIN=test.lan

PVE_ISO_URL=https://enterprise.proxmox.com/iso
PVE_REPO_URL=http://download.proxmox.com/debian/pve
PVE_KEYRING_URL=https://enterprise.proxmox.com/debian/proxmox-archive-keyring-trixie.gpg
PVE_KEYRING_SHA256=136673be77aba35dcce385b28737689ad64fd785a797e57897589aed08db6e45

PVE_KEY=$PVE_DIR/id_ed25519
PVE_PIDFILE=$PVE_DIR/vm.pid
PVE_MONITOR=$PVE_DIR/monitor.sock
PVE_CONSOLE=$PVE_DIR/console.log
PVE_AUTO_ISO=$PVE_DIR/pve-auto.iso

# UEFI (OVMF) with a per-VM copy of the variable store (efivars.fd).
PVE_OVMF_CODE=/usr/share/OVMF/OVMF_CODE_4M.fd
PVE_OVMF_VARS=/usr/share/OVMF/OVMF_VARS_4M.fd

# Disks. The two OS disks are virtio-blk (vda, vdb in the guest: the installer
# puts the ZFS root mirror "rpool" on exactly these). The data disks for the
# pool "tank" are on virtio-scsi, so that the rotation rate (lsblk ROTA) and a
# stable serial (/dev/disk/by-id/scsi-0QEMU_QEMU_HARDDISK_<serial>) reach the guest.
PVE_OS_DISKS=(os1 os2)
PVE_OS_SIZE=20G
#   name   size  rotation_rate serial
PVE_DATA_DISKS=(
  "hdd1  40G  7200  PVEHDD1"
  "ssd1  10G  1     PVESSD1"
  "ssd2  10G  1     PVESSD2"
)
pve_disk_names() {
  local d
  printf '%s\n' "${PVE_OS_DISKS[@]}"
  for d in "${PVE_DATA_DISKS[@]}"; do echo "${d%% *}"; done
}

log() { printf '[%(%H:%M:%S)T] %s\n' -1 "$*" >&2; }
die() { log "ERROR: $*"; exit 1; }

# Options shared by ssh and scp. The guest host key changes with every rebuild,
# so it is not stored.
PVE_SSH_OPTS=(
  -i "$PVE_KEY"
  -o StrictHostKeyChecking=no
  -o UserKnownHostsFile=/dev/null
  -o LogLevel=ERROR
  -o ConnectTimeout=5
  -o ServerAliveInterval=15
)

vm_running() {
  [[ -f $PVE_PIDFILE ]] && kill -0 "$(cat "$PVE_PIDFILE")" 2>/dev/null
}

vm_ssh() {
  ssh "${PVE_SSH_OPTS[@]}" -p "$PVE_SSH_PORT" root@127.0.0.1 "$@"
}

# Wait until sshd in the guest accepts our key (default 600 s).
wait_ssh() {
  local timeout=${1:-600} start=$SECONDS
  while ! vm_ssh true 2>/dev/null; do
    vm_running || die "VM is not running (see $PVE_CONSOLE)"
    (( SECONDS - start > timeout )) && die "ssh not reachable after ${timeout}s (see $PVE_CONSOLE)"
    sleep 3
  done
}

# Send a command to the QEMU human monitor.
vm_monitor() {
  printf '%s\n' "$*" | socat - "UNIX-CONNECT:$PVE_MONITOR" >/dev/null 2>&1
}

# vm_start [--install]: boot from the OS disks; with --install boot the
# prepared auto-install ISO instead and do not reboot (QEMU exits when the
# installer finishes).
vm_start() {
  local install=${1:-}
  if vm_running; then
    log "VM already running (pid $(cat "$PVE_PIDFILE"))"
    return 0
  fi
  [[ -f $PVE_DIR/os1.qcow2 ]] || die "no disks in $PVE_DIR - run setup.sh first"
  local args=(
    -name pve-test
    -machine q35,accel=kvm
    -cpu host
    -smp "$PVE_CPUS"
    -m "$PVE_MEM"
    -rtc base=utc
    -drive "if=pflash,format=raw,readonly=on,file=$PVE_OVMF_CODE"
    -drive "if=pflash,format=raw,file=$PVE_DIR/efivars.fd"
    -device virtio-scsi-pci,id=scsi0
    -netdev "user,id=net0,hostname=$PVE_HOSTNAME,hostfwd=tcp:127.0.0.1:$PVE_SSH_PORT-:22,hostfwd=tcp:127.0.0.1:$PVE_WEB_PORT-:8006"
    -device virtio-net-pci,netdev=net0
    -serial "file:$PVE_CONSOLE"
    -monitor "unix:$PVE_MONITOR,server,nowait"
    -display none
    -daemonize
    -pidfile "$PVE_PIDFILE"
  )
  local d name size rot serial bootidx=1
  if [[ $install == --install ]]; then
    args+=(-no-reboot
      -drive "if=none,id=cd0,file=$PVE_AUTO_ISO,format=raw,media=cdrom,readonly=on"
      -device "ide-cd,drive=cd0,bootindex=0")
  fi
  for name in "${PVE_OS_DISKS[@]}"; do
    args+=(
      -drive "if=none,id=$name,file=$PVE_DIR/$name.qcow2,format=qcow2,discard=unmap,cache=writeback"
      -device "virtio-blk-pci,drive=$name,serial=PVE${name^^},bootindex=$((bootidx++))"
    )
  done
  for d in "${PVE_DATA_DISKS[@]}"; do
    read -r name size rot serial <<<"$d"
    args+=(
      -drive "if=none,id=$name,file=$PVE_DIR/$name.qcow2,format=qcow2,discard=unmap,cache=writeback"
      -device "scsi-hd,bus=scsi0.0,drive=$name,id=dev-$name,serial=$serial,rotation_rate=$rot"
    )
  done
  rm -f "$PVE_MONITOR"
  log "starting VM${install:+ (installer)} (ssh 127.0.0.1:$PVE_SSH_PORT, web https://127.0.0.1:$PVE_WEB_PORT)"
  qemu-system-x86_64 "${args[@]}" || die "qemu failed to start"
}

# Shut the guest down cleanly: ssh poweroff, after 60 s ACPI powerdown over the
# QEMU monitor, after the timeout (default 180 s) "quit".
vm_stop() {
  local timeout=${1:-180} start pid
  vm_running || { log "VM is not running"; rm -f "$PVE_PIDFILE"; return 0; }
  pid=$(cat "$PVE_PIDFILE")
  log "shutting down guest"
  vm_ssh 'systemctl poweroff' 2>/dev/null || vm_monitor system_powerdown || true
  start=$SECONDS
  while kill -0 "$pid" 2>/dev/null; do
    if (( SECONDS - start > timeout )); then
      log "guest did not power off within ${timeout}s - quitting QEMU"
      vm_monitor quit
      sleep 3
      kill "$pid" 2>/dev/null || true
      break
    fi
    if (( SECONDS - start == 60 )); then vm_monitor system_powerdown; fi
    sleep 1
  done
  rm -f "$PVE_PIDFILE"
  log "VM stopped after $(( SECONDS - start ))s"
}

# Reboot the guest and wait until it is back (compares the boot id).
vm_reboot() {
  local old new
  old=$(vm_ssh cat /proc/sys/kernel/random/boot_id)
  log "rebooting guest"
  vm_ssh 'systemctl reboot' 2>/dev/null || true
  sleep 5
  while :; do
    wait_ssh 600
    new=$(vm_ssh cat /proc/sys/kernel/random/boot_id 2>/dev/null) || { sleep 3; continue; }
    [[ $new != "$old" ]] && break
    sleep 3
  done
  log "guest is back: $(vm_ssh uname -r)"
}
