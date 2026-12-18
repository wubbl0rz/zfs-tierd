#!/usr/bin/env bash
# Installs, upgrades, removes and purges the zfs-tierd package from an apt
# repository built by tools/release.sh, in the nested Proxmox VE test VM.
#
# Usage (VM in base state), an unsigned flat repository of two builds
# (--build-only: no tag, no commit, no signing):
#   tools/release.sh --build-only --out "$SCRATCH/dist" 0.0.9
#   tools/release.sh --build-only --out "$SCRATCH/dist" 0.1.0
#   mkdir "$SCRATCH/repo" && cp "$SCRATCH"/dist/v*/*_amd64.deb "$SCRATCH/repo/"
#   (cd "$SCRATCH/repo" && dpkg-scanpackages -m . >Packages)
#   test/proxmox/reset.sh --start
#   test/proxmox/deb-install.sh "$SCRATCH/repo"
#   test/proxmox/reset.sh            # afterwards: throw everything away
#
# The repository needs two versions: the older one is installed first,
# then upgraded. REPO_DIR is a flat repository, or the signed site of a
# release (zfs-tierd-repo-vVERSION.tar.gz unpacked: keys at the top, the
# repository in deb/, older releases included). A signed one
# (zfs-tierd.gpg) is used with signed-by, an unsigned one with
# trusted=yes. Checks: the daemon is
# enabled and running with the default config (tiering off), the config
# survives the upgrade and the daemon restarts, remove stops it and keeps
# config and state, purge removes both. Never touches a pool: with
# tiering off the daemon only looks for windows left open by a crash.
set -euo pipefail
cd "$(dirname "$0")"
. ./lib.sh

(( $# == 1 )) && [[ -f $1/Packages || -f $1/deb/Packages ]] || { echo "usage: $0 REPO_DIR (with Packages or deb/Packages)" >&2; exit 2; }
repo=$1
vm_running || die "VM is not running: test/proxmox/start.sh"

log "copying $repo into the VM"
vm_ssh rm -rf /root/zfs-tierd-repo
./copy.sh "$repo" /root/zfs-tierd-repo

vm_ssh bash -s <<'EOF'
set -euo pipefail
fail() { echo "FAIL: $*" >&2; exit 1; }
ok() { echo "ok: $*"; }
r=/root/zfs-tierd-repo
if [[ -f $r/zfs-tierd.gpg ]]; then
	install -d -m 0755 /etc/apt/keyrings
	cp "$r/zfs-tierd.gpg" /etc/apt/keyrings/zfs-tierd.gpg
	opt="signed-by=/etc/apt/keyrings/zfs-tierd.gpg"
else
	opt="trusted=yes"
fi
d=$r
[[ -f $r/deb/Packages ]] && d=$r/deb
echo "deb [$opt] file:$d/ ./" >/etc/apt/sources.list.d/zfs-tierd.list
trap 'rm -f /etc/apt/sources.list.d/zfs-tierd.list /etc/apt/keyrings/zfs-tierd.gpg' EXIT
apt-get update -qq 2>&1 | tee /tmp/apt-update.log
grep -qi 'not signed\|NO_PUBKEY\|is not valid' /tmp/apt-update.log && fail "apt-get update: signature problem"
mapfile -t versions < <(apt-cache madison zfs-tierd | awk '{print $3}' | sort -V)
(( ${#versions[@]} >= 2 )) || fail "need two versions in the repository, got: ${versions[*]}"
old=${versions[-2]} new=${versions[-1]}
echo "versions: old $old, new $new"

# Install the older version.
DEBIAN_FRONTEND=noninteractive apt-get install -y -qq "zfs-tierd=$old"
systemctl is-enabled --quiet zfs-tierd || fail "not enabled after install"
systemctl is-active --quiet zfs-tierd || fail "not running after install"
cmp -s /etc/zfs-tierd/config.yaml /usr/share/zfs-tierd/config.example.yaml || fail "config is not the default config"
[[ $(stat -c %a /var/lib/zfs-tierd) == 700 ]] || fail "state dir mode $(stat -c %a /var/lib/zfs-tierd)"
journalctl -u zfs-tierd -b --no-pager | grep -q 'no datasets configured: tiering is off' || fail "daemon did not log that tiering is off"
systemctl show -p StatusText zfs-tierd | grep -q 'off: no datasets configured' || fail "status text"
zfs-tierd check >/tmp/check.out 2>&1 || fail "check exit $? on the off config: $(cat /tmp/check.out)"
grep -q 'tiering is off' /tmp/check.out || fail "check does not warn that tiering is off"
zfs-tierd run-once --dry-run 2>&1 | grep -q 'tiering is off' || fail "dry run does not say that tiering is off"
man -w zfs-tierd-daemon >/dev/null || fail "no man page zfs-tierd-daemon"
zcat "$(man -w zfs-tierd)" | grep -q '/etc/zfs-tierd/config.yaml' || fail "man page lacks the package path"
[[ -f /usr/share/bash-completion/completions/zfs-tierd ]] || fail "no bash completion"
ok "install $old"

# Upgrade: the config stays, the daemon restarts.
echo "# kept across upgrades" >>/etc/zfs-tierd/config.yaml
pid=$(systemctl show -p MainPID --value zfs-tierd)
DEBIAN_FRONTEND=noninteractive apt-get install -y -qq zfs-tierd
[[ $(dpkg-query -W -f '${Version}' zfs-tierd) == "$new" ]] || fail "not upgraded to $new"
tail -1 /etc/zfs-tierd/config.yaml | grep -q 'kept across upgrades' || fail "config changed by the upgrade"
systemctl is-active --quiet zfs-tierd || fail "not running after upgrade"
[[ $(systemctl show -p MainPID --value zfs-tierd) != "$pid" ]] || fail "daemon not restarted by the upgrade"
# The hardened unit: only the capabilities zfs-tierd needs.
pid=$(systemctl show -p MainPID --value zfs-tierd)
bnd=$(awk '/^CapBnd:/{print $2}' /proc/"$pid"/status)
[[ $bnd == 00000000102a000a ]] || fail "daemon CapBnd $bnd, want 00000000102a000a"
ok "upgrade to $new"

# Remove: stopped (ExecStopPost recover ran), config and state kept.
DEBIAN_FRONTEND=noninteractive apt-get remove -y -qq zfs-tierd
systemctl is-active --quiet zfs-tierd && fail "still running after remove"
[[ ! -e /usr/sbin/zfs-tierd && ! -e /usr/lib/systemd/system/zfs-tierd.service ]] || fail "files left after remove"
[[ -f /etc/zfs-tierd/config.yaml && -d /var/lib/zfs-tierd ]] || fail "config or state dir gone after remove"
journalctl -u zfs-tierd -b --no-pager | grep -q 'stopped' || fail "no stop in the journal"
ok "remove"

# Purge: config, state and the enable symlink gone.
DEBIAN_FRONTEND=noninteractive apt-get purge -y -qq zfs-tierd
[[ ! -e /etc/zfs-tierd && ! -e /var/lib/zfs-tierd ]] || fail "config or state dir left after purge"
ls /etc/systemd/system/*.wants/zfs-tierd.service 2>/dev/null && fail "enable symlink left after purge"
ok "purge"
EOF
log "deb-install: all checks passed"
