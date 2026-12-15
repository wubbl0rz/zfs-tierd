#!/usr/bin/env bash
# Send one command to the QEMU human monitor of the nested Proxmox VE test VM
# and print the answer. Used for fault injection in tests, e.g.:
#   test/proxmox/monitor.sh device_del dev-ssd1          # hot-unplug a data disk
#   test/proxmox/monitor.sh block_set_io_throttle hdd1 0 0 0 5 0 0
#   test/proxmox/monitor.sh system_reset                  # hard reset
#   test/proxmox/monitor.sh quit                          # power cut
# Data disk device ids: dev-hdd1, dev-ssd1, dev-ssd2; drive ids: hdd1, ssd1, ssd2.
set -euo pipefail
. "$(dirname "$0")/lib.sh"
(( $# >= 1 )) || { echo "usage: $0 <monitor command>" >&2; exit 2; }
vm_running || die "VM is not running"
# The monitor echoes the command and a prompt; drop the banner and prompts.
printf '%s\n' "$*" | socat -t 2 - "UNIX-CONNECT:$PVE_MONITOR" 2>/dev/null |
  tr -d '\r' | sed -e 's/\x1b\[[0-9;]*[A-Za-z]//g' -e '/^QEMU .* monitor/d' -e '/^(qemu)/d'
