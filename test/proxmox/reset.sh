#!/usr/bin/env bash
# Throw away all changes since the base snapshot and return the nested Proxmox VE
# test VM to the state right after setup.sh (rpool, pool tank, storages,
# CT 101/102, VM 201).
#
# The base images in /var/tmp/pve/base are read-only; the VM runs on thin qcow2
# overlays on top of them, so a reset only recreates the overlays (about a second).
# Usage: test/proxmox/reset.sh [--start]
set -euo pipefail
cd "$(dirname "$0")"
. ./lib.sh

base=$PVE_DIR/base
[[ -d $base ]] || die "no base snapshot in $base - run setup.sh first"
if vm_running; then vm_stop; fi

for name in $(pve_disk_names); do
  # qemu-img create replaces an existing overlay.
  qemu-img create -q -f qcow2 -F qcow2 -b "$base/$name.qcow2" "$PVE_DIR/$name.qcow2"
done
cp "$base/efivars.fd" "$PVE_DIR/efivars.fd"
chmod u+w "$PVE_DIR/efivars.fd"
log "reset to base snapshot"

if [[ ${1:-} == --start ]]; then ./start.sh; fi
