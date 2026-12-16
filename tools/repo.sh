#!/bin/sh
# The apt repository of zfs-tierd, a static site for GitHub Pages: the
# keys, and a flat repository in deb/ (tools/repo-site.sh).
# tools/release.sh runs this in the repository container (the image of
# tools/release/Dockerfile's stage repotools, --network none): no secret
# key ever comes here. It checks every signature with the public key
# deploy/apt/zfs-tierd.asc alone (gpgv).
#
#   tools/repo.sh --key
#       the repository key's fingerprint; fails while
#       deploy/apt/zfs-tierd.asc is the placeholder or guide/install.md
#       does not show the fingerprint
#   tools/repo.sh --prepare VERSION NEW OLD WORK
#       NEW holds the release VERSION (its .debs, SHA256SUMS); OLD/vY/
#       older releases (.debs, SHA256SUMS, SHA256SUMS.asc), each
#       checked. WORK/site/deb gets the .debs of the newest releases
#       (keep in tools/repo-site.sh), Packages, Packages.gz and Release
#   tools/repo.sh --check-sig det|clear SIG DATA
#       SIG is the repository key's signature of DATA (detached, or DATA
#       clear signed)
#   tools/repo.sh --finish VERSION NEW OLD WORK
#       with NEW/SHA256SUMS.asc, WORK/sign/InRelease and
#       WORK/sign/Release.gpg (signed on the maintainer's machine): the
#       site completed and packed as NEW/zfs-tierd-repo-vVERSION.tar.gz
#       (the same bytes for the same site: sorted, one mtime
#       SOURCE_DATE_EPOCH, owner 0, gzip -n), then checked by
#       tools/pages-check.sh as the Pages workflow will check it
set -eu
cd "$(dirname "$0")/.."
export LC_ALL=C
# shellcheck source=tools/repo-site.sh
. tools/repo-site.sh

die() {
	printf 'error: %s\n' "$1" >&2
	shift
	for l; do printf '  %s\n' "$l" >&2; done
	exit 1
}

usage="usage: tools/repo.sh --key
       tools/repo.sh --prepare VERSION NEW OLD WORK
       tools/repo.sh --check-sig det|clear SIG DATA
       tools/repo.sh --finish VERSION NEW OLD WORK"
pubkey=deploy/apt/zfs-tierd.asc

home=$(mktemp -d "${TMPDIR:-/tmp}/zfs-tierd-repo.XXXXXX")
cleanup() {
	GNUPGHOME=$home gpgconf --kill all 2>/dev/null || :
	GNUPGHOME=$home gpgconf --remove-socketdir 2>/dev/null || :
	rm -rf "$home"
}
trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM
chmod 700 "$home"

# key: sets fpr and keyring (the key unarmored, for gpgv).
key() {
	fpr=$(keyfpr "$pubkey" "$home") ||
		die "$pubkey holds no public key, or more than one (the placeholder?)" \
			"make the repository key and put its public half there (the top of tools/release.sh)"
	grep -qF "$fpr" guide/install.md ||
		die "guide/install.md does not show the key's fingerprint $fpr" \
			"put it in place of FINGERPRINT-TO-BE-FILLED-IN (or the old fingerprint)"
	keyring=$home/zfs-tierd.gpg
	GNUPGHOME=$home gpg --batch --quiet --dearmor -o "$keyring" "$pubkey" || die "gpg cannot read $pubkey"
}

sha() { sha256sum <"$1" | cut -d' ' -f1; }

# sumsok DIR VERSION: DIR's .debs of VERSION match DIR/SHA256SUMS.
sumsok() {
	for s_n in $(debs "$2"); do
		[ -f "$1/$s_n" ] || die "$1/$s_n is missing"
		s_h=$(awk -v n="$s_n" '$2 == n && length($1) == 64 { print $1; c++ } END { exit c != 1 }' "$1/SHA256SUMS") ||
			die "$1/SHA256SUMS has no (or more than one) line for $s_n"
		[ "$(sha "$1/$s_n")" = "$s_h" ] || die "$1/$s_n does not match its SHA256SUMS"
	done
}

[ $# -ge 1 ] || die "what?" "$usage"
mode=$1
shift
case $mode in
--key)
	[ $# -eq 0 ] || die "--key takes nothing" "$usage"
	key
	echo "$fpr"
	exit 0
	;;
--check-sig)
	[ $# -eq 3 ] || die "--check-sig takes det|clear SIG DATA" "$usage"
	case $1 in det | clear) ;; *) die "--check-sig takes det or clear, not $1" ;; esac
	key
	if [ ! -f "$2" ] || [ -L "$2" ]; then die "$2 is no plain file"; fi
	why=$(goodsig "$1" "$2" "$3" "$fpr" "$keyring" "$home") || die "${2##*/}: $why"
	echo "${2##*/}: signed by the repository key $fpr"
	exit 0
	;;
--prepare | --finish)
	[ $# -eq 4 ] || die "$mode takes VERSION NEW OLD WORK" "$usage"
	;;
--help | -h)
	echo "$usage"
	exit 0
	;;
*) die "unknown mode $mode" "$usage" ;;
esac

version=$1 new=$2 old=$3 work=$4
echo "$version" | grep -Eq "$relversion" || die "$version is no release version" "X.Y.Z, or X.Y.Z-beta.N (also alpha, rc)"
for d in "$new" "$old"; do
	[ -d "$d" ] || die "$d is no folder"
done
key

if [ "$mode" = --prepare ]; then
	command -v dpkg-scanpackages >/dev/null || die "no dpkg-scanpackages (dpkg-dev)"
	[ -f "$new/SHA256SUMS" ] || die "$new/SHA256SUMS is missing"
	sumsok "$new" "$version"
	# The older releases (pre-releases too): older than this one,
	# newest first, each signed and matching.
	vs=$(for d in "$old"/v*/; do
		[ -d "$d" ] || continue
		v=${d%/}
		v=${v##*/v}
		echo "$v" | grep -Eq "$relversion" || die "$d: not a release's folder (vX.Y.Z, vX.Y.Z-beta.N)"
		echo "$v"
	done | vsort)
	picked=$version
	count=1
	for v in $vs; do
		[ "$v" != "$version" ] || die "$old/v$v: the new release among the older ones"
		[ "$(printf '%s\n%s\n' "$v" "$version" | vsort | head -1)" = "$version" ] ||
			die "$old/v$v is newer than $version"
		[ "$count" -lt "$keep" ] || break
		d=$old/v$v
		for f in SHA256SUMS SHA256SUMS.asc; do [ -f "$d/$f" ] || die "$d/$f is missing"; done
		why=$(goodsig det "$d/SHA256SUMS.asc" "$d/SHA256SUMS" "$fpr" "$keyring" "$home") ||
			die "v$v: SHA256SUMS.asc: $why"
		sumsok "$d" "$v"
		picked="$picked $v"
		count=$((count + 1))
		echo "v$v: SHA256SUMS signed by the repository key, .debs match"
	done
	rm -rf "$work/site" "$work/sign"
	mkdir -p "$work/site/$debdir" "$work/sign"
	for v in $picked; do
		d=$old/v$v
		[ "$v" != "$version" ] || d=$new
		for n in $(debs "$v"); do
			cp "$d/$n" "$work/site/$debdir/"
		done
	done
	(
		cd "$work/site/$debdir"
		# A flat repository needs no more than dpkg-scanpackages and a
		# Release written here.
		dpkg-scanpackages --multiversion . /dev/null 2>/dev/null >Packages
		gzip -9n <Packages >Packages.gz
		{
			echo "Origin: zfs-tierd"
			echo "Label: zfs-tierd"
			echo "Suite: stable"
			echo "Codename: stable"
			echo "Date: $(date -u -R)"
			echo "Architectures: $arches"
			echo "Description: zfs-tierd packages ($homepage)"
			echo "MD5Sum:"
			for f in Packages Packages.gz; do
				printf ' %s %s %s\n' "$(md5sum <"$f" | cut -d' ' -f1)" "$(wc -c <"$f")" "$f"
			done
			echo "SHA256:"
			for f in Packages Packages.gz; do
				printf ' %s %s %s\n' "$(sha "$f")" "$(wc -c <"$f")" "$f"
			done
		} >Release
	)
	echo "the repository in $work/site: $(echo "$picked" | sed 's/^/v/; s/ / v/g')"
	exit 0
fi

# --- --finish ---
site=$work/site
repo=$site/$debdir
for f in Packages Packages.gz Release; do
	[ -f "$repo/$f" ] || die "$repo/$f is missing: run --prepare first"
done
sumsok "$new" "$version"
why=$(goodsig det "$new/SHA256SUMS.asc" "$new/SHA256SUMS" "$fpr" "$keyring" "$home") || die "SHA256SUMS.asc: $why"
why=$(goodsig clear "$work/sign/InRelease" "$repo/Release" "$fpr" "$keyring" "$home") || die "InRelease: $why"
why=$(goodsig det "$work/sign/Release.gpg" "$repo/Release" "$fpr" "$keyring" "$home") || die "Release.gpg: $why"
cp "$work/sign/InRelease" "$work/sign/Release.gpg" "$repo/"
cp "$pubkey" "$site/zfs-tierd.asc"
cp "$keyring" "$site/zfs-tierd.gpg"
chmod 0644 "$site"/* 2>/dev/null || :
chmod 0755 "$repo"
chmod 0644 "$repo"/*
odd=$(find "$site" -mindepth 1 ! -type f ! -path "$repo")
[ -z "$odd" ] || die "$site holds more than files and $debdir/: $odd"

: "${SOURCE_DATE_EPOCH:?SOURCE_DATE_EPOCH is not set}"
tarball=$new/zfs-tierd-repo-v$version.tar.gz
# Files only (deb/X makes the folder): the tarball holds no folder entry.
(cd "$site" && find . -type f | sed 's|^\./||' | sort |
	tar --create --no-recursion --files-from=- --format=gnu --mtime="@$SOURCE_DATE_EPOCH" \
		--owner=0 --group=0 --numeric-owner --mode=0644 --no-acls --no-xattrs --no-selinux) |
	gzip -9n >"$tarball.tmp" || die "could not pack $site"
mv "$tarball.tmp" "$tarball"

# The check of the Pages workflow, on exactly these files.
chk=$work/check
rm -rf "$chk"
mkdir -p "$chk/v$version"
cp "$new/SHA256SUMS" "$new/SHA256SUMS.asc" "$tarball" "$chk/v$version/"
for d in "$old"/v*/; do
	[ -d "$d" ] || continue
	v=${d%/}
	v=${v##*/}
	mkdir -p "$chk/$v"
	cp "$d/SHA256SUMS" "$d/SHA256SUMS.asc" "$chk/$v/"
done
tools/pages-check.sh "v$version" "$chk" "$work/checked" || die "the packed repository does not pass tools/pages-check.sh (above)"
rm -rf "$chk" "$work/checked"
echo "packed: $tarball ($(du -k "$tarball" | cut -f1) KiB)"
