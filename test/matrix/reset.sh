#!/usr/bin/env bash
# Throw away all changes since setup-u2604.sh: recreate the thin overlay on
# top of the read-only base image (stops the guest first).
# Usage: test/matrix/reset.sh [--start]
set -euo pipefail
cd "$(dirname "$0")"
. ./lib.sh
vm_reset
if [[ ${1:-} == --start ]]; then ./start.sh; fi
