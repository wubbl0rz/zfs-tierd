#!/usr/bin/env bash
# Shut the nested Proxmox VE test VM down cleanly (ssh poweroff; falls back to
# ACPI powerdown and finally "quit" over the QEMU monitor after 180 s).
set -euo pipefail
cd "$(dirname "$0")"
. ./lib.sh
vm_stop "${1:-180}"
