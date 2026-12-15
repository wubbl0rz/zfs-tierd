#!/usr/bin/env bash
# Boot the nested Proxmox VE test VM (headless) and wait until ssh works.
# See setup.sh for an overview.
set -euo pipefail
cd "$(dirname "$0")"
. ./lib.sh
vm_start
wait_ssh 600
log "VM is up: $(vm_ssh 'pveversion 2>/dev/null || uname -r')"
