#!/bin/sh
# Builds the release files of zfs-tierd into OUT, in the release container
# (tools/release/Dockerfile, stage packages; nothing here needs network):
#
#   tools/release/package.sh VERSION OUT
#
# OUT gets zfs-tierd_VERSION_{amd64,arm64}.deb (nfpm, tools/nfpm.yaml)
# and the standalone zfs-tierd_VERSION_linux_{amd64,arm64}.tar.gz, then
# the .debs are checked (files, modes, the package's paths in the unit,
# the man page, the completions and the binary's help). VERSION is
# X.Y.Z or X.Y.Z-PRE; the binaries and the package say X.Y.Z~PRE (the
# Debian version, sorts before X.Y.Z). Every file is dated
# SOURCE_DATE_EPOCH: the same source and tools give the same bytes.
set -eu
cd "$(dirname "$0")/../.."
export LC_ALL=C

die() {
	echo "package.sh: $*" >&2
	exit 1
}

[ $# -eq 2 ] || die "usage: tools/release/package.sh VERSION OUT"
version=$1
out=$2
: "${SOURCE_DATE_EPOCH:?package.sh: SOURCE_DATE_EPOCH is not set}"
echo "$version" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$' ||
	die "version $version: expected X.Y.Z or X.Y.Z-PRE"
debversion=$(echo "$version" | sed 's/-/~/')

pkg=zfs-tierd
homepage=https://github.com/wubbl0rz/zfs-tierd
maintainer='wubbl0rz <30373916+wubbl0rz@users.noreply.github.com>'
arches='amd64 arm64'
# Package paths, compiled into the binary (cmd/zfs-tierd/paths.go).
pkg_config=/etc/zfs-tierd/config.yaml
pkg_state=/var/lib/zfs-tierd

export CGO_ENABLED=0 GOTOOLCHAIN=local GOAMD64=v1 GOARM64=v8.0
unset GOEXPERIMENT

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# ldflags [package]: the -X flags of a standalone or package build.
ldflags() {
	f="-s -w -X main.version=$debversion"
	if [ "${1:-}" = package ]; then
		f="$f -X main.installedBy=deb -X main.defaultConfig=$pkg_config -X main.defaultStateDir=$pkg_state"
	fi
	echo "$f"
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
	' deploy/zfs-tierd.service || die "deploy/zfs-tierd.service: comment block \"# Files:\" ... \"# Lock files stay in /run.\" not found; update unit() in tools/release/package.sh"
}

# copyright: the licence of zfs-tierd and of the Go code linked into it.
copyright() {
	if ! grep -q 'GNU GENERAL PUBLIC LICENSE' LICENSE || ! grep -q 'Version 3, 29 June 2007' LICENSE; then
		die "LICENSE is not the GPL-3: update copyright() in tools/release/package.sh"
	fi
	cat <<EOF
zfs-tierd
Source: $homepage
Copyright: wubbl0rz and the zfs-tierd contributors

License of zfs-tierd: GPL-3.0-or-later

 This program is free software: you can redistribute it and/or modify
 it under the terms of the GNU General Public License as published by
 the Free Software Foundation, either version 3 of the License, or
 (at your option) any later version.

 On Debian systems the full text of the GNU General Public License
 version 3 is in /usr/share/common-licenses/GPL-3.

The binary contains the Go standard library and these Go modules,
each under its own license, reproduced below.

== Go standard library ($(go env GOVERSION)) ==

EOF
	cat "$(go env GOROOT)/LICENSE"
	go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}} {{.Dir}}{{end}}{{end}}' ./cmd/zfs-tierd |
		sort -u >"$work/mods"
	while read -r path mversion dir; do
		[ -n "$path" ] || continue
		printf '\n== %s %s ==\n\n' "$path" "$mversion"
		lic=
		for f in LICENSE LICENSE.md LICENSE.txt COPYING; do
			if [ -f "$dir/$f" ]; then
				lic=$dir/$f
				break
			fi
		done
		[ -n "$lic" ] || die "$path: no licence file in $dir"
		cat "$lic"
		if [ -f "$dir/NOTICE" ]; then
			echo
			cat "$dir/NOTICE"
		fi
	done <"$work/mods"
}

# changelog: the Debian changelog of a native package.
changelog() {
	tag=v$version
	printf '%s (%s) stable; urgency=medium\n\n' "$pkg" "$debversion"
	printf '  * Release %s, see\n    %s/releases/tag/%s\n\n' "$debversion" "$homepage" "$tag"
	printf ' -- %s  %s\n' "$maintainer" "$(date -u -R -d "@$SOURCE_DATE_EPOCH")"
}

mkdir -p "$out"
s=$work/stage
mkdir -p "$s/man" "$s/completion"

# Man pages and completions show the package's default paths; they do
# not depend on the architecture.
echo "man pages and completions"
p=zfs-tierd/cmd/zfs-tierd
go test -count=1 -ldflags "-X $p.defaultConfig=$pkg_config -X $p.defaultStateDir=$pkg_state" \
	./cmd/zfs-tierd -run '^TestManPages$' -args -man-out "$s/man" >/dev/null
for m in "$s"/man/*.8; do
	gzip -9n "$m"
done
gobuild "$(go env GOARCH)" "$work/host" "$(ldflags package)"
for sh in bash zsh fish; do
	"$work/host" completion "$sh" >"$s/completion/$sh"
done
copyright >"$s/copyright"
changelog | gzip -9n >"$s/changelog.gz"
unit >"$s/zfs-tierd.service"
cp deploy/config.example.yaml deploy/debian/postinst deploy/debian/prerm deploy/debian/postrm "$s/"
# Deliberate: a static Go binary (no libc), the unit pulled in by ZFS, and
# the existence test debhelper itself writes for deb-systemd-helper.
cat >"$s/lintian-overrides" <<EOF
$pkg: statically-linked-binary [usr/sbin/$pkg]
$pkg: systemd-service-file-refers-to-unusual-wantedby-target zfs.target [usr/lib/systemd/system/$pkg.service]
$pkg: command-with-path-in-maintainer-script /usr/bin/deb-systemd-helper (in test syntax) *
EOF
cp tools/nfpm.yaml "$s/"

for arch in $arches; do
	echo "$arch: binaries"
	mkdir -p "$s/$arch"
	gobuild "$arch" "$s/$arch/zfs-tierd" "$(ldflags package)"
	t=$work/tar-$arch/zfs-tierd
	mkdir -p "$t"
	gobuild "$arch" "$t/zfs-tierd" "$(ldflags)"
	cp deploy/zfs-tierd.service deploy/config.example.yaml CHANGELOG.md LICENSE "$t/"
	chmod 0644 "$t"/*
	chmod 0755 "$t" "$t/zfs-tierd"
done
# The modes of the staged files do not reach the .deb (nfpm.yaml sets
# them); their time does.
chmod -R u=rwX,go=rX "$s"
find "$s" -exec touch -h -d "@$SOURCE_DATE_EPOCH" {} +

for arch in $arches; do
	echo "$arch: zfs-tierd_${version}_$arch.deb"
	(cd "$s" && ZFS_TIERD_VERSION=$version ZFS_TIERD_ARCH=$arch \
		nfpm package --config nfpm.yaml --packager deb --target "$work/$pkg.deb" >/dev/null)
	mv "$work/$pkg.deb" "$out/zfs-tierd_${version}_$arch.deb"

	echo "$arch: zfs-tierd_${version}_linux_$arch.tar.gz"
	tar -C "$work/tar-$arch" --sort=name --owner=0 --group=0 --numeric-owner \
		--mtime="@$SOURCE_DATE_EPOCH" -cf - zfs-tierd | gzip -9n >"$out/zfs-tierd_${version}_linux_$arch.tar.gz"
done

# --- the checks of the .debs ---
for arch in $arches; do
	deb=$out/zfs-tierd_${version}_$arch.deb
	n=${deb##*/}
	files=$(dpkg-deb --contents "$deb" | awk '{ print $1, $2, $NF }')
	for want in "-rwxr-xr-x root/root ./usr/sbin/zfs-tierd" \
		"-rw-r--r-- root/root ./usr/lib/systemd/system/zfs-tierd.service" \
		"-rw-r--r-- root/root ./usr/share/man/man8/zfs-tierd.8.gz" \
		"-rw-r--r-- root/root ./usr/share/bash-completion/completions/zfs-tierd" \
		"-rw-r--r-- root/root ./usr/share/zsh/vendor-completions/_zfs-tierd" \
		"-rw-r--r-- root/root ./usr/share/fish/vendor_completions.d/zfs-tierd.fish" \
		"-rw-r--r-- root/root ./usr/share/doc/zfs-tierd/copyright" \
		"-rw-r--r-- root/root ./usr/share/doc/zfs-tierd/changelog.gz" \
		"-rw-r--r-- root/root ./usr/share/doc/zfs-tierd/config.example.yaml" \
		"-rw-r--r-- root/root ./usr/share/zfs-tierd/config.example.yaml" \
		"-rw-r--r-- root/root ./usr/share/lintian/overrides/zfs-tierd"; do
		echo "$files" | grep -qxF -- "$want" || die "$n: missing: $want"
	done
	[ "$(dpkg-deb --field "$deb" Package)" = "$pkg" ] || die "$n: Package is not $pkg"
	[ "$(dpkg-deb --field "$deb" Version)" = "$debversion" ] || die "$n: Version is not $debversion"
	[ "$(dpkg-deb --field "$deb" Architecture)" = "$arch" ] || die "$n: Architecture is not $arch"
	x=$work/x-$arch
	mkdir -p "$x/ctrl"
	dpkg-deb --extract "$deb" "$x"
	dpkg-deb --control "$deb" "$x/ctrl"
	for sc in postinst prerm postrm; do
		cmp -s "$x/ctrl/$sc" "deploy/debian/$sc" || die "$n: $sc is not deploy/debian/$sc"
		[ -x "$x/ctrl/$sc" ] || die "$n: $sc is not executable"
	done
	[ ! -e "$x/ctrl/conffiles" ] || die "$n: has conffiles: $(cat "$x/ctrl/conffiles")"
	u=$x/usr/lib/systemd/system/zfs-tierd.service
	grep -qx 'ExecStart=/usr/sbin/zfs-tierd daemon' "$u" || die "$n: unit: ExecStart is not /usr/sbin/zfs-tierd daemon"
	grep -qx 'ExecStopPost=/usr/sbin/zfs-tierd recover' "$u" || die "$n: unit: ExecStopPost is not /usr/sbin/zfs-tierd recover"
	! grep -q /opt/ "$u" || die "$n: unit still names /opt"
	gzip -dc "$x/usr/share/man/man8/zfs-tierd.8.gz" | grep -qF "(default: $pkg_config)" ||
		die "$n: man page does not show $pkg_config"
	grep -qF "$pkg_config" "$x/usr/share/fish/vendor_completions.d/zfs-tierd.fish" ||
		die "$n: fish completion does not show $pkg_config"
	if [ "$arch" = "$(go env GOARCH)" ]; then
		"$x/usr/sbin/zfs-tierd" --help | grep -qF "(default: $pkg_config)" ||
			die "$n: the binary's help does not show $pkg_config"
	fi
	echo "$arch: $n checked"
done
