# shellcheck shell=sh disable=SC2034 # used where it is sourced
# Sourced by tools/release.sh, tools/repo.sh and tools/pages-check.sh:
# what they must agree on. The site holds key_files and the folder
# $debdir: a flat apt repository (deb822 URIs ${repo_url}$debdir/,
# Suites ./) of deb_files and the .debs of the newest $keep releases,
# nothing else. The rest of the site stays free for pages of its own.

repo_url=https://wubbl0rz.github.io/zfs-tierd/
homepage=https://github.com/wubbl0rz/zfs-tierd
ghrepo=wubbl0rz/zfs-tierd
arches='amd64 arm64'
# Releases with their .debs in the repository, the new one included;
# pre-releases count.
keep=5
key_files='zfs-tierd.asc zfs-tierd.gpg'
debdir=deb
deb_files='Packages Packages.gz Release InRelease Release.gpg'
# A release's version: X.Y.Z, or a pre-release X.Y.Z-alpha.N, -beta.N or
# -rc.N (N from 1). Pre-releases are in the repository too.
relversion='^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-(alpha|beta|rc)\.[1-9][0-9]*)?$'
finalversion='^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'

# debs VERSION: the .debs of a release.
debs() {
	for a in $arches; do
		printf 'zfs-tierd_%s_%s.deb\n' "$1" "$a"
	done
}

# vsort: the release versions on stdin (relversion), newest first:
# X.Y.Z-alpha.N before -beta.N before -rc.N before X.Y.Z, N by number.
vsort() {
	awk -F'[.-]' '{
		s = 4
		if ($4 == "alpha") s = 1
		if ($4 == "beta") s = 2
		if ($4 == "rc") s = 3
		printf "%09d %09d %09d %d %09d %s\n", $1, $2, $3, s, $5, $0
	}' | sort -r | awk '{ print $6 }'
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
