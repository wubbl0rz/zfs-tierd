#!/usr/bin/env bash
# ssh into the nested Proxmox VE test VM as root. Arguments are passed to ssh,
# e.g.: test/proxmox/ssh.sh zpool status tank
set -euo pipefail
. "$(dirname "$0")/lib.sh"
tty=()
[[ $# -eq 0 && -t 0 ]] && tty=(-t)
exec ssh "${PVE_SSH_OPTS[@]}" "${tty[@]}" -p "$PVE_SSH_PORT" root@127.0.0.1 "$@"
