# shellcheck shell=sh disable=SC2034 # used where it is sourced
# Sourced by tools/release.sh, tools/repo.sh and tools/pages-check.sh:
# what they must agree on. The apt repository is flat (deb URL ./):
# site_files, the .debs of the newest $keep releases, nothing else.

repo_url=https://wubbl0rz.github.io/zfs-tierd/
homepage=https://github.com/wubbl0rz/zfs-tierd
ghrepo=wubbl0rz/zfs-tierd
arches='amd64 arm64'
# Releases with their .debs in the repository, the new one included.
keep=5
site_files='Packages Packages.gz Release InRelease Release.gpg zfs-tierd.asc zfs-tierd.gpg index.html'
# A release's version: X.Y.Z, or X.Y.Z-rcN (a pre-release: on the release
# page only, never in the repository).
relversion='^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-rc[1-9][0-9]*)?$'
finalversion='^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'

# debs VERSION: the .debs of a release.
debs() {
	for a in $arches; do
		printf 'zfs-tierd_%s_%s.deb\n' "$1" "$a"
	done
}

# vsort: the versions on stdin (X.Y.Z or X.Y.Z-rcN), newest first; a
# release candidate before its release.
vsort() {
	awk -F'[.-]' '{
		rc = ($4 == "") ? 999999 : substr($4, 3)
		printf "%09d %09d %09d %09d %s\n", $1, $2, $3, rc, $0
	}' | sort -r | awk '{ print $5 }'
}

# minzfs: the zfsutils-linux version the package depends on.
minzfs() {
	sed -n 's/^  - zfsutils-linux (>= \([0-9.]*\))$/\1/p' "$(dirname "$0")/nfpm.yaml"
}

# index FINGERPRINT DIR: the start page of the repository in DIR.
index() {
	cat <<HTML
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
zfsutils-linux $(minzfs) or newer. Details: <a href="$homepage/blob/HEAD/guide/install.md">guide/install.md</a>.</p>
<pre>
apt update &amp;&amp; apt install ca-certificates curl
install -d -m 0755 /etc/apt/keyrings
curl -fsSLo /etc/apt/keyrings/zfs-tierd.asc ${repo_url}zfs-tierd.asc
tee /etc/apt/sources.list.d/zfs-tierd.sources &gt;/dev/null &lt;&lt;'EOF'
Types: deb
URIs: $repo_url
Suites: ./
Signed-By: /etc/apt/keyrings/zfs-tierd.asc
EOF
apt update &amp;&amp; apt install zfs-tierd
</pre>
<p>Signing key fingerprint: <code>$1</code>
(<a href="zfs-tierd.asc">zfs-tierd.asc</a>, <a href="zfs-tierd.gpg">zfs-tierd.gpg</a>).</p>
<p>Versions here:</p>
<ul>
HTML
	for f in "$2"/*.deb; do
		[ -f "$f" ] && echo "<li><a href=\"${f##*/}\">${f##*/}</a></li>"
	done
	cat <<EOF
</ul>
</body>
</html>
EOF
}

# keyfpr KEYFILE HOME: the fingerprint of the one key in KEYFILE (an
# armored public key), with gpg in HOME; fails for none or several.
keyfpr() {
	grep -qx -- '-----BEGIN PGP PUBLIC KEY BLOCK-----' "$1" || return 1
	k_list=$(GNUPGHOME=$2 gpg --batch --with-colons --show-keys "$1" 2>/dev/null) || return 1
	[ "$(echo "$k_list" | awk -F: '$1 == "pub"' | wc -l)" -eq 1 ] || return 1
	echo "$k_list" | awk -F: '$1 == "fpr" { print $10; exit }'
}

# goodsig det|clear SIG DATA FPR KEYRING HOME: SIG is a good signature
# of DATA by the key FPR (the only key in KEYRING, gpg --dearmor of the
# public key), over SHA-256 or stronger; gpgv alone. det: detached;
# clear: SIG is clear signed, its text exactly DATA (or DATA and one
# more newline, as GnuPG 2.4.9 gives it; apt reads it without that).
# Says why not.
goodsig() {
	g_work=$6/goodsig
	rm -rf "$g_work"
	mkdir -p "$g_work"
	if [ "$1" = clear ]; then
		set -- "$@" --output "$g_work/text" "$2"
	else
		set -- "$@" "$2" "$3"
	fi
	g_kind=$1 g_data=$3 g_fpr=$4 g_ring=$5 g_home=$6
	shift 6
	g_st=$(GNUPGHOME=$g_home gpgv --keyring "$g_ring" --status-fd 1 "$@" 2>/dev/null) || {
		echo "not a good signature of ${g_data##*/} by the repository key $g_fpr"
		return 1
	}
	echo "$g_st" | awk -v f="$g_fpr" '$1 == "[GNUPG:]" && $2 == "VALIDSIG" && $NF == f && ($10 == 8 || $10 == 9 || $10 == 10) { ok = 1 }
		$1 == "[GNUPG:]" && ($2 == "BADSIG" || $2 == "ERRSIG" || $2 == "EXPKEYSIG" || $2 == "REVKEYSIG") { bad = 1 }
		END { exit !(ok && !bad) }' || {
		echo "not signed over SHA-256 or stronger by $g_fpr (gpg --digest-algo SHA512 --local-user $g_fpr)"
		return 1
	}
	if [ "$g_kind" = clear ] && ! cmp -s "$g_work/text" "$g_data" &&
		! { cat "$g_data" && echo; } | cmp -s "$g_work/text" -; then
		echo "its text is not this ${g_data##*/} (an old one?)"
		return 1
	fi
	rm -rf "$g_work"
}
