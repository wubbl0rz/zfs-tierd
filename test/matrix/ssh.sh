#!/usr/bin/env bash
# ssh into the Ubuntu 26.04 matrix guest as root. Arguments are passed to ssh,
# e.g.: test/matrix/ssh.sh zfs version
set -euo pipefail
. "$(dirname "$0")/lib.sh"
tty=()
[[ $# -eq 0 && -t 0 ]] && tty=(-t)
exec ssh "${U_SSH_OPTS[@]}" "${tty[@]}" -p "$U_SSH_PORT" root@127.0.0.1 "$@"
