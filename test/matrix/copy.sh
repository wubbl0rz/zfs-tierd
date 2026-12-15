#!/usr/bin/env bash
# Copy files into the Ubuntu 26.04 matrix guest (scp, recursive).
# Usage: test/matrix/copy.sh LOCAL... REMOTE-PATH
set -euo pipefail
. "$(dirname "$0")/lib.sh"
(( $# >= 2 )) || { echo "usage: $0 LOCAL... REMOTE-PATH" >&2; exit 2; }
vm_copy "$@"
