#!/usr/bin/env bash
# Shut the Ubuntu 26.04 matrix guest down cleanly (ssh poweroff; falls back to
# ACPI powerdown and finally "quit" over the QEMU monitor).
# Usage: test/matrix/stop.sh [TIMEOUT-SECONDS]
set -euo pipefail
cd "$(dirname "$0")"
. ./lib.sh
vm_stop "${1:-120}"
