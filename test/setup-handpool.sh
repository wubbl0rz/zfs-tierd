#!/bin/sh
# Creates the pool "handtest" for manual testing, separate from the
# "tiertest" pool used by the automated tests and agents. Images live in
# /var/tmp/handtest so the pool survives reboots.
#
#   sudo test/setup-handpool.sh            create if missing, import if exported
#   sudo test/setup-handpool.sh --recreate destroy handtest and create it again
#
# Datasets (a mix for setup/check/dry-run):
#   handtest/data              ready (special_small_blocks=1M, recordsize=1M)
#   handtest/projects          ready, with child handtest/projects/current
#   handtest/enc               ready, encrypted, key loaded
#   handtest/vault             encrypted, key NOT loaded (locked)
#   handtest/media             not ready: recordsize 128K
#   handtest/archive           not ready: special_small_blocks not set
#
# Only ever touches the pool "handtest".
set -eu

POOL=handtest
DIR=/var/tmp/handtest

if [ "$(id -u)" -ne 0 ]; then
	echo "run as root (sudo)" >&2
	exit 1
fi

if [ "${1:-}" = "--recreate" ] && zpool list -H "$POOL" >/dev/null 2>&1; then
	zpool destroy "$POOL"
	rm -f "$DIR"/*.img
fi

if zpool list -H "$POOL" >/dev/null 2>&1; then
	echo "pool $POOL exists"
	zpool list -v "$POOL"
	exit 0
fi

newkey() {
	if [ ! -f "$1" ]; then
		head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n' > "$1"
		chmod 600 "$1"
	fi
}

# fill <dir> <count> <size>: random files, plus some small ones
fill() {
	mkdir -p "$1/docs"
	i=1
	while [ "$i" -le "$2" ]; do
		head -c "$3" /dev/urandom > "$1/file$i.bin"
		head -c 20000 /dev/urandom > "$1/docs/note$i.txt"
		i=$((i + 1))
	done
}

mkdir -p "$DIR"
if [ -f "$DIR/hdd1.img" ]; then
	zpool import -d "$DIR" "$POOL"
	echo "pool $POOL imported from $DIR"
else
	truncate -s 16G "$DIR/hdd1.img"
	truncate -s 4G "$DIR/ssd1.img" "$DIR/ssd2.img"
	# -f: single HDD + mirrored special vdev has mismatched redundancy
	# (only acceptable in a test pool).
	zpool create -f -o ashift=12 "$POOL" "$DIR/hdd1.img" special mirror "$DIR/ssd1.img" "$DIR/ssd2.img"
	ready="-o recordsize=1M -o special_small_blocks=1M"
	zfs create $ready "$POOL/data"
	zfs create $ready "$POOL/projects"
	zfs create "$POOL/projects/current"
	newkey "$DIR/enc.key"
	newkey "$DIR/vault.key"
	zfs create $ready -o encryption=on -o keyformat=hex -o keylocation="file://$DIR/enc.key" "$POOL/enc"
	zfs create $ready -o encryption=on -o keyformat=hex -o keylocation="file://$DIR/vault.key" "$POOL/vault"
	zfs create -o recordsize=128K -o special_small_blocks=1M "$POOL/media"
	zfs create -o recordsize=1M "$POOL/archive"

	fill "/$POOL/data" 5 50M
	fill "/$POOL/projects/current" 3 20M
	fill "/$POOL/enc" 2 30M
	fill "/$POOL/media" 2 40M
	zfs unmount "$POOL/vault"
	zfs unload-key "$POOL/vault"
	echo "pool $POOL created in $DIR"
fi

# Keys are not loaded automatically at boot; vault stays locked on purpose.
if [ "$(zfs get -H -o value keystatus "$POOL/enc")" = unavailable ]; then
	zfs load-key "$POOL/enc"
fi
zfs mount -a
zpool sync "$POOL"
zfs list -r -o name,used,recordsize,special_small_blocks,keystatus,mounted "$POOL"
