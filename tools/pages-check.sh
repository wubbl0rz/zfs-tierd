#!/bin/sh
# Checks a release's apt repository (zfs-tierd-repo-vX.tar.gz, made by
# tools/repo.sh --finish) before GitHub Pages serves it. The Pages
# workflow (.github/workflows/pages.yml) runs it from the tag's checkout;
# tools/repo.sh runs it on the tarball it packed. The tarball is not in
# SHA256SUMS (signed together with the repository), so every file in it
# must be vouched for on its own:
#
#   tools/pages-check.sh [--gh OWNER/REPO] vX RELEASES OUT
#
# RELEASES/vY/ holds each release's SHA256SUMS and SHA256SUMS.asc,
# RELEASES/vX/ also the tarball; with --gh what is missing there is
# downloaded from those GitHub releases (gh release download, GH_TOKEN).
# OUT (new) gets the checked site.
#
# The rules; a file no rule covers fails the check:
#   - vX is X.Y.Z (a pre-release has no repository)
#   - the tarball: plain files only (no folders, links, devices), names
#     NAME or deb/NAME, NAME of [A-Za-z0-9._+~-], none twice, 100 MB a
#     file, 1 GB in all
#   - key_files at the top; in deb/ deb_files (tools/repo-site.sh) and
#     .debs zfs-tierd_<version>_<arch>.deb of the newest releases (keep),
#     vX's among them, each with all its architectures
#   - each version's SHA256SUMS.asc a good signature of its SHA256SUMS
#     by deploy/apt/zfs-tierd.asc (gpgv, SHA-256 or stronger); each .deb
#     its sum there
#   - InRelease clear signed by the key, its text is Release;
#     Release.gpg the key's signature of Release; Packages and
#     Packages.gz match Release's SHA256 lines; Packages.gz is Packages;
#     each Packages entry names a .deb here with its size and SHA256 and
#     each .deb has one
#   - zfs-tierd.asc is deploy/apt/zfs-tierd.asc, zfs-tierd.gpg its
#     unarmored form; no index.html: the site has no start page
# gpg runs in a home of its own (never ~/.gnupg).
set -eu
here=$(cd "$(dirname "$0")" && pwd)
export LC_ALL=C
# shellcheck source=tools/repo-site.sh
. "$here/repo-site.sh"

die() {
	printf 'error: %s\n' "$1" >&2
	shift
	for l; do printf '  %s\n' "$l" >&2; done
	exit 1
}

usage="usage: tools/pages-check.sh [--gh OWNER/REPO] vX RELEASES OUT

  RELEASES    vY/ folders: SHA256SUMS, SHA256SUMS.asc; vX/ also
              zfs-tierd-repo-vX.tar.gz
  OUT         where the checked site goes (must not exist)
  --gh REPO   download what RELEASES lacks from REPO's releases (gh)"
gh_repo=
next=
pos=
for a; do
	if [ -n "$next" ]; then
		gh_repo=$a
		next=
		continue
	fi
	case $a in
	--help | -h)
		echo "$usage"
		exit 0
		;;
	--gh) next=gh ;;
	--gh=*) gh_repo=${a#*=} ;;
	-*) die "unknown option $a" "$(echo "$usage" | head -1)" ;;
	*) pos="$pos$a
" ;;
	esac
done
[ -z "$next" ] || die "--gh needs a value" "$(echo "$usage" | head -1)"
[ "$(printf %s "$pos" | grep -c '')" = 3 ] || die "vX, RELEASES and OUT" "$(echo "$usage" | head -1)"
tag=$(printf %s "$pos" | sed -n 1p)
rel=$(printf %s "$pos" | sed -n 2p)
out=$(printf %s "$pos" | sed -n 3p)
v=${tag#v}
if [ "v$v" != "$tag" ] || ! echo "$v" | grep -Eq "$relversion"; then die "not a release's tag: \"$tag\" (v1.2.3)"; fi
echo "$v" | grep -Eq "$finalversion" || die "$tag is a pre-release: it has no apt repository"
[ ! -e "$out" ] || die "$out is there already"

missing=
for t in tar gzip sha256sum gpg gpgv gpgconf dpkg-deb awk cmp find sort; do
	command -v "$t" >/dev/null || missing="$missing $t"
done
[ -z "$gh_repo" ] || command -v gh >/dev/null || missing="$missing gh"
[ -z "$missing" ] || die "missing:$missing"
pubkey=$here/../deploy/apt/zfs-tierd.asc
[ -f "$pubkey" ] || die "no deploy/apt/zfs-tierd.asc: the repository key's public half"

work=$(mktemp -d "${TMPDIR:-/tmp}/zfs-tierd-pages.XXXXXX")
home=$work/gnupg
cleanup() {
	if [ -d "$home" ]; then
		GNUPGHOME=$home gpgconf --kill all 2>/dev/null || :
		GNUPGHOME=$home gpgconf --remove-socketdir 2>/dev/null || :
	fi
	rm -rf "$work"
}
trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

mkdir -m 700 "$home"
fpr=$(keyfpr "$pubkey" "$home") || die "deploy/apt/zfs-tierd.asc must hold exactly one public key (the placeholder?)"
keyring=$work/zfs-tierd.gpg
GNUPGHOME=$home gpg --batch --quiet --dearmor -o "$keyring" "$pubkey" || die "gpg cannot read deploy/apt/zfs-tierd.asc"

# get VERSION NAME: RELEASES/vVERSION/NAME, downloaded with --gh.
get() {
	if [ ! -f "$rel/v$1/$2" ] && [ -n "$gh_repo" ]; then
		mkdir -p "$rel/v$1"
		gh release download "v$1" --repo "$gh_repo" --dir "$rel/v$1" --pattern "$2" >"$work/gh.log" 2>&1 ||
			die "cannot download $2 of the release v$1 ($gh_repo): $(cat "$work/gh.log")"
	fi
	[ -f "$rel/v$1/$2" ] || die "no $rel/v$1/$2"
}
sha() { sha256sum <"$1" | cut -d' ' -f1; }

# --- each release's SHA256SUMS, the trust anchor ---
checked=
sums_ok() {
	case " $checked " in *" $1 "*) return 0 ;; esac
	get "$1" SHA256SUMS
	get "$1" SHA256SUMS.asc
	why=$(goodsig det "$rel/v$1/SHA256SUMS.asc" "$rel/v$1/SHA256SUMS" "$fpr" "$keyring" "$home") ||
		die "v$1: SHA256SUMS.asc: $why"
	checked="$checked $1"
}
tb=zfs-tierd-repo-$tag.tar.gz
get "$v" "$tb"
sums_ok "$v"
tarball=$rel/v$v/$tb
echo "checking $tb"

# --- the tarball: what it holds, before anything is unpacked ---
gzip -t "$tarball" 2>/dev/null || die "$tb is no gzip file"
tar --list --verbose --numeric-owner --quoting-style=escape -zf "$tarball" >"$work/list" 2>"$work/tar.log" ||
	die "$tb is no tar file: $(cat "$work/tar.log")"
bad=$(awk -v files="$work/files" -v dd="$debdir" '
	{
		t = substr($1, 1, 1); n = $6
		if (NF != 6 || t != "-") { print "  not a plain file: " $0; next }
		b = n
		if (index(n, dd "/") == 1) b = substr(n, length(dd) + 2)
		if (b !~ /^[A-Za-z0-9._+~-]+$/ || b == "." || b == "..") { print "  unsafe name: " $6; next }
		if (seen[n]++) { print "  twice: " n; next }
		if ($3 !~ /^[0-9]+$/) { print "  no size: " $0; next }
		if ($3 > 104857600) print "  over 100 MB (GitHub Pages): " n
		total += $3
		print n >files
	}
	END { if (total > 1073741824) print "  over 1 GB in all (GitHub Pages)" }' "$work/list")
[ -z "$bad" ] || die "$tb holds what it must not:
$bad"
touch "$work/files"
site=$work/site
mkdir "$site"
tar -xzf "$tarball" -C "$site" --no-same-owner --no-same-permissions 2>"$work/tar.log" ||
	die "$tb does not unpack: $(cat "$work/tar.log")"
repo=$site/$debdir
odd=$(find "$site" -mindepth 1 ! -type f ! -path "$repo")
[ -z "$odd" ] || die "unpacked, it has more than files and $debdir/: $odd"
(cd "$site" && find . -type f | sed 's|^\./||' | sort) >"$work/found"
sort "$work/files" | cmp -s - "$work/found" || die "unpacked, its files are not those listed"

# --- every file under a rule ---
debvs=
while read -r f; do
	case " $key_files " in *" $f "*) continue ;; esac
	case $f in "$debdir"/*) ;; *) die "a file no rule covers: $f" ;; esac
	n=${f#"$debdir"/}
	case " $deb_files " in *" $n "*) continue ;; esac
	case $n in
	zfs-tierd_*_*.deb)
		x=${n#zfs-tierd_}
		a=${x##*_}
		a=${a%.deb}
		x=${x%_*}
		echo "$x" | grep -Eq "$finalversion" || die "a file no rule covers: $f"
		case " $arches " in *" $a "*) ;; *) die "a file no rule covers: $f" ;; esac
		case " $debvs " in *" $x "*) ;; *) debvs="$debvs $x" ;; esac
		;;
	*) die "a file no rule covers: $f" ;;
	esac
done <"$work/found"
for f in $key_files; do
	[ -f "$site/$f" ] || die "no $f"
done
for f in $deb_files; do
	[ -f "$repo/$f" ] || die "no $debdir/$f"
done
case " $debvs " in *" $v "*) ;; *) die "no .debs of $tag in $tb (only$debvs)" ;; esac
versions=$(echo "$debvs" | tr ' ' '\n' | grep . | vsort | tr '\n' ' ')
[ "$(echo "$versions" | awk '{ print $1 }')" = "$v" ] || die "$tb has a release newer than $tag: ${versions%% *}"
[ "$(echo "$versions" | wc -w)" -le "$keep" ] || die "$tb has more than $keep releases: $versions"

# --- the .debs, per release ---
for pv in $versions; do
	sums_ok "$pv"
	for n in $(debs "$pv"); do
		[ -f "$repo/$n" ] || die "no $debdir/$n (v$pv has it)"
		h=$(awk -v n="$n" '$2 == n && length($1) == 64 { print $1; c++ } END { exit c != 1 }' "$rel/v$pv/SHA256SUMS") ||
			die "v$pv's SHA256SUMS has no (or more than one) line for $n"
		[ "$(sha "$repo/$n")" = "$h" ] || die "$n does not match v$pv's SHA256SUMS"
	done
	echo "  v$pv: SHA256SUMS signed by the repository key; its .debs match"
done

# --- the keys ---
cmp -s "$pubkey" "$site/zfs-tierd.asc" || die "zfs-tierd.asc is not deploy/apt/zfs-tierd.asc"
cmp -s "$keyring" "$site/zfs-tierd.gpg" || die "zfs-tierd.gpg is not the key of deploy/apt/zfs-tierd.asc"
echo "  zfs-tierd.asc, zfs-tierd.gpg: the repository key $fpr"

# --- the apt metadata ---
why=$(goodsig clear "$repo/InRelease" "$repo/Release" "$fpr" "$keyring" "$home") || die "InRelease: $why"
why=$(goodsig det "$repo/Release.gpg" "$repo/Release" "$fpr" "$keyring" "$home") || die "Release.gpg: $why"
awk '/^[^ ]/ { s = ($1 == "SHA256:") } s && /^ / && NF == 3 { print $1, $2, $3 }' "$repo/Release" >"$work/release.sums"
for f in Packages Packages.gz; do
	awk -v n="$f" '$3 == n { c++ } END { exit c != 1 }' "$work/release.sums" || die "Release has no SHA256 line for $f"
done
while read -r h s n; do
	case $n in Packages | Packages.gz) ;; *) die "Release names $n, no file here" ;; esac
	if [ "$(sha "$repo/$n")" != "$h" ] || [ "$(wc -c <"$repo/$n")" -ne "$s" ]; then die "$n does not match Release"; fi
done <"$work/release.sums"
gzip -dc "$repo/Packages.gz" | cmp -s - "$repo/Packages" || die "Packages.gz is not Packages"
awk 'BEGIN { RS = "" } { f = h = z = ""; n = split($0, l, "\n")
	for (i = 1; i <= n; i++) {
		if (l[i] ~ /^Filename: /) f = substr(l[i], 11)
		if (l[i] ~ /^SHA256: /) h = substr(l[i], 9)
		if (l[i] ~ /^Size: /) z = substr(l[i], 7)
	}
	print h, z, f }' "$repo/Packages" >"$work/packages"
for pv in $versions; do
	for n in $(debs "$pv"); do
		awk -v n="./$n" '$3 == n { c++ } END { exit c != 1 }' "$work/packages" || die "Packages has no (or more than one) entry for $n"
	done
done
while read -r h z f; do
	n=${f#./}
	case $f in ./zfs-tierd_*.deb) ;; *) die "Packages names \"$f\", no .deb here" ;; esac
	if [ ! -f "$repo/$n" ] || [ "$(sha "$repo/$n")" != "$h" ] || [ "$(wc -c <"$repo/$n")" -ne "$z" ]; then
		die "Packages: $f does not match"
	fi
	[ "$(dpkg-deb --field "$repo/$n" Package)" = zfs-tierd ] || die "$n is not the package zfs-tierd"
done <"$work/packages"
[ "$(wc -l <"$work/packages")" -eq "$(grep -c '\.deb$' "$work/found")" ] || die "Packages does not list each .deb once"
echo "  InRelease and Release.gpg signed by the repository key; Packages its; each .deb in it"

mkdir -p "$(dirname "$out")"
mv "$site" "$out"
echo "the site checked into $out: versions ${versions% }, repository key $fpr"
