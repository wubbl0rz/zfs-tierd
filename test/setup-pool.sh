#!/bin/sh
# Creates the test pool "tiertest" from image files.
# The images live in /var/tmp/tiertest so the pool survives reboots.
#
#   sudo test/setup-pool.sh            create if missing, import if exported
#   sudo test/setup-pool.sh --recreate destroy tiertest and create it again
#
# Only ever touches the pool "tiertest".
set -eu

POOL=tiertest
DIR=/var/tmp/tiertest
KEY=$DIR/enc.key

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
	exit 0
fi

mkdir -p "$DIR"
if [ -f "$DIR/hdd1.img" ]; then
	zpool import -d "$DIR" "$POOL"
	echo "pool $POOL imported from $DIR"
else
	truncate -s 8G "$DIR/hdd1.img"
	truncate -s 4G "$DIR/ssd1.img" "$DIR/ssd2.img"
	# -f: single HDD + mirrored special vdev has mismatched redundancy
	# (only acceptable in a test pool).
	zpool create -f -o ashift=12 "$POOL" "$DIR/hdd1.img" special mirror "$DIR/ssd1.img" "$DIR/ssd2.img"
	zfs create -o recordsize=1M -o special_small_blocks=1M "$POOL/data"
	if [ ! -f "$KEY" ]; then
		head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n' > "$KEY"
		chmod 600 "$KEY"
	fi
	zfs create -o encryption=on -o keyformat=hex -o keylocation="file://$KEY" \
		-o recordsize=1M -o special_small_blocks=1M "$POOL/enc"
	echo "pool $POOL created in $DIR"
fi

# Encryption keys are not loaded automatically at boot.
if [ "$(zfs get -H -o value keystatus "$POOL/enc")" = unavailable ]; then
	zfs load-key "$POOL/enc"
fi
zfs mount -a
zpool list -v "$POOL"
