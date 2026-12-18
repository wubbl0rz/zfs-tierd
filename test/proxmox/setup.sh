#!/usr/bin/env bash
# Build a nested Proxmox VE 9 test VM for testing zfs-tierd on a real PVE host:
# official PVE ISO, unattended install (answer file embedded in the ISO) with a
# ZFS root mirror "rpool" on two OS disks, plus a data pool "tank"
# (HDD + special mirror of two SSDs), PVE storages, two LXC containers and a VM.
#
# Usage (as the normal user; sudo is only used for apt on the host):
#   test/proxmox/setup.sh            # build or continue building (idempotent)
#   test/proxmox/start.sh            # boot the VM (headless, daemonized)
#   test/proxmox/stop.sh             # clean shutdown (ssh poweroff, fallback QEMU monitor)
#   test/proxmox/ssh.sh [cmd...]     # ssh into the guest as root
#   test/proxmox/copy.sh <local>... <remote>   # scp files into the guest
#   test/proxmox/reset.sh [--start]  # throw away all changes, back to the base state
#   test/proxmox/screenshot.sh [out.png]       # screenshot of the VM screen
#
# Web UI: https://127.0.0.1:8006, user root (realm Linux PAM), password in
# /var/tmp/pve/root.pw. Files: /var/tmp/pve (ISO, disk images, ssh key,
# console.log, setup.log).
#
# Steps (each one is skipped when already done):
#   1. host packages (qemu, qemu-utils, ovmf, socat, xorriso, gpgv)
#   2. ssh key, latest PVE 9 ISO (SHA256 verified), proxmox-auto-install-assistant
#      (extracted from the signed PVE repo, not installed on the host)
#   3. answer.toml -> pve-auto.iso, unattended install onto os1/os2 (ZFS raid1)
#   4. no-subscription repository, ZFS ARC limit (PVE_ARC, default 3 GiB)
#   5. pool "tank", datasets tank/data and tank/machines, PVE storages
#   6. NAT bridge vmbr1 for guests, Alpine template, CT 101/102, VM 201
#   7. clean shutdown and base snapshot in /var/tmp/pve/base (used by reset.sh)
#
# Never runs zfs/zpool on the host: all ZFS work happens inside the guest.
# To rebuild from scratch: stop.sh, delete everything in /var/tmp/pve except
# proxmox-ve_*.iso and id_ed25519* (the ssh key), run setup.sh again. Keeping
# SHA256SUMS pins the ISO version; delete it to pick up a newer ISO.
set -euo pipefail
cd "$(dirname "$0")"
. ./lib.sh

mkdir -p "$PVE_DIR"
exec > >(tee -a "$PVE_DIR/setup.log") 2>&1
T0=$SECONDS
log "=== setup.sh started"

# --- 1. host packages --------------------------------------------------------
need=()
for p in qemu-system-x86 qemu-utils ovmf socat xorriso gpgv; do
  dpkg-query -W -f='${Status}' "$p" 2>/dev/null | grep -q 'ok installed' || need+=("$p")
done
if ((${#need[@]})); then
  log "installing host packages: ${need[*]}"
  sudo DEBIAN_FRONTEND=noninteractive apt-get update -q
  sudo DEBIAN_FRONTEND=noninteractive apt-get install -y -q --no-install-recommends "${need[@]}"
fi
[[ -r /dev/kvm && -w /dev/kvm ]] || die "/dev/kvm not accessible (user must be in group kvm)"

# --- 2. key, ISO, auto-install assistant ---------------------------------------
[[ -f $PVE_KEY ]] || ssh-keygen -q -t ed25519 -N '' -C pve-test -f "$PVE_KEY"

if [[ -d $PVE_DIR/base ]]; then
  log "base snapshot exists - setup already finished (use reset.sh to go back to it)"
  exit 0
fi

# Latest amd64 PVE 9.x ISO listed in SHA256SUMS (the list is fetched once, so
# a rerun does not switch to a newer ISO in the middle of a build).
[[ -f $PVE_DIR/SHA256SUMS ]] || curl -fsSL -o "$PVE_DIR/SHA256SUMS" "$PVE_ISO_URL/SHA256SUMS"
iso=$(awk '{print $2}' "$PVE_DIR/SHA256SUMS" | grep -E '^proxmox-ve_9\.[0-9]+-[0-9]+\.iso$' | sort -V | tail -1)
[[ -n $iso ]] || die "no proxmox-ve_9.x ISO in $PVE_ISO_URL/SHA256SUMS"
if [[ ! -f $PVE_DIR/$iso && ! -f $PVE_AUTO_ISO ]]; then
  log "downloading $iso"
  curl -fsSL --retry 3 -o "$PVE_DIR/$iso.part" "$PVE_ISO_URL/$iso"
  want=$(awk -v f="$iso" '$2 == f {print $1}' "$PVE_DIR/SHA256SUMS")
  have=$(sha256sum "$PVE_DIR/$iso.part" | cut -d' ' -f1)
  [[ $want == "$have" ]] || die "checksum mismatch for $iso"
  mv "$PVE_DIR/$iso.part" "$PVE_DIR/$iso"
fi

# proxmox-auto-install-assistant from the no-subscription repo: InRelease is
# checked with the Proxmox keyring, Packages.gz and the .deb by their SHA256.
# The .deb is only extracted (no Proxmox packages on the host).
tools=$PVE_DIR/tools
assistant=$tools/root/usr/bin/proxmox-auto-install-assistant
if [[ ! -x $assistant ]]; then
  log "fetching proxmox-auto-install-assistant"
  mkdir -p "$tools"
  curl -fsSL -o "$tools/keyring.gpg" "$PVE_KEYRING_URL"
  echo "$PVE_KEYRING_SHA256  $tools/keyring.gpg" | sha256sum -c --quiet
  dist=$PVE_REPO_URL/dists/trixie
  curl -fsSL -o "$tools/InRelease" "$dist/InRelease"
  gpgv --keyring "$tools/keyring.gpg" --output "$tools/Release" "$tools/InRelease" 2>/dev/null ||
    die "InRelease signature check failed"
  sum=$(awk '/^[A-Za-z]/ {sec = $1}
    sec == "SHA256:" && $3 == "pve-no-subscription/binary-amd64/Packages.gz" {print $1}' "$tools/Release")
  curl -fsSL -o "$tools/Packages.gz" "$dist/pve-no-subscription/binary-amd64/Packages.gz"
  echo "$sum  $tools/Packages.gz" | sha256sum -c --quiet
  read -r file sum < <(zcat "$tools/Packages.gz" | awk '
    /^Package: /       {p = ($2 == "proxmox-auto-install-assistant")}
    p && /^Filename: / {f = $2}
    p && /^SHA256: /   {s = $2}
    /^$/ && p && f     {print f, s; f = ""}' | sort -V | tail -1)
  [[ -n $file ]] || die "proxmox-auto-install-assistant not found in the repo"
  curl -fsSL -o "$tools/assistant.deb" "$PVE_REPO_URL/$file"
  echo "$sum  $tools/assistant.deb" | sha256sum -c --quiet
  dpkg-deb -x "$tools/assistant.deb" "$tools/root"
  log "assistant: $(basename "$file")"
fi

# --- 3. unattended installation ----------------------------------------------------
if [[ ! -f $PVE_DIR/root.pw ]]; then
  (umask 077; head -c 18 /dev/urandom | base64 | tr -d '/+=' >"$PVE_DIR/root.pw")
fi
if [[ ! -f $PVE_AUTO_ISO ]]; then
  log "preparing $PVE_AUTO_ISO from $iso"
  (umask 077; cat >"$PVE_DIR/answer.toml" <<TOML
# Answer file for the unattended PVE installation (embedded in pve-auto.iso).
[global]
keyboard = "de"
country = "de"
fqdn = "$PVE_HOSTNAME.$PVE_DOMAIN"
mailto = "root@$PVE_HOSTNAME.$PVE_DOMAIN"
timezone = "Europe/Berlin"
root-password = "$(cat "$PVE_DIR/root.pw")"
root-ssh-keys = ["$(cat "$PVE_KEY.pub")"]
reboot-on-error = false
reboot-mode = "power-off"

[network]
source = "from-dhcp"

[disk-setup]
# ZFS root mirror on the two virtio-blk OS disks only; the data disks
# (virtio-scsi, sda..sdc) stay untouched for the pool "tank".
filesystem = "zfs"
zfs.raid = "raid1"
zfs.ashift = 12
disk-list = ["vda", "vdb"]
TOML
  )
  "$assistant" validate-answer "$PVE_DIR/answer.toml"
  "$assistant" prepare-iso "$PVE_DIR/$iso" --fetch-from iso \
    --answer-file "$PVE_DIR/answer.toml" --output "$PVE_AUTO_ISO.part"
  mv "$PVE_AUTO_ISO.part" "$PVE_AUTO_ISO"
fi

if [[ ! -f $PVE_DIR/installed ]]; then
  vm_running && die "VM is running but the installation is not finished - stop it first"
  log "creating disks"
  cp "$PVE_OVMF_VARS" "$PVE_DIR/efivars.fd"
  for name in "${PVE_OS_DISKS[@]}"; do
    qemu-img create -q -f qcow2 "$PVE_DIR/$name.qcow2" "$PVE_OS_SIZE"
  done
  for d in "${PVE_DATA_DISKS[@]}"; do
    read -r name size _ <<<"$d"
    qemu-img create -q -f qcow2 "$PVE_DIR/$name.qcow2" "$size"
  done
  : >"$PVE_CONSOLE"
  vm_start --install
  t=$SECONDS
  log "installer running (QEMU exits when it powers off; look at it with screenshot.sh)"
  while vm_running; do
    (( SECONDS - t > 1800 )) && die "installation did not finish within 30 min"
    sleep 5
  done
  rm -f "$PVE_PIDFILE"
  log "installation finished ($(( SECONDS - t ))s)"
  touch "$PVE_DIR/installed"
fi

vm_start
log "waiting for ssh"
wait_ssh 900
log "guest up: $(vm_ssh pveversion)"

# guest_step <name> <check> <script>: run <script> (bash, as root) in the guest
# unless <check> succeeds there.
guest_step() {
  local name=$1 check=$2 script=$3 t=$SECONDS
  if vm_ssh "$check" >/dev/null 2>&1; then
    log "skip: $name (done)"
    return 0
  fi
  log "step: $name"
  vm_ssh 'bash -euo pipefail -s' <<<"$script" || die "step failed: $name"
  log "done: $name ($(( SECONDS - t ))s)"
}

# --- 4. repositories and ARC ----------------------------------------------------
guest_step "no-subscription repository" \
  "test -f /etc/apt/sources.list.d/pve-no-subscription.sources" '
# Without a subscription the enterprise repositories make apt update fail (401).
rm -f /etc/apt/sources.list.d/pve-enterprise.sources /etc/apt/sources.list.d/ceph.sources
cat >/etc/apt/sources.list.d/pve-no-subscription.sources <<SRC
Types: deb
URIs: http://download.proxmox.com/debian/pve
Suites: trixie
Components: pve-no-subscription
Signed-By: /usr/share/keyrings/proxmox-archive-keyring.gpg
SRC
apt-get update -q
'

guest_step "ZFS ARC limit $PVE_ARC bytes" "grep -qx 'options zfs zfs_arc_max=$PVE_ARC' /etc/modprobe.d/zfs.conf" "
# Leaves room for the containers and the VM (the installer sets about 10 % of RAM).
echo 'options zfs zfs_arc_max=$PVE_ARC' >/etc/modprobe.d/zfs.conf
echo $PVE_ARC >/sys/module/zfs/parameters/zfs_arc_max
update-initramfs -u -k all
"

# --- 5. ZFS pool and PVE storages (inside the guest only) ------------------------
byid=/dev/disk/by-id/scsi-0QEMU_QEMU_HARDDISK
guest_step "pool tank (HDD + special mirror SSD1 SSD2)" "zpool list tank" "
# -f: a single (non-redundant) HDD next to a mirrored special vdev is a
# 'mismatched replication level' for zpool; fine for a test pool.
zpool create -f -o ashift=12 -O compression=lz4 -O xattr=sa -O acltype=posixacl tank \
  ${byid}_PVEHDD1 special mirror ${byid}_PVESSD1 ${byid}_PVESSD2
# Import the pool at boot like a pool created in the PVE GUI.
systemctl enable zfs-import@tank.service
"

guest_step "datasets and storages tank-data, tank-machines" "pvesm status --storage tank-machines" "
# special_small_blocks=16M (>= recordsize): every data block goes to the SSDs.
zfs create -o recordsize=1M -o special_small_blocks=16M tank/data
zfs create tank/machines
pvesm add zfspool tank-data --pool tank/data --content rootdir,images --sparse 1
pvesm add zfspool tank-machines --pool tank/machines --content rootdir,images --sparse 1
"

# --- 6. guests -----------------------------------------------------------------
guest_step "NAT bridge vmbr1 (10.10.10.1/24) for guests" "ip link show vmbr1" '
# vmbr0 (from the installer) holds the slirp address 10.0.2.15; guests get a
# separate NAT bridge because slirp serves only that one address.
cat >>/etc/network/interfaces <<IF

auto vmbr1
iface vmbr1 inet static
	address 10.10.10.1/24
	bridge-ports none
	bridge-stp off
	bridge-fd 0
	post-up echo 1 > /proc/sys/net/ipv4/ip_forward
	post-up iptables -t nat -A POSTROUTING -s 10.10.10.0/24 -o vmbr0 -j MASQUERADE
	post-down iptables -t nat -D POSTROUTING -s 10.10.10.0/24 -o vmbr0 -j MASQUERADE
IF
ifreload -a
'

guest_step "Alpine LXC template" "pveam list local | grep -q 'alpine-.*_amd64'" '
pveam update
tpl=$(pveam available --section system | awk "\$2 ~ /^alpine-.*_amd64/ {print \$2}" | sort -V | tail -1)
[[ -n $tpl ]]
pveam download local "$tpl"
'

ct_create() { # <id> <storage>
  guest_step "container $1 on $2" "pct config $1" "
tpl=\$(pveam list local | awk '/alpine-.*_amd64/ {print \$1}' | sort -V | tail -1)
pct create $1 \"\$tpl\" --hostname ct$1 --rootfs $2:2 --memory 256 --swap 0 --cores 1 \
  --unprivileged 1 --onboot 1 --nameserver 10.0.2.3 \
  --net0 name=eth0,bridge=vmbr1,ip=10.10.10.$1/24,gw=10.10.10.1
pct start $1
"
}
ct_create 101 tank-data
ct_create 102 tank-machines

# No OS: the VM only exists to have a zvol (tank/data/vm-201-disk-0); it is
# not started (onboot 0), it would only loop in the firmware.
guest_step "VM 201 (2G disk on tank-data, no OS, not started)" "qm config 201" '
qm create 201 --name vm201 --memory 256 --cores 1 --scsihw virtio-scsi-pci \
  --scsi0 tank-data:2 --boot order=scsi0 --onboot 0
'

guest_step "start containers" "pct status 101 | grep -q running && pct status 102 | grep -q running" '
pct start 101 || true
pct start 102 || true
'

# Optional: sqlite in CT 101 (to hold a file open for writing in tests).
guest_step "sqlite in CT 101" "pct exec 101 -- which sqlite3" '
for i in $(seq 1 20); do pct exec 101 -- ping -c1 -W2 dl-cdn.alpinelinux.org >/dev/null 2>&1 && break; sleep 2; done
pct exec 101 -- apk add --no-cache sqlite || echo "WARNING: could not install sqlite in CT 101"
'

# --- 7. base snapshot ----------------------------------------------------------
vm_ssh 'pveversion; zpool status rpool tank; zfs list -o name,used,special_small_blocks,recordsize -r tank; pct list; qm list' || true
vm_stop
log "creating base snapshot in $PVE_DIR/base"
mkdir -p "$PVE_DIR/base.tmp"
for name in $(pve_disk_names); do
  mv "$PVE_DIR/$name.qcow2" "$PVE_DIR/base.tmp/$name.qcow2"
done
mv "$PVE_DIR/efivars.fd" "$PVE_DIR/base.tmp/efivars.fd"
chmod a-w "$PVE_DIR/base.tmp"/*.qcow2
mv "$PVE_DIR/base.tmp" "$PVE_DIR/base"
./reset.sh
log "=== setup.sh finished in $(( SECONDS - T0 ))s"
