#!/usr/bin/env bash
# Boot the Ubuntu 26.04 matrix guest (headless) and wait until ssh works.
set -euo pipefail
cd "$(dirname "$0")"
. ./lib.sh
vm_start
wait_ssh 300
log "VM is up: $(vm_ssh uname -r)"
