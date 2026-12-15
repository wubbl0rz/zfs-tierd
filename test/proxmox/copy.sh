#!/usr/bin/env bash
# Copy files into the nested Proxmox VE test VM (scp, recursive).
# Usage: test/proxmox/copy.sh <local>... <remote-path>
#   test/proxmox/copy.sh /tmp/zfs-tierd /opt/zfs-tierd/
set -euo pipefail
. "$(dirname "$0")/lib.sh"
(( $# >= 2 )) || { echo "usage: $0 <local>... <remote-path>" >&2; exit 2; }
args=("$@")
dest=${args[-1]}
unset 'args[-1]'
exec scp "${PVE_SSH_OPTS[@]}" -r -P "$PVE_SSH_PORT" "${args[@]}" "root@127.0.0.1:$dest"
