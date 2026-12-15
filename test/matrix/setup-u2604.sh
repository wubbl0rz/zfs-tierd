#!/usr/bin/env bash
# Build the Ubuntu 26.04 guest for the version matrix: download and verify the
# official cloud image, boot it once with a cloud-init seed (root ssh key),
# install zfsutils-linux and the test dependencies from the Ubuntu archive,
# shut it down and keep the disk as the read-only base image. run.sh and
# reset.sh then work on a thin overlay on top of it.
#
# Usage: test/matrix/setup-u2604.sh [--recreate]
# Runs as a user in the kvm group, no root needed. Steps already done are
# skipped; --recreate rebuilds the base image (the download is kept).
set -euo pipefail
cd "$(dirname "$0")"
. ./lib.sh

recreate=
case ${1:-} in
  --recreate) recreate=1 ;;
  "") ;;
  *) echo "usage: $0 [--recreate]" >&2; exit 2 ;;
esac

for c in qemu-system-x86_64 qemu-img socat xorriso ssh-keygen curl sha256sum; do
  command -v "$c" >/dev/null || die "$c not found (apt-get install qemu-system-x86 qemu-utils socat xorriso openssh-client curl)"
done
[[ -r /dev/kvm && -w /dev/kvm ]] || die "no access to /dev/kvm (add the user to the group kvm)"

mkdir -p "$MX_DIR" "$U_DIR/base" "$MX_DIR/download"
[[ -f $MX_KEY ]] || ssh-keygen -q -t ed25519 -N '' -C matrix -f "$MX_KEY"

if [[ -f $U_BASE && -z $recreate ]]; then
  log "base image exists: $U_BASE (use --recreate to rebuild)"
  exit 0
fi
if vm_running; then vm_stop; fi

# Download and verification. SHA256SUMS is always fetched again, so a changed
# image upstream is noticed.
dl=$MX_DIR/download
curl -fsSL -o "$dl/SHA256SUMS" "$U_IMAGE_URL/SHA256SUMS"
curl -fsSL -o "$dl/SHA256SUMS.gpg" "$U_IMAGE_URL/SHA256SUMS.gpg"
if [[ -f $U_KEYRING ]]; then
  gpgv --keyring "$U_KEYRING" "$dl/SHA256SUMS.gpg" "$dl/SHA256SUMS" 2>"$dl/gpgv.log" ||
    die "signature of SHA256SUMS does not verify (see $dl/gpgv.log)"
  log "SHA256SUMS signature ok"
else
  log "WARNING: $U_KEYRING missing - SHA256SUMS signature not checked (apt-get install ubuntu-keyring)"
fi
sum=$(awk -v f="*$U_IMAGE" '$2 == f {print $1}' "$dl/SHA256SUMS")
[[ -n $sum ]] || die "$U_IMAGE not listed in $U_IMAGE_URL/SHA256SUMS"
if [[ ! -f $dl/$U_IMAGE ]] || ! echo "$sum  $dl/$U_IMAGE" | sha256sum -c --status; then
  log "downloading $U_IMAGE_URL/$U_IMAGE"
  progress=(-sS)
  [[ -t 2 ]] && progress=(--progress-bar)
  curl -fL "${progress[@]}" -o "$dl/$U_IMAGE.part" "$U_IMAGE_URL/$U_IMAGE"
  echo "$sum  $dl/$U_IMAGE.part" | sha256sum -c --status || die "checksum mismatch for $U_IMAGE"
  mv "$dl/$U_IMAGE.part" "$dl/$U_IMAGE"
fi
log "image checksum ok ($sum)"

# Cloud-init seed: root logs in with our key; the default user is not used.
seed=$U_DIR/seed
rm -rf "$seed"
mkdir -p "$seed"
cat >"$seed/meta-data" <<EOF
instance-id: $U_HOSTNAME-$(date +%s)
local-hostname: $U_HOSTNAME
EOF
cat >"$seed/user-data" <<EOF
#cloud-config
disable_root: false
ssh_pwauth: false
ssh_authorized_keys:
  - $(cat "$MX_KEY.pub")
EOF
xorriso -as mkisofs -quiet -output "$U_SEED" -volid cidata -joliet -rock \
  "$seed/user-data" "$seed/meta-data" 2>/dev/null || die "cannot build the seed ISO"

rm -f "$U_BASE" "$U_DISK" "$U_CONSOLE"
qemu-img convert -O qcow2 "$dl/$U_IMAGE" "$U_DISK"
qemu-img resize -q "$U_DISK" "$U_DISK_SIZE"

vm_start --seed
wait_ssh 600
log "first boot done, waiting for cloud-init"
# Exit code 2 is "done with warnings" (deprecated keys and the like).
rc=0
vm_ssh 'cloud-init status --wait --long' >&2 || rc=$?
(( rc == 0 || rc == 2 )) || die "cloud-init failed with exit code $rc (see $U_CONSOLE)"

log "installing zfsutils-linux and the test dependencies"
vm_ssh 'bash -s' <<'EOF'
set -euo pipefail
export DEBIAN_FRONTEND=noninteractive
# Nothing may change the guest behind the tests' back.
# One unit at a time: a unit missing from the image would stop the others.
for u in unattended-upgrades.service apt-daily.timer apt-daily-upgrade.timer; do
  systemctl disable --now "$u" 2>/dev/null || true
done
# A job started at boot may still hold the dpkg lock.
apt_opts=(-q -o DPkg::Lock::Timeout=600)
apt-get "${apt_opts[@]}" update
# zfs-zed is what a plain "apt install zfsutils-linux" adds as a Recommends.
apt-get "${apt_opts[@]}" install -y --no-install-recommends \
  zfsutils-linux zfs-zed util-linux bsdutils e2fsprogs udev coreutils diffutils \
  procps tar fuse3 kmod
# The base image boots without the seed: cloud-init would only wait for it.
touch /etc/cloud/cloud-init.disabled
modprobe zfs
zfs version
EOF
vm_ssh 'dpkg-query -W zfsutils-linux; uname -r' | while read -r l; do log "guest: $l"; done

vm_stop
rm -f "$U_SEED"
log "writing base image"
qemu-img convert -O qcow2 "$U_DISK" "$U_BASE"
chmod a-w "$U_BASE"
vm_reset
log "done: start with test/matrix/start.sh, run the tests with test/matrix/run.sh"
