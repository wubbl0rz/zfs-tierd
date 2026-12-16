#!/usr/bin/env bash
# Builds the release files of zfs-tierd and its signed apt repository.
# Everything is built and signed on the maintainer's machine; the signing
# key never goes to GitHub. The release workflow only rebuilds, checks and
# publishes (.github/workflows/release.yml). Needs go (exactly the version
# in go.mod), dpkg-deb, dpkg-scanpackages (dpkg-dev), gpg, gpgv, lintian
# and, for the older releases, gh.
#
#   tools/release.sh build VERSION
#       dist/: zfs-tierd_VERSION_{amd64,arm64}.deb, the standalone
#       binaries zfs-tierd_VERSION_linux_{amd64,arm64}.tar.gz, SHA256SUMS;
#       VERSION is X.Y.Z or X.Y.Z-rcN (Debian version X.Y.Z~rcN). The
#       same commit and tools give the same bytes
#   tools/release.sh check
#       lint the .debs in dist/ (dpkg-deb, lintian if installed)
#   tools/release.sh repo DIR [--key KEYID] [--keep N] [--old DIR] [DEB ...]
#       flat apt repository in DIR: the .debs of dist/ and of the newest
#       N-1 releases on GitHub (N default 5; --old DIR: the releases in
#       DIR/TAG/ instead), signed with KEYID. With DEBs: only these;
#       without --key: unsigned (tests only)
#   tools/release.sh pack --key KEYID [SITE]
#       check dist/, sign SHA256SUMS, pack the repository SITE into
#       dist/site.tar.gz (not for a pre-release), verify all and print the
#       commands that publish the release
#   tools/release.sh verify --tag TAG --prerelease true|false
#                           --assets DIR --rebuilt DIR [--site-out DIR]
#       what the release workflow checks: the release files in --assets
#       equal the rebuild, SHA256SUMS.asc and the repository in
#       site.tar.gz are signed with deploy/apt/zfs-tierd.asc and match
#
# Environment: SOURCE_DATE_EPOCH (default: time of the last commit),
# RELEASE_PUBKEY (another public key file, tests only),
# RELEASE_ALLOW_DIRTY=1 (pack a build of uncommitted changes, tests only).
#
# Maintainer flow. Once: create the signing key offline (it signs the
# repository and SHA256SUMS; keep a backup and the revocation certificate
# gpg writes), then commit its public key and fingerprint:
#   gpg --quick-generate-key 'zfs-tierd apt repository' ed25519 sign never
#   gpg --armor --export FPR >deploy/apt/zfs-tierd.asc
#   guide/install.md: replace FINGERPRINT-TO-BE-FILLED-IN by FPR
# Every release, from a clean checkout of the commit to release:
#   tools/release.sh build 1.2.0         (or 1.2.0-rc1)
#   tools/release.sh repo site --key FPR (not for a pre-release)
#   tools/release.sh pack --key FPR site (pre-release: no site)
# then run the commands pack prints (tag, push, gh release create). The
# workflow rebuilds from the tag, needs the same files bit for bit, checks
# the signatures against deploy/apt/zfs-tierd.asc and deploys the site.
set -euo pipefail
export LC_ALL=C

here=$PWD
cd "$(dirname "$0")/.."
root=$PWD

pkg=zfs-tierd
maintainer='wubbl0rz <30373916+wubbl0rz@users.noreply.github.com>'
homepage=https://github.com/wubbl0rz/zfs-tierd
ghrepo=wubbl0rz/zfs-tierd
repo_url=https://wubbl0rz.github.io/zfs-tierd/
arches='amd64 arm64'
# Package paths, compiled into the binary (cmd/zfs-tierd/paths.go).
pkg_config=/etc/zfs-tierd/config.yaml
pkg_state=/var/lib/zfs-tierd
min_zfs=2.4.1
pubkey=${RELEASE_PUBKEY:-$root/deploy/apt/zfs-tierd.asc}
# The files of a repository made by "repo".
site_files='Packages Packages.gz Release InRelease Release.gpg zfs-tierd.asc zfs-tierd.gpg index.html'

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

die() {
	echo "release.sh: $*" >&2
	exit 1
}

need() {
	for c in "$@"; do
		command -v "$c" >/dev/null 2>&1 || die "$c not found (dpkg-scanpackages: apt install dpkg-dev; gpg: apt install gnupg)"
	done
}

usage() {
	awk 'NR > 1 && /^# Environment:/ { exit } NR > 1 { sub(/^# ?/, ""); print }' "$0" >&2
	exit 2
}

# abs PATH: PATH relative to the directory the script was started in.
abs() {
	case $1 in
	/*) printf '%s\n' "$1" ;;
	*) printf '%s\n' "$here/$1" ;;
	esac
}

sha256() {
	sha256sum "$1" | cut -d' ' -f1
}

# debversion V: the Debian version of V (X.Y.Z or vX.Y.Z, -rcN or ~rcN).
debversion() {
	local v=${1#v}
	v=${v/-rc/\~rc}
	[[ $v =~ ^[0-9]+\.[0-9]+\.[0-9]+(~rc[0-9]+)?$ ]] || die "version $1: expected X.Y.Z or X.Y.Z-rcN"
	printf '%s\n' "$v"
}

# tagof DEBVERSION: the git tag (1.0.0~rc1 → v1.0.0-rc1).
tagof() {
	printf 'v%s\n' "$(filever "$1")"
}

# filever DEBVERSION: the version in file names, as in the tag: GitHub
# renames release files with "~".
filever() {
	printf '%s\n' "${1/\~/-}"
}

# distversion: the one version of the .debs in dist/.
distversion() {
	local d v vs=""
	for d in dist/*.deb; do
		[[ -f $d ]] || die "no .deb in dist/: run tools/release.sh build VERSION first"
		v=$(dpkg-deb --field "$d" Version)
		[[ -z $vs || $vs == "$v" ]] || die "dist/ holds versions $vs and $v: run tools/release.sh build VERSION again"
		vs=$v
	done
	printf '%s\n' "$vs"
}

# repokey: check the repository's public key; sets keyfpr and keyring
# (the key unarmored, for gpgv) and gpgv_home.
repokey() {
	[[ -z ${keyfpr:-} ]] || return 0
	need gpg gpgv
	grep -qx -- '-----BEGIN PGP PUBLIC KEY BLOCK-----' "$pubkey" ||
		die "$pubkey: no public key yet: create the signing key (see the top of tools/release.sh)"
	gpgv_home=$(mktemp -d -p "$work")
	chmod 0700 "$gpgv_home"
	local list
	list=$(GNUPGHOME=$gpgv_home gpg --batch --with-colons --show-keys "$pubkey" 2>/dev/null) || die "$pubkey: not a valid public key"
	[[ $(awk -F: '$1 == "pub"' <<<"$list" | wc -l) == 1 ]] || die "$pubkey: must hold exactly one key"
	keyfpr=$(awk -F: '$1 == "fpr" { print $10; exit }' <<<"$list")
	keyring=$work/repokey.gpg
	GNUPGHOME=$gpgv_home gpg --batch --dearmor <"$pubkey" >"$keyring"
	if [[ -z ${RELEASE_PUBKEY:-} ]]; then
		grep -qF "$keyfpr" guide/install.md ||
			die "guide/install.md does not show the key's fingerprint $keyfpr: put it in place of FINGERPRINT-TO-BE-FILLED-IN"
	fi
}

# signkey KEYID: KEYID must be the repository's key.
signkey() {
	need gpg
	repokey
	local list
	list=$(gpg --batch --with-colons --list-secret-keys "$1" 2>/dev/null) || die "gpg: no secret key $1"
	[[ $(awk -F: '$1 == "sec"' <<<"$list" | wc -l) == 1 ]] || die "gpg: $1 names more than one key: give the fingerprint"
	[[ $(awk -F: '$1 == "fpr" { print $10; exit }' <<<"$list") == "$keyfpr" ]] ||
		die "gpg: $1 is not the key in $pubkey ($keyfpr)"
}

# gpgv_ok ARGS: gpgv against the repository key; prints its output on failure.
gpgv_ok() {
	if ! GNUPGHOME=$gpgv_home gpgv --keyring "$keyring" "$@" >"$work/gpgv.log" 2>&1; then
		sed 's/^/  gpgv: /' "$work/gpgv.log" >&2
		return 1
	fi
}

: "${SOURCE_DATE_EPOCH:=}"

# ldflags VERSION [package]: the -X flags of a standalone or package build.
ldflags() {
	local f="-s -w -X main.version=$1"
	if [[ ${2:-} == package ]]; then
		f="$f -X main.installedBy=deb -X main.defaultConfig=$pkg_config -X main.defaultStateDir=$pkg_state"
	fi
	printf '%s\n' "$f"
}

# goenv: the same Go and settings as every other release build.
goenv() {
	export CGO_ENABLED=0 GOTOOLCHAIN=local GOFLAGS=-mod=readonly GOAMD64=v1 GOARM64=v8.0
	unset GOEXPERIMENT
	local want
	want=$(awk '$1 == "toolchain" { t = $2 } $1 == "go" { g = "go" $2 } END { print (t != "" ? t : g) }' go.mod)
	[[ $(go env GOVERSION) == "$want" ]] ||
		die "go is $(go env GOVERSION), go.mod wants $want: a release build needs exactly that version (reproducible)"
}

# gobuild GOARCH OUT LDFLAGS: a static binary.
gobuild() {
	GOOS=linux GOARCH=$1 go build -trimpath -buildvcs=false -ldflags "$3" -o "$2" ./cmd/zfs-tierd
}

# unit: deploy/zfs-tierd.service with the package's paths.
unit() {
	awk -v cfg="$pkg_config" -v state="$pkg_state" '
		/^# Files:/ { skip = 1
			print "# Files: the config " cfg " and the state"
			print "# directory " state ", built into the binary of the package."
			print "# Other places: add --config PATH and --state-dir DIR before"
			print "# \"daemon\" in ExecStart= and before \"recover\" in ExecStopPost="
			print "# with a drop-in (systemctl edit zfs-tierd): an empty ExecStart= and"
			print "# ExecStopPost= first, then the new lines. Not --full: a full copy in"
			print "# /etc/systemd/system hides every later change of this unit."
			found = 1 }
		skip && /^# Lock files stay in \/run\./ { skip = 0 }
		!skip { gsub("/opt/zfs-tierd/zfs-tierd", "/usr/sbin/zfs-tierd"); print }
		END { if (!found || skip) exit 1 }
	' deploy/zfs-tierd.service || die "deploy/zfs-tierd.service: comment block \"# Files:\" ... \"# Lock files stay in /run.\" not found; update unit() in tools/release.sh"
}

# copyright: the license of zfs-tierd and of the Go code linked into it.
copyright() {
	echo "zfs-tierd"
	echo "Source: $homepage"
	echo "Copyright: wubbl0rz and the zfs-tierd contributors"
	echo
	if [[ -f LICENSE ]]; then
		if ! grep -q 'GNU GENERAL PUBLIC LICENSE' LICENSE || ! grep -q 'Version 3, 29 June 2007' LICENSE; then
			die "LICENSE is not the GPL-3: update copyright() in tools/release.sh"
		fi
		echo "License of zfs-tierd: GPL-3.0-or-later"
		echo
		echo " This program is free software: you can redistribute it and/or modify"
		echo " it under the terms of the GNU General Public License as published by"
		echo " the Free Software Foundation, either version 3 of the License, or"
		echo " (at your option) any later version."
		echo
		echo " On Debian systems the full text of the GNU General Public License"
		echo " version 3 is in /usr/share/common-licenses/GPL-3."
	else
		die "no LICENSE file: /usr/share/doc/zfs-tierd/copyright needs one"
	fi
	echo
	echo "The binary contains the Go standard library and these Go modules,"
	echo "each under its own license, reproduced below."
	echo
	echo "== Go standard library ($(go env GOVERSION)) =="
	echo
	cat "$(go env GOROOT)/LICENSE"
	local mods path version dir lic f
	mods=$(go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}} {{.Dir}}{{end}}{{end}}' ./cmd/zfs-tierd | sort -u)
	while read -r path version dir; do
		[[ -n $path ]] || continue
		echo
		echo "== $path $version =="
		echo
		lic=
		for f in LICENSE LICENSE.md LICENSE.txt COPYING; do
			if [[ -f $dir/$f ]]; then
				lic=$dir/$f
				break
			fi
		done
		[[ -n $lic ]] || die "$path: no license file in $dir"
		cat "$lic"
		[[ ! -f $dir/NOTICE ]] || { echo; cat "$dir/NOTICE"; }
	done <<<"$mods"
}

# changelog VERSION: the Debian changelog of a native package (lines of
# at most 80 characters).
changelog() {
	printf '%s (%s) stable; urgency=medium\n\n' "$pkg" "$1"
	printf '  * Release %s, see\n    %s/releases/tag/%s\n\n' "$1" "$homepage" "$(tagof "$1")"
	printf ' -- %s  %s\n' "$maintainer" "$(date -u -R -d "@$SOURCE_DATE_EPOCH")"
}

# control VERSION ARCH SIZE
control() {
	cat <<EOF
Package: $pkg
Version: $1
Architecture: $2
Maintainer: $maintainer
Installed-Size: $3
Depends: zfsutils-linux (>= $min_zfs)
Section: admin
Priority: optional
Homepage: $homepage
Description: SSD write cache for ZFS: special vdev to HDDs with zfs rewrite
 zfs-tierd uses the special vdev of a ZFS pool as an SSD write cache. New
 files land on the SSD; at night zfs-tierd moves the files older than a
 configurable age to the HDDs with zfs rewrite, so the SSD has room for the
 next day's writes.
 .
 The package starts the daemon with tiering off. Run "zfs-tierd dataset" to
 see the datasets and "zfs-tierd dataset add DATASET" to tier one; the
 daemon reads the changed config within a minute.
EOF
}

cmd_build() {
	[[ $# -eq 1 ]] || usage
	local version fv
	version=$(debversion "$1")
	fv=$(filever "$version")
	need go git dpkg-deb gzip tar sha256sum awk
	goenv
	if [[ -z $SOURCE_DATE_EPOCH ]]; then
		SOURCE_DATE_EPOCH=$(git log -1 --format=%ct) || die "not a git checkout: set SOURCE_DATE_EPOCH"
	fi
	export SOURCE_DATE_EPOCH
	local commit dirty=clean
	commit=$(git rev-parse HEAD)
	[[ -z $(git status --porcelain) ]] || dirty=dirty
	rm -rf dist
	mkdir -p dist
	local b=$work/build
	mkdir -p "$b"

	# Man pages and completions show the package's default paths; they
	# do not depend on the architecture.
	echo "man pages and completions"
	mkdir -p "$b/man" "$b/compl"
	local p=zfs-tierd/cmd/zfs-tierd
	go test -count=1 -ldflags "-X $p.defaultConfig=$pkg_config -X $p.defaultStateDir=$pkg_state" \
		./cmd/zfs-tierd -run '^TestManPages$' -args -man-out "$b/man" >/dev/null
	go build -trimpath -buildvcs=false -ldflags "$(ldflags "$version" package)" -o "$b/host" ./cmd/zfs-tierd
	local sh
	for sh in bash zsh fish; do
		"$b/host" completion "$sh" >"$b/compl/$sh"
	done
	copyright >"$b/copyright"
	changelog "$version" | gzip -9n >"$b/changelog.gz"

	local arch r m t size
	for arch in $arches; do
		echo "$arch: zfs-tierd_${fv}_$arch.deb"
		r=$b/deb-$arch
		mkdir -p "$r/DEBIAN" "$r/usr/sbin" "$r/usr/lib/systemd/system" "$r/usr/share/man/man8" \
			"$r/usr/share/bash-completion/completions" "$r/usr/share/zsh/vendor-completions" \
			"$r/usr/share/fish/vendor_completions.d" "$r/usr/share/doc/$pkg" "$r/usr/share/$pkg"
		gobuild "$arch" "$r/usr/sbin/zfs-tierd" "$(ldflags "$version" package)"
		unit >"$r/usr/lib/systemd/system/zfs-tierd.service"
		for m in "$b"/man/*.8; do
			gzip -9n <"$m" >"$r/usr/share/man/man8/$(basename "$m").gz"
		done
		cp "$b/compl/bash" "$r/usr/share/bash-completion/completions/zfs-tierd"
		cp "$b/compl/zsh" "$r/usr/share/zsh/vendor-completions/_zfs-tierd"
		cp "$b/compl/fish" "$r/usr/share/fish/vendor_completions.d/zfs-tierd.fish"
		cp "$b/copyright" "$b/changelog.gz" deploy/config.example.yaml "$r/usr/share/doc/$pkg/"
		# Deliberate: a static Go binary (no libc), the unit pulled in by ZFS, and
		# the existence test debhelper itself writes for deb-systemd-helper.
		mkdir -p "$r/usr/share/lintian/overrides"
		cat >"$r/usr/share/lintian/overrides/$pkg" <<-EOF
			$pkg: statically-linked-binary [usr/sbin/$pkg]
			$pkg: systemd-service-file-refers-to-unusual-wantedby-target zfs.target [usr/lib/systemd/system/$pkg.service]
			$pkg: command-with-path-in-maintainer-script /usr/bin/deb-systemd-helper (in test syntax) *
		EOF
		cp deploy/config.example.yaml "$r/usr/share/$pkg/"
		cp deploy/debian/postinst deploy/debian/prerm deploy/debian/postrm "$r/DEBIAN/"
		find "$r" -type d -exec chmod 0755 {} +
		find "$r" -type f -exec chmod 0644 {} +
		chmod 0755 "$r/usr/sbin/zfs-tierd" "$r/DEBIAN/postinst" "$r/DEBIAN/prerm" "$r/DEBIAN/postrm"
		(cd "$r" && find usr -type f | sort | xargs md5sum >DEBIAN/md5sums)
		chmod 0644 "$r/DEBIAN/md5sums"
		# KiB per file, rounded up, and one per directory: the same on
		# every file system.
		size=$(cd "$r" && find . -path ./DEBIAN -prune -o -printf '%y %s\n' |
			awk '$1 == "f" { s += int(($2 + 1023) / 1024) } $1 == "d" { s++ } END { print s }')
		control "$version" "$arch" "$size" >"$r/DEBIAN/control"
		# One thread: xz output must not depend on the number of CPUs.
		dpkg-deb --root-owner-group -Zxz --threads-max=1 --build "$r" "dist/zfs-tierd_${fv}_$arch.deb" >/dev/null

		echo "$arch: zfs-tierd_${fv}_linux_$arch.tar.gz"
		t=$b/tar-$arch/zfs-tierd
		mkdir -p "$t"
		gobuild "$arch" "$t/zfs-tierd" "$(ldflags "$version")"
		cp deploy/zfs-tierd.service deploy/config.example.yaml CHANGELOG.md LICENSE "$t/"
		chmod 0644 "$t"/*
		chmod 0755 "$t" "$t/zfs-tierd"
		tar -C "$b/tar-$arch" --sort=name --owner=0 --group=0 --numeric-owner \
			--mtime="@$SOURCE_DATE_EPOCH" -cf - zfs-tierd | gzip -9n >"dist/zfs-tierd_${fv}_linux_$arch.tar.gz"
	done
	(cd dist && sha256sum ./*.deb ./*.tar.gz | sed 's# \./# #' >SHA256SUMS)
	# For pack: the commit dist/ was built from.
	printf '%s %s\n' "$commit" "$dirty" >dist/.source
	echo "done: dist/ ($(go env GOVERSION), $(dpkg-deb --version | awk 'NR == 1'))"
	ls -l dist
}

cmd_check() {
	[[ $# -eq 0 ]] || usage
	need dpkg-deb
	local debs=(dist/*.deb) deb files want x u arch
	[[ -f ${debs[0]} ]] || die "no .deb in dist/: run tools/release.sh build VERSION first"
	for deb in "${debs[@]}"; do
		echo "== $deb"
		dpkg-deb --info "$deb"
		dpkg-deb --contents "$deb"
		files=$(dpkg-deb --contents "$deb" | awk '{print $1, $2, $NF}')
		for want in "-rwxr-xr-x root/root ./usr/sbin/zfs-tierd" \
			"-rw-r--r-- root/root ./usr/lib/systemd/system/zfs-tierd.service" \
			"-rw-r--r-- root/root ./usr/share/man/man8/zfs-tierd.8.gz" \
			"-rw-r--r-- root/root ./usr/share/bash-completion/completions/zfs-tierd" \
			"-rw-r--r-- root/root ./usr/share/zsh/vendor-completions/_zfs-tierd" \
			"-rw-r--r-- root/root ./usr/share/fish/vendor_completions.d/zfs-tierd.fish" \
			"-rw-r--r-- root/root ./usr/share/doc/zfs-tierd/copyright" \
			"-rw-r--r-- root/root ./usr/share/doc/zfs-tierd/changelog.gz" \
			"-rw-r--r-- root/root ./usr/share/doc/zfs-tierd/config.example.yaml" \
			"-rw-r--r-- root/root ./usr/share/zfs-tierd/config.example.yaml"; do
			grep -qxF -- "$want" <<<"$files" || die "$deb: missing: $want"
		done
		x=$(mktemp -d -p "$work")
		dpkg-deb --extract "$deb" "$x"
		u=$x/usr/lib/systemd/system/zfs-tierd.service
		grep -qx 'ExecStart=/usr/sbin/zfs-tierd daemon' "$u" || die "$deb: unit: ExecStart is not /usr/sbin/zfs-tierd daemon"
		grep -qx 'ExecStopPost=/usr/sbin/zfs-tierd recover' "$u" || die "$deb: unit: ExecStopPost is not /usr/sbin/zfs-tierd recover"
		! grep -q /opt/ "$u" || die "$deb: unit still names /opt"
		zcat "$x/usr/share/man/man8/zfs-tierd.8.gz" | grep -qF "(default: $pkg_config)" ||
			die "$deb: man page does not show $pkg_config"
		grep -qF "$pkg_config" "$x/usr/share/fish/vendor_completions.d/zfs-tierd.fish" ||
			die "$deb: fish completion does not show $pkg_config"
		arch=$(dpkg-deb --field "$deb" Architecture)
		if [[ $arch == "$(dpkg --print-architecture)" ]]; then
			"$x/usr/sbin/zfs-tierd" --help | grep -qF "(default: $pkg_config)" ||
				die "$deb: the binary's help does not show $pkg_config"
		fi
	done
	if command -v lintian >/dev/null 2>&1; then
		# Go binaries are static on purpose.
		lintian --fail-on error,warning --suppress-tags statically-linked-binary "${debs[@]}"
	else
		echo "lintian not installed: skipped"
	fi
	echo "ok"
}

# oldrelease DIR: DIR/TAG holds the .debs, SHA256SUMS and SHA256SUMS.asc
# of the release TAG; checks them.
oldrelease() {
	local d=$1 t v arch f want
	t=$(basename "$d")
	[[ -f $d/SHA256SUMS && -f $d/SHA256SUMS.asc ]] || die "release $t: SHA256SUMS or SHA256SUMS.asc missing"
	gpgv_ok "$d/SHA256SUMS.asc" "$d/SHA256SUMS" || die "release $t: SHA256SUMS: no valid signature by $keyfpr"
	v=$(debversion "$t")
	for arch in $arches; do
		f=zfs-tierd_${v}_$arch.deb
		[[ -f $d/$f ]] || die "release $t: $f missing"
		want=$(awk -v f="$f" '$2 == f { print $1 }' "$d/SHA256SUMS")
		[[ -n $want && $(sha256 "$d/$f") == "$want" ]] || die "release $t: $f does not match SHA256SUMS"
	done
	for f in "$d"/*.deb; do
		[[ $f == */zfs-tierd_"$v"_amd64.deb || $f == */zfs-tierd_"$v"_arm64.deb ]] || die "release $t: unexpected file $(basename "$f")"
	done
}

# fetchold TAG N DIR: the .debs and checksums of the newest N releases
# (no drafts, no pre-releases) other than TAG, from GitHub into DIR/TAG.
fetchold() {
	local tag=$1 n=$2 dir=$3 tags t count=0
	need gh
	tags=$(gh release list --repo "$ghrepo" --exclude-drafts --exclude-pre-releases --limit 100 \
		--json tagName --jq '.[].tagName') || die "gh release list failed"
	while read -r t; do
		[[ -n $t && $t != "$tag" ]] || continue
		((count < n)) || break
		[[ $t =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "release $t: tag is not vX.Y.Z"
		echo "release $t"
		gh release download "$t" --repo "$ghrepo" --dir "$dir/$t" \
			--pattern '*.deb' --pattern SHA256SUMS --pattern SHA256SUMS.asc || die "release $t: download failed"
		count=$((count + 1))
	done <<<"$tags"
	echo "older releases: $count"
}

cmd_repo() {
	[[ $# -ge 1 ]] || usage
	local dir key="" keep=5 old="" d v versions version=""
	dir=$(abs "$1")
	shift
	while (($#)); do
		case $1 in
		--key | --keep | --old) (($# >= 2)) || usage ;;&
		--key) key=$2 ;;
		--keep) keep=$2 ;;
		--old) old=$(abs "$2") ;;
		--*) usage ;;
		*) break ;;
		esac
		shift 2
	done
	[[ $keep =~ ^[1-9][0-9]{0,2}$ ]] || die "--keep $keep: expected a number from 1"
	need dpkg-deb dpkg-scanpackages gzip sha256sum md5sum
	[[ -z $key ]] || signkey "$key"

	local debs=()
	if (($#)); then
		[[ -z $old ]] || die "--old and DEB ... exclude each other"
		for d in "$@"; do
			d=$(abs "$d")
			[[ -f $d ]] || die "$d: no such file"
			debs+=("$d")
		done
	else
		version=$(distversion)
		[[ $version != *~rc* ]] || die "$version is a pre-release: pre-releases are not in the apt repository"
		debs=("$root"/dist/*.deb)
		repokey
		if [[ -z $old ]]; then
			old=$work/old
			mkdir -p "$old"
			fetchold "$(tagof "$version")" $((keep - 1)) "$old"
		fi
		for d in "$old"/*/; do
			[[ -d $d ]] || continue
			oldrelease "${d%/}"
			debs+=("${d%/}"/*.deb)
		done
	fi

	# DIR is replaced: it must be new, empty or a repository from here.
	if [[ -e $dir ]]; then
		[[ -d $dir && ! -L $dir ]] || die "$dir: not a directory"
		for d in "$dir"/* "$dir"/.[!.]*; do
			[[ -e $d || -L $d ]] || continue
			case " $site_files " in
			*" ${d##*/} "*) ;;
			*) [[ ${d##*/} == zfs-tierd_*.deb ]] || die "$dir is not empty and not a repository from tools/release.sh ($(basename "$d")): give a new directory" ;;
			esac
		done
	fi

	# The newest $keep versions of all .debs given.
	versions=$(for d in "${debs[@]}"; do dpkg-deb --field "$d" Version; done | sort -u -V -r | awk -v n="$keep" 'NR <= n')
	[[ -z $version ]] || grep -qxF "$version" <<<"$versions" || die "$version is not among the newest $keep versions"
	local new=$work/site
	mkdir -p "$new"
	for d in "${debs[@]}"; do
		v=$(dpkg-deb --field "$d" Version)
		grep -qxF "$v" <<<"$versions" || continue
		if [[ -e $new/${d##*/} ]]; then
			cmp -s "$d" "$new/${d##*/}" || die "${d##*/}: two different files"
		else
			cp "$d" "$new/"
		fi
	done
	echo "versions: $(tr '\n' ' ' <<<"$versions")"

	(
		cd "$new"
		# dpkg-scanpackages (dpkg-dev) and a Release written here instead of
		# apt-ftparchive: a flat repo needs nothing more, and dpkg-dev is
		# there wherever .debs are built.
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
				printf ' %s %s %s\n' "$(md5sum <"$f" | cut -d' ' -f1)" "$(stat -c %s "$f")" "$f"
			done
			echo "SHA256:"
			for f in Packages Packages.gz; do
				printf ' %s %s %s\n' "$(sha256 "$f")" "$(stat -c %s "$f")" "$f"
			done
		} >Release
	)

	local fpr="(unsigned test repository)"
	if [[ -n $key ]]; then
		set -- --batch --yes --local-user "$key" --digest-algo SHA512
		gpg "$@" --clearsign --output "$new/InRelease" "$new/Release"
		gpg "$@" --armor --detach-sign --output "$new/Release.gpg" "$new/Release"
		cp "$pubkey" "$new/zfs-tierd.asc"
		cp "$keyring" "$new/zfs-tierd.gpg"
		fpr=$keyfpr
		gpgv_ok "$new/InRelease" || die "InRelease does not verify"
		gpgv_ok "$new/Release.gpg" "$new/Release" || die "Release.gpg does not verify"
	else
		echo "release.sh: no --key: the repository is not signed (local tests only)" >&2
	fi
	index "$fpr" "$new" >"$new/index.html"
	chmod 0644 "$new"/*

	mkdir -p "$dir"
	find "$dir" -mindepth 1 -maxdepth 1 -delete
	cp -p "$new"/* "$dir/"
	echo "done: $dir"
	ls -l "$dir"
}

# index FINGERPRINT DIR: the start page of the repository in DIR.
index() {
	local f
	cat <<EOF
<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<title>zfs-tierd apt repository</title>
<style>body { font-family: sans-serif; max-width: 50em; margin: 2em auto; padding: 0 1em; } pre { background: #f4f4f4; padding: 1em; overflow-x: auto; }</style>
</head>
<body>
<h1>zfs-tierd apt repository</h1>
<p>Debian packages of <a href="$homepage">zfs-tierd</a> for amd64 and arm64
(Debian 13 with trixie-backports, Ubuntu 26.04 LTS, Proxmox VE 9). They need
zfsutils-linux $min_zfs or newer. Details: <a href="$homepage/blob/HEAD/guide/install.md">guide/install.md</a>.</p>
<pre>
install -d -m 0755 /etc/apt/keyrings
curl -fsSL ${repo_url}zfs-tierd.gpg -o /etc/apt/keyrings/zfs-tierd.gpg
echo 'deb [signed-by=/etc/apt/keyrings/zfs-tierd.gpg] $repo_url ./' &gt; /etc/apt/sources.list.d/zfs-tierd.list
apt update
apt install zfs-tierd
</pre>
<p>Signing key fingerprint: <code>$1</code>
(<a href="zfs-tierd.asc">zfs-tierd.asc</a>, <a href="zfs-tierd.gpg">zfs-tierd.gpg</a>).</p>
<p>Versions here:</p>
<ul>
EOF
	for f in "$2"/*.deb; do
		[[ -f $f ]] && echo "<li><a href=\"${f##*/}\">${f##*/}</a></li>"
	done
	cat <<EOF
</ul>
</body>
</html>
EOF
}

cmd_pack() {
	local key="" site="" version tag pre=false commit state f
	while (($#)); do
		case $1 in
		--key)
			(($# >= 2)) || usage
			key=$2
			shift 2
			;;
		--*) usage ;;
		*)
			[[ -z $site ]] || usage
			site=$(abs "$1")
			shift
			;;
		esac
	done
	[[ -n $key ]] || die "pack needs --key KEYID"
	need git tar gzip
	version=$(distversion)
	tag=$(tagof "$version")
	[[ $version != *~rc* ]] || pre=true

	# The workflow rebuilds from the tag: dist/ must be a build of HEAD
	# without changes.
	[[ -f dist/.source ]] || die "dist/.source missing: run tools/release.sh build $version again"
	read -r commit state <dist/.source
	[[ $commit == "$(git rev-parse HEAD)" ]] || die "dist/ is a build of $commit, not of HEAD: run tools/release.sh build $version again"
	if [[ ${RELEASE_ALLOW_DIRTY:-} != 1 ]]; then
		[[ $state == clean && -z $(git status --porcelain) ]] ||
			die "uncommitted changes: commit them, then run tools/release.sh build $version again"
	fi

	cmd_check
	signkey "$key"
	rm -f dist/SHA256SUMS.asc dist/site.tar.gz
	gpg --batch --yes --local-user "$key" --digest-algo SHA512 --armor --detach-sign --output dist/SHA256SUMS.asc dist/SHA256SUMS
	if $pre; then
		[[ -z $site ]] || die "$version is a pre-release: no apt repository, run pack without SITE"
	else
		[[ -n $site ]] || die "pack needs SITE: tools/release.sh repo SITE --key $key"
		[[ -d $site ]] || die "$site: not a directory"
		[[ -z $(find "$site" -mindepth 1 ! -type f) ]] || die "$site: only plain files allowed"
		local names=()
		for f in "$site"/*; do
			names+=("${f##*/}")
		done
		tar -C "$site" --owner=0 --group=0 --numeric-owner --mode=0644 -cf - "${names[@]}" | gzip -9n >dist/site.tar.gz
	fi
	echo "== verify"
	cmd_verify --tag "$tag" --prerelease "$pre" --assets dist --rebuilt dist

	local files=() push=""
	for f in dist/zfs-tierd_* dist/SHA256SUMS dist/SHA256SUMS.asc dist/site.tar.gz; do
		[[ ! -f $f ]] || files+=("$f")
	done
	local flag=""
	$pre && flag=' --prerelease'
	# The remote of the GitHub repository, whatever it is called here.
	local branch remote
	branch=$(git symbolic-ref -q --short HEAD || true)
	remote=$(git remote -v | awk -v r="github[.]com[:/]$ghrepo([.]git)?$" '$2 ~ r {print $1; exit}')
	remote=${remote:-origin}
	[[ -z $branch ]] || push=$'\n'"  git push $remote $branch"
	cat <<EOF

Ready. Nothing is pushed yet. To publish $tag (commit $commit):

  cd $root$push
  git tag -a $tag -m 'zfs-tierd ${tag#v}' $commit
  git push $remote $tag
  gh release create $tag --verify-tag$flag --title 'zfs-tierd ${tag#v}' \\
    --notes 'Changes: $homepage/blob/$tag/CHANGELOG.md' \\
    ${files[*]}
EOF
	echo "(the release workflow then rebuilds and checks; it deploys the apt repository for a final release only)"
}

# unpack TGZ DIR: site.tar.gz into DIR; only plain files with plain names.
unpack() {
	local tgz=$1 dst=$2 list line
	list=$(tar -tvzf "$tgz") || die "site.tar.gz: not a tar.gz"
	while read -r line; do
		[[ ${line:0:1} == - ]] || die "site.tar.gz: only plain files allowed: $line"
	done <<<"$list"
	list=$(tar -tzf "$tgz")
	while IFS= read -r line; do
		[[ $line =~ ^[A-Za-z0-9][A-Za-z0-9._~+-]*$ ]] || die "site.tar.gz: bad name $line"
	done <<<"$list"
	tar -C "$dst" --no-same-owner --no-same-permissions -xzf "$tgz"
}

# verifysite DIR VERSION REBUILT: the repository in DIR is signed with the
# repository key, consistent, and has the .debs of VERSION from REBUILT.
verifysite() {
	local s=$1 version=$2 rebuilt=$3 f n h sz pk v a listed=" " arch
	for n in $site_files; do
		[[ -f $s/$n ]] || die "site: $n missing"
	done
	for f in "$s"/*; do
		n=${f##*/}
		case " $site_files " in
		*" $n "*) ;;
		*) [[ $n =~ ^zfs-tierd_[0-9][0-9A-Za-z.~+]*_(amd64|arm64)\.deb$ ]] || die "site: unexpected file $n" ;;
		esac
	done
	cmp -s "$s/zfs-tierd.asc" "$pubkey" || die "site: zfs-tierd.asc is not $pubkey"
	cmp -s "$s/zfs-tierd.gpg" "$keyring" || die "site: zfs-tierd.gpg is not the key in $pubkey"
	gpgv_ok "$s/Release.gpg" "$s/Release" || die "site: Release.gpg: no valid signature by $keyfpr"
	gpgv_ok --output "$work/inrelease" "$s/InRelease" || die "site: InRelease: no valid signature by $keyfpr"
	cmp -s "$work/inrelease" "$s/Release" || die "site: InRelease and Release differ"
	echo "ok: site signatures"

	# Release → Packages, Packages.gz
	local sums
	sums=$(awk '/^[^ ]/ { sec = $1 } sec == "SHA256:" && /^ / { print $1, $2, $3 }' "$s/Release")
	for n in Packages Packages.gz; do
		grep -q " $n\$" <<<"$sums" || die "site: Release does not list $n"
	done
	while read -r h sz n; do
		[[ $n == Packages || $n == Packages.gz ]] || die "site: Release lists $n"
		[[ $(sha256 "$s/$n") == "$h" && $(stat -c %s "$s/$n") == "$sz" ]] || die "site: $n does not match Release"
	done <<<"$sums"
	gzip -dc "$s/Packages.gz" | cmp -s - "$s/Packages" || die "site: Packages.gz is not Packages"

	# Packages → .debs
	local entries
	entries=$(awk '
		/^Package: / { p = $2 } /^Version: / { v = $2 } /^Architecture: / { a = $2 }
		/^Filename: / { f = $2 } /^Size: / { z = $2 } /^SHA256: / { h = $2 }
		/^$/ { if (f != "") print f, z, h, p, v, a; f = z = h = p = v = a = "" }
		END { if (f != "") print f, z, h, p, v, a }' "$s/Packages")
	[[ -n $entries ]] || die "site: Packages is empty"
	while read -r f sz h pk v a; do
		n=${f#./}
		[[ $n == zfs-tierd_* && $n != */* && -f $s/$n ]] || die "site: Packages lists $f, which is not here"
		[[ $(sha256 "$s/$n") == "$h" && $(stat -c %s "$s/$n") == "$sz" ]] || die "site: $n does not match Packages"
		[[ $pk == zfs-tierd && $(dpkg-deb --field "$s/$n" Package) == "$pk" &&
			$(dpkg-deb --field "$s/$n" Version) == "$v" && $(dpkg-deb --field "$s/$n" Architecture) == "$a" ]] ||
			die "site: $n: Packages says $pk $v $a"
		listed+="$n "
	done <<<"$entries"
	for f in "$s"/*.deb; do
		[[ $listed == *" ${f##*/} "* ]] || die "site: ${f##*/} is not in Packages"
	done
	for arch in $arches; do
		n=zfs-tierd_${version}_$arch.deb
		[[ -f $s/$n ]] || die "site: $n missing"
		cmp -s "$s/$n" "$rebuilt/$n" || die "site: $n differs from the rebuild"
	done
	index "$keyfpr" "$s" | cmp -s - "$s/index.html" || die "site: index.html is not the one tools/release.sh makes"
	echo "ok: site ($(wc -w <<<"$listed") .debs)"
}

cmd_verify() {
	local tag="" pre="" assets="" rebuilt="" out="" version rc=false n a b f arch
	while (($#)); do
		case $1 in
		--tag | --prerelease | --assets | --rebuilt | --site-out) (($# >= 2)) || usage ;;&
		--tag) tag=$2 ;;
		--prerelease) pre=$2 ;;
		--assets) assets=$(abs "$2") ;;
		--rebuilt) rebuilt=$(abs "$2") ;;
		--site-out) out=$(abs "$2") ;;
		*) usage ;;
		esac
		shift 2
	done
	[[ -n $tag && -n $assets && -n $rebuilt ]] || usage
	[[ $pre == true || $pre == false ]] || usage
	[[ $tag =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-rc[0-9]+)?$ ]] || die "tag $tag: expected vX.Y.Z or vX.Y.Z-rcN"
	version=$(debversion "$tag")
	[[ $tag != *-rc* ]] || rc=true
	if [[ $rc != "$pre" ]]; then
		if $rc; then
			die "$tag is a release candidate, but the release is not a pre-release: gh release edit $tag --prerelease, then run the workflow again"
		fi
		die "$tag is a final release, but marked as pre-release: gh release edit $tag --prerelease=false, then run the workflow again"
	fi
	need sha256sum dpkg-deb gzip tar cmp
	repokey
	echo "key: $keyfpr"

	# The release files are the rebuilt ones, bit for bit.
	local names=(SHA256SUMS)
	for arch in $arches; do
		names+=("zfs-tierd_${tag#v}_$arch.deb" "zfs-tierd_${tag#v}_linux_$arch.tar.gz")
	done
	for n in "${names[@]}"; do
		[[ -f $rebuilt/$n ]] || die "rebuild: $n missing"
		[[ -f $assets/$n ]] || die "release: $n missing"
		a=$(sha256 "$assets/$n")
		b=$(sha256 "$rebuilt/$n")
		[[ $a == "$b" ]] || die "$n: the release file (sha256 $a) differs from the rebuild ($b): not built from $tag with the same tools, or changed"
		echo "ok: $n"
	done
	[[ -f $assets/SHA256SUMS.asc ]] || die "release: SHA256SUMS.asc missing"
	gpgv_ok "$assets/SHA256SUMS.asc" "$assets/SHA256SUMS" || die "SHA256SUMS.asc: no valid signature by $keyfpr"
	echo "ok: SHA256SUMS.asc"
	for f in "$assets"/*; do
		n=${f##*/}
		case " ${names[*]} SHA256SUMS.asc site.tar.gz " in
		*" $n "*) ;;
		*) die "release: unexpected file $n" ;;
		esac
	done

	if $rc; then
		[[ ! -e $assets/site.tar.gz ]] || die "release: a pre-release has no site.tar.gz"
		echo "verified $tag (pre-release: no apt repository)"
		return 0
	fi
	[[ -f $assets/site.tar.gz ]] || die "release: site.tar.gz missing"
	local s
	s=$(mktemp -d -p "$work")
	unpack "$assets/site.tar.gz" "$s"
	verifysite "$s" "$version" "$rebuilt"
	if [[ -n $out ]]; then
		[[ ! -e $out ]] || die "--site-out $out exists"
		cp -r "$s" "$out"
	fi
	echo "verified $tag"
}

[[ $# -ge 1 ]] || usage
sub=$1
shift
case $sub in
build) cmd_build "$@" ;;
check) cmd_check "$@" ;;
repo) cmd_repo "$@" ;;
pack) cmd_pack "$@" ;;
verify) cmd_verify "$@" ;;
*) usage ;;
esac
