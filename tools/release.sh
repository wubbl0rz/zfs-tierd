#!/bin/sh
# Makes a zfs-tierd release of HEAD into OUT/vX.Y.Z/ (OUT: --out, default
# dist):
#
#   tools/release.sh [--dry-run] [--yes] [--sig-wait S] [--out DIR] [VERSION]
#   tools/release.sh --build-only [--out DIR] VERSION
#   tools/release.sh --test
#
# Without VERSION it releases HEAD's tag; HEAD without one gets the next
# versions suggested (the newest of the tags here and of GitHub's latest
# release), picked on a terminal; without one it is an error naming the
# command.
#
# Here (the dev VM) it needs git, docker with buildx, and curl. Every
# file is built by a stage of tools/release/Dockerfile, one docker buildx
# build with HEAD's commit as its context (git archive): the static
# binaries (amd64, arm64), the standalone tarballs, the .debs (nfpm,
# tools/nfpm.yaml), SHA256SUMS. The same commit gives the same bytes.
#
# A preflight checks everything first (version, tag, CHANGELOG.md,
# clean tree, the repository key, Go of go.mod, gofmt and go vet at
# HEAD), prints all problems at once, then asks "go on?". A question
# without a terminal is an error naming --yes.
#
# A version is X.Y.Z or a pre-release X.Y.Z-alpha.N, -beta.N or -rc.N
# (tools/repo-site.sh). After "go on?", for a new version (a pre-release
# too), the "## Unreleased" of CHANGELOG.md (it needs entries) and of
# RELEASE-NOTES.md (it needs text) becomes "## VERSION - YYYY-MM-DD"
# under a new empty "## Unreleased", committed as "CHANGELOG: VERSION":
# a final's section holds the changes since the last pre-release. A
# section "## VERSION" made by hand is taken as it is. The release's
# notes on GitHub are the RELEASE-NOTES.md section and a link to
# CHANGELOG.md. Then HEAD is tagged vVERSION, here only, and built. If it fails
# later, the error says how to undo.
#
# No secret key is ever here. One gpg key, the repository key (public
# half in deploy/apt/zfs-tierd.asc), signs SHA256SUMS (SHA256SUMS.asc)
# and the apt repository (InRelease, Release.gpg), on your own machine:
# release.sh prints the command block, which fetches the files by name
# over ssh from $ZFS_TIERD_RELEASE_VIA into a fresh temp folder there,
# checks their sha256, signs them and copies the signatures back. It
# waits for them and checks each with the public key alone (gpgv, in the
# repository container); a bad one is moved aside and it waits on.
#
# For every release, pre-releases too, the apt repository is built in a
# container without network from the new .debs and those of up to four
# older releases (their tags here, pre-releases counted; the files from
# OUT/vY/ when signed there, else from GitHub), signed in the same
# round, packed as the release file zfs-tierd-repo-vVERSION.tar.gz and
# checked with tools/pages-check.sh. The Pages workflow
# (.github/workflows/pages.yml) checks it again and publishes it when
# the release is published.
#
# Nothing is pushed: the end prints the commands to publish (git push of
# the branch and the tag, gh release create).
#
# Once, on your machine (keep a backup of the key and the revocation
# certificate gpg writes):
#   export GNUPGHOME=~/.zfs-tierd-release-gnupg
#   install -d -m 0700 "$GNUPGHOME"
#   gpg --quick-generate-key 'zfs-tierd apt repository' ed25519 sign never
#   gpg --armor --export FINGERPRINT     (into deploy/apt/zfs-tierd.asc)
# and in guide/install.md the fingerprint in place of
# FINGERPRINT-TO-BE-FILLED-IN; commit both.
#
#   ZFS_TIERD_RELEASE_VIA          the ssh name of this machine, for the
#                                  commands printed for yours (default
#                                  <host name>.vmchamp)
#   ZFS_TIERD_RELEASE_BUILD_FLAGS  more flags for docker buildx build
#                                  (--no-cache: build everything again)
set -eu
cd "$(dirname "$0")/.."
# shellcheck source=tools/repo-site.sh
. tools/repo-site.sh

die() {
	printf 'error: %s\n' "$1" >&2
	shift
	for l; do printf '  %s\n' "$l" >&2; done
	exit 1
}

usage="usage: tools/release.sh [--dry-run] [--yes] [--sig-wait S] [--out DIR] [VERSION]
       tools/release.sh --build-only [--out DIR] VERSION
       tools/release.sh --test

Release HEAD as VERSION (1.2.0, or 1.2.0-beta.1 for a pre-release) into
DIR/vVERSION. No VERSION: HEAD's tag, else pick one of the suggestions.
After \"go on?\" it dates CHANGELOG.md's Unreleased, commits and tags;
nothing is pushed. Sign on your machine: follow the printed steps.

  --dry-run, -n    check only; build nothing
  --yes, -y        do not ask
  --sig-wait S     wait at most S seconds for the signatures (default 1800)
  --out DIR        where the release goes (default dist)
  --build-only     build HEAD as VERSION (any X.Y.Z-PRE); no signing
  --test           run the release tools' tests in the build container

Example: tools/release.sh --dry-run 1.2.0"
dry=
yes=
build_only=
test_only=
want=
outbase=dist
sig_wait=1800
next=
num() { case $2 in '' | *[!0-9]*) die "$1 takes seconds, not \"$2\"" ;; esac; }
for a; do
	if [ -n "$next" ]; then
		case $next in
		sig-wait) num --sig-wait "$a" && sig_wait=$a ;;
		out) outbase=$a ;;
		esac
		next=
		continue
	fi
	case $a in
	--help | -h)
		echo "$usage"
		exit 0
		;;
	--dry-run | -n) dry=1 ;;
	--yes | -y) yes=1 ;;
	--build-only) build_only=1 ;;
	--test) test_only=1 ;;
	--sig-wait | --out) next=${a#--} ;;
	--sig-wait=*) num --sig-wait "${a#*=}" && sig_wait=${a#*=} ;;
	--out=*) outbase=${a#*=} ;;
	-*) die "unknown option $a" "$(echo "$usage" | head -1) (--help)" ;;
	*)
		[ -z "$want" ] || die "one version only" "$(echo "$usage" | head -1)"
		want=${a#v}
		;;
	esac
done
[ -z "$next" ] || die "--$next needs a value" "$(echo "$usage" | head -1)"
[ -n "$want" ] || [ -z "$build_only" ] || die "--build-only needs a VERSION" "tools/release.sh --build-only 0.0.0-test"
[ -n "$outbase" ] || die "--out needs a folder"

dockerfile=tools/release/Dockerfile
image=zfs-tierd-release-tools
via=${ZFS_TIERD_RELEASE_VIA:-$(hostname 2>/dev/null || uname -n).vmchamp}
# Extra buildx flags (word-split on purpose).
bflags=${ZFS_TIERD_RELEASE_BUILD_FLAGS:-}

# --- tools: git, docker with buildx, curl; nothing else here ---
missing=
for t in git docker curl; do
	command -v "$t" >/dev/null || missing="$missing $t"
done
[ -z "$missing" ] || die "missing:$missing (a release needs git, docker with buildx and curl here; nothing done)"
dver=$(docker version --format '{{.Server.Version}}' 2>/dev/null) ||
	die "docker does not answer (docker version): nothing done" "start it, or set DOCKER_HOST"
bxver=$(docker buildx version 2>/dev/null | awk '{ print $2; exit }') || bxver=
[ -n "$bxver" ] || die "no docker buildx (docker buildx version): nothing done" "install Docker's buildx plugin (docker-buildx-plugin)"
[ -f "$dockerfile" ] || die "no $dockerfile"

# build TARGET [flags...]: git archive of HEAD as the context of the
# Dockerfile's target. The commit's tree, never the working tree.
build() {
	b_target=$1
	shift
	# shellcheck disable=SC2086
	git archive --format=tar HEAD |
		docker buildx build -f "$dockerfile" --target "$b_target" $bflags "$@" -
}

if [ -n "$test_only" ]; then
	echo "the release tools' tests (stage test of $dockerfile) at HEAD ($(git rev-parse --short HEAD)) …"
	build test --output type=cacheonly || die "the tests failed (above)"
	echo "the tests passed"
	exit 0
fi

# The problems found, said all at once: err MESSAGE FIX.
errs=
err() {
	errs="${errs}error: $1
  $2
"
}

# The GitHub remote and the branch, for the commands printed at the end.
remote=$(git remote -v | awk '$2 ~ /github\.com[:\/]wubbl0rz\/zfs-tierd(\.git)?$/ && $3 == "(push)" { print $1; exit }')
branch=$(git branch --show-current)
head=$(git rev-parse HEAD)
head_short=$(git rev-parse --short HEAD)

# relvers: the release versions on stdin (with or without v), no v.
relvers() { sed 's/^v//' | grep -E "$relversion" || :; }

# suggest NEWEST: the next versions after NEWEST ("" for none), most
# likely first: after a final the patch, minor and major release; after
# a pre-release the next of its kind, the first of each later kind
# (alpha, beta, rc) and the final.
suggest() {
	case $1 in
	"") echo "0.1.0 1.0.0" ;;
	*-*)
		s_core=${1%%-*}
		s_pre=${1#*-}
		s_kind=${s_pre%%.*}
		s_n=${s_pre#*.}
		s="$s_core-$s_kind.$((s_n + 1))"
		s_later=
		case $s_kind in
		alpha) s_later="beta rc" ;;
		beta) s_later=rc ;;
		esac
		for l in $s_later; do s="$s $s_core-$l.1"; done
		echo "$s $s_core"
		;;
	*)
		s_ma=${1%%.*}
		s_r=${1#*.}
		s_mi=${s_r%%.*}
		s_pa=${s_r#*.}
		echo "$s_ma.$s_mi.$((s_pa + 1)) $s_ma.$((s_mi + 1)).0 $((s_ma + 1)).0.0"
		;;
	esac
}

# --- the version and its tag ---
# GitHub's latest release (its /releases/latest redirect) counts too:
# its tag may not be here. Failure is no error.
latest=
if [ -z "$build_only" ]; then
	latest=$(curl -fsS --connect-timeout 5 --max-time 10 -o /dev/null -w '%{redirect_url}' "$homepage/releases/latest" 2>/dev/null) || latest=
	case $latest in */releases/tag/v*) latest=${latest##*/releases/tag/v} ;; *) latest= ;; esac
	latest=$(echo "$latest" | relvers)
fi
latest_missing=
known=$(git tag -l 'v*' | relvers)
if [ -n "$latest" ] && ! git rev-parse -q --verify "refs/tags/v$latest" >/dev/null; then
	latest_missing=1
	echo "note: GitHub's latest release v$latest has no tag here (git fetch --tags ${remote:-<github remote>}); counted for the suggestions"
	known=$(printf '%s\n%s\n' "$known" "$latest")
fi
newest=$(echo "$known" | grep . | vsort | head -1) || newest=
head_tag=$(git tag --points-at HEAD -l 'v*' | relvers | vsort | head -1) || head_tag=

version=
tag=
tag_new=
pre=
apt=
if [ -n "$build_only" ]; then
	version=$want
	tag=v$version
	echo "$version" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$' ||
		die "$version is no version" "a version is X.Y.Z or X.Y.Z-PRE (PRE: letters, digits, dots)"
elif [ -n "$want" ]; then
	version=$want
	tag=v$version
	if ! echo "$version" | grep -Eq "$relversion"; then
		err "$version is no release version" "a release is X.Y.Z, a pre-release X.Y.Z-beta.N (also alpha, rc)"
		tagline="$tag: no version"
		version=
	elif git rev-parse -q --verify "refs/tags/$tag" >/dev/null; then
		if [ "$(git rev-parse "$tag^{commit}")" = "$head" ]; then
			tagline="$tag exists at HEAD ($head_short)"
		else
			err "tag $tag exists, at $(git rev-parse --short "$tag^{commit}"), not at HEAD ($head_short)" \
				"check out $tag to release it, or pick another version"
			tagline="$tag: elsewhere"
		fi
	else
		tag_new=1
	fi
elif [ -n "$head_tag" ]; then
	version=$head_tag
	tag=v$version
	tagline="$tag exists at HEAD ($head_short)"
else
	sugg=$(suggest "$newest")
	newest_s=none
	[ -z "$newest" ] || newest_s=v$newest
	if [ -n "$dry" ]; then
		tagline="none at HEAD ($head_short); newest $newest_s; would suggest$(for s in $sugg; do printf ' v%s' "$s"; done)"
	elif [ -t 0 ]; then
		echo "HEAD ($head_short) has no tag; the newest release is $newest_s. Release as:"
		i=0
		for s in $sugg; do
			i=$((i + 1))
			echo "  $i) v$s"
		done
		printf 'number or version [1]: '
		read -r pick || pick=
		pick=${pick:-1}
		case $pick in
		*[!0-9]*) version=${pick#v} ;;
		*) version=$(echo "$sugg" | tr ' ' '\n' | sed -n "${pick}p" 2>/dev/null) || version= ;;
		esac
		[ -n "$version" ] || die "no such choice: $pick" "a number from 1 to $i, or a version"
		echo "$version" | grep -Eq "$relversion" || die "$version is no release version" "a release is X.Y.Z, a pre-release X.Y.Z-beta.N (also alpha, rc)"
		tag=v$version
		if git rev-parse -q --verify "refs/tags/$tag" >/dev/null; then
			die "tag $tag exists, at $(git rev-parse --short "$tag^{commit}")" "pick another version"
		fi
		tag_new=1
	else
		err "HEAD has no tag and there is no terminal to pick one" \
			"name it: tools/release.sh $(echo "$sugg" | cut -d' ' -f1)"
		tagline="none at HEAD ($head_short)"
	fi
fi
if [ -n "$version" ] && [ -z "$build_only" ]; then
	apt=1
	echo "$version" | grep -Eq "$finalversion" || pre=1
fi
if [ -n "$tag_new" ]; then
	tagline="$tag: new, made at HEAD after \"go on\" (here only)"
	if [ -n "$newest" ] && [ "$(printf '%s\n%s\n' "$newest" "$version" | vsort | head -1)" != "$version" ]; then
		err "$tag is not newer than v$newest" "pick a version after v$newest (e.g. $(suggest "$newest" | cut -d' ' -f1))"
	fi
fi
# The apt repository takes the older releases by their tags here.
if [ -n "$apt" ] && [ -n "$latest_missing" ]; then
	err "GitHub's latest release v$latest has no tag here: the apt repository would lack it" \
		"git fetch --tags ${remote:-<github remote>}"
fi

# --- the changelog and the release notes ---
# section VERSION [FILE]: the text under "## VERSION" (a date or more may
# follow on the line) in HEAD's FILE (CHANGELOG.md).
section() {
	git show "HEAD:${2:-CHANGELOG.md}" 2>/dev/null | awk -v v="$1" '
		/^## / { if (on) exit; h = $2; sub(/^v/, "", h); on = (h == v); next }
		on && /./ { for (; blank > 0; blank--) if (n) print ""; print; n++; next }
		on { blank++ }'
}
# entries: the entries ("- " lines) under "## Unreleased".
entries() { section Unreleased | grep -c '^- ' || :; }
# A new version dates "## Unreleased" (changelog_new); a tag made
# already needs its section.
notes_from=
notes_sec=
changelog_new=
date=$(date +%Y-%m-%d)
if [ -z "$build_only" ]; then
	n=$(entries)
	if [ -n "$version" ] && section "$version" | grep -q .; then
		notes_from="## $version"
		notes_sec=$version
	elif [ -n "$version" ] && [ -z "$tag_new" ]; then
		err "CHANGELOG.md has no section \"## $version\" with entries" \
			"add \"## $version - YYYY-MM-DD\" with its changes, commit; or release a new version"
	elif [ "$n" -eq 0 ]; then
		err "CHANGELOG.md's \"## Unreleased\" has no entries" \
			"write what changed${newest:+ since v$newest} there (\"- \" lines), commit"
	elif [ -z "$version" ]; then
		notes_from="## Unreleased ($n entries)"
		notes_sec=Unreleased
	else
		changelog_new=1
		notes_from="## Unreleased ($n entries), becomes \"## $version - $date\" (a commit before the tag)"
		notes_sec=$version
		[ -n "$branch" ] || err "HEAD is detached: the commit \"CHANGELOG: $version\" would be on no branch" \
			"git switch BRANCH, then run it again"
	fi
	# The release notes: what users must do, what they can try.
	if [ -n "$notes_sec" ] && [ -z "$changelog_new" ] && [ "$notes_sec" != Unreleased ]; then
		section "$notes_sec" RELEASE-NOTES.md | grep -q . ||
			err "RELEASE-NOTES.md has no section \"## $notes_sec\"" \
				"add \"## $notes_sec - YYYY-MM-DD\" with the notes, commit"
	elif [ -n "$notes_sec" ]; then
		section Unreleased RELEASE-NOTES.md | grep -q . ||
			err "RELEASE-NOTES.md's \"## Unreleased\" is empty" \
				"write there what users must do and what they can try, commit"
	fi
fi

# --- the tree ---
changes=$(git status --porcelain | wc -l)
if [ "$changes" -gt 0 ]; then
	if [ -n "$build_only" ]; then
		tree="$changes uncommitted changes: not in the build (HEAD's commit only)"
	else
		err "the tree has $changes changed or untracked files: a release is of the commit alone" \
			"commit them (git status), or move them out of the way"
		tree="$changes changes"
	fi
else
	tree="tree clean"
fi

# --- Go of go.mod is the Dockerfile's ---
go_want=$(sed -n 's/^toolchain go//p' go.mod)
[ -n "$go_want" ] || go_want=$(sed -n 's/^go //p' go.mod)
go_df=$(sed -n 's/^ARG GO_VERSION=//p' "$dockerfile")
if [ "$go_want" != "$go_df" ]; then
	err "go.mod wants go $go_want, $dockerfile has GO_VERSION=$go_df" \
		"set GO_VERSION and GO_SHA256 there (sums: https://go.dev/dl/?mode=json&include=all; at least 7 days old)"
fi

# --- the values in the commands printed for your machine ---
# They are pasted into your shell: a branch, remote, path or ssh name
# only of these characters (a branch like x$(cmd) would run cmd there),
# and single-quoted in the commands.
safe() { case $1 in '' | -* | *[!A-Za-z0-9._/:@+=-]*) return 1 ;; esac; }
q() { printf "'%s'" "$1"; }
mkdir_probe=.
[ ! -d "$outbase" ] || mkdir_probe=$outbase
case $outbase in /*) outabs=$outbase ;; *) outabs=$(pwd)/$outbase ;; esac
out=$outbase/$tag
abs=$outabs/$tag
if [ -z "$build_only" ]; then
	for v in "branch:$branch" "git remote:$remote" "folder:$abs" "ZFS_TIERD_RELEASE_VIA:$via"; do
		[ -n "${v#*:}" ] || continue
		safe "${v#*:}" || err "the ${v%%:*} \"${v#*:}\" has characters a shell reads: the commands for your machine would run them" \
			"use only letters, digits and ._/:@+=- (not first: -)"
	done
fi

# --- space ---
free=$(df -Pk "$mkdir_probe" | awk 'NR == 2 { print $4 }')
space="$((free / 1024 / 1024)) GB free"
if [ "${free:-0}" -lt 1048576 ]; then
	err "only $space in $mkdir_probe: a release needs about 0.5 GB" "free some space"
fi
outline=$out
[ -n "$tag" ] || outline="$outbase/<version>"
[ -z "$tag" ] || [ ! -e "$out" ] || outline="$out (replaced)"

# --- the checks in the build container, at HEAD; the repository key ---
# One image for the repository steps, removed on every exit.
# undo: the commands that take back the commit and the tag made here.
undo=
cleanup() {
	c_st=$?
	if [ "$c_st" -ne 0 ] && [ -n "$undo" ]; then
		echo "undo what release.sh did here: $undo" >&2
		[ -z "${tag_made:-}" ] || echo "or go on with $tag: run tools/release.sh again" >&2
	fi
	[ -z "${log:-}" ] || rm -f "$log"
	[ -z "${work:-}" ] || rm -rf "$work"
	[ -z "${signdir:-}" ] || rm -rf "$signdir"
	docker image rm -f "$image" >/dev/null 2>&1 || :
}
trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

log=$(mktemp "${TMPDIR:-/tmp}/zfs-tierd-release.XXXXXX")
if build check --output type=cacheonly >"$log" 2>&1; then
	checks="gofmt, go vet (stage check, at HEAD)"
else
	checks="failed (stage check)"
	err "the checks in the build container failed (stage check of $dockerfile):
$(grep -v '^#\|^ *$' "$log" | tail -15 | sed 's/^/    /')" "fix what it says, commit"
fi
fpr=
if [ -n "$build_only" ]; then
	keyline="none: --build-only signs nothing"
elif ! build repotools --load -t "$image" >"$log" 2>&1; then
	keyline="?"
	err "the repository image did not build (stage repotools of $dockerfile):
$(grep -v '^#\|^ *$' "$log" | tail -15 | sed 's/^/    /')" "fix what it says"
elif fpr=$(docker run --rm --network none "$image" tools/repo.sh --key 2>"$log"); then
	keyline="repository key $fpr (deploy/apt/zfs-tierd.asc), signs on your machine"
else
	fpr=
	keyline="none"
	err "$(sed -n 's/^error: //p' "$log" | head -1)" "$(sed -n 's/^  //p' "$log" | head -1)"
fi
rm -f "$log"
log=

# --- the repository ---
olds=
if [ -n "$apt" ]; then
	# The tags older than this version, newest first, pre-releases too.
	olds=$({ git tag -l 'v*' | relvers; echo "$version"; } | sort -u | vsort |
		awk -v v="$version" -v n=$((keep - 1)) 'on && c < n { print; c++ } $0 == v { on = 1 }' | tr '\n' ' ') || olds=
	o=$(echo "$olds" | sed 's/\([^ ][^ ]*\)/v\1/g; s/ *$//')
	repoline="apt: the new .debs and those of ${o:-no older release} (older tags here; one not released on GitHub is skipped), built in a container without network, signed on your machine with SHA256SUMS"
elif [ -n "$build_only" ]; then
	repoline="none (--build-only)"
else
	repoline="apt, for every release"
fi

echo "release ${tag:-(no version yet)}${build_only:+ (--build-only, not signed)}"
[ -n "$build_only" ] || echo "  tag        ${tagline:-$tag}"
echo "  tree       $tree"
[ -n "$build_only" ] || echo "  notes      RELEASE-NOTES.md and CHANGELOG.md ${notes_from:-?}"
echo "  checks     $checks"
echo "  key        $keyline"
echo "  repo       $repoline"
echo "  tools      git $(git --version | cut -d' ' -f3), docker $dver, buildx ${bxver#v}, curl"
echo "  out        $outline, $space"
if [ -n "$errs" ]; then
	printf '%s' "$errs" >&2
	exit 1
fi
[ -z "$dry" ] || exit 0
[ -n "$tag" ] || die "no version"
if [ -n "$build_only" ]; then
	:
elif [ -n "$yes" ]; then
	echo "go on: yes (--yes)"
elif [ -t 0 ]; then
	printf 'go on? [y/N] '
	read -r a || a=
	case $a in y | Y | yes) ;; *) die "stopped: nothing done" ;; esac
else
	die "go on? · no terminal to answer: pass --yes (nothing done)" \
		"tools/release.sh --yes $version goes on to the tag, the build and the signatures"
fi

# --- the changelog commit and the tag, here only ---
tag_made=
if [ -n "$changelog_new" ]; then
	for f in CHANGELOG.md RELEASE-NOTES.md; do
		awk -v head="## $version - $date" '
			!done && $0 == "## Unreleased" { print; print ""; print head; done = 1; next }
			{ print }' "$f" >"$f.new"
		mv "$f.new" "$f"
	done
	undo="git checkout -- CHANGELOG.md RELEASE-NOTES.md"
	git commit -q -m "CHANGELOG: $version" -- CHANGELOG.md RELEASE-NOTES.md || die "git commit failed (above)"
	undo="git reset --keep HEAD^"
	echo "CHANGELOG.md, RELEASE-NOTES.md: \"## Unreleased\" is \"## $version - $date\" now (commit $(git rev-parse --short HEAD), here only)"
fi
if [ -n "$tag_new" ]; then
	git tag -a "$tag" -m "zfs-tierd $version" || die "git tag failed (above)"
	tag_made=1
	undo="git tag -d $tag${undo:+; $undo}"
	echo "tagged $tag at HEAD ($(git rev-parse --short HEAD)), here only"
fi
head=$(git rev-parse HEAD)
head_short=$(git rev-parse --short HEAD)

# --- the build ---
epoch=$(git log -1 --format=%ct HEAD)
rm -rf "$out"
mkdir -p "$out"
t0=$(date +%s)
echo "building $tag (HEAD $head_short) with $dockerfile …"
build out --build-arg VERSION="$version" --build-arg SOURCE_DATE_EPOCH="$epoch" \
	--output type=local,dest="$out" || die "the build failed (above)"
echo "built in $(($(date +%s) - t0)) s"
assets=$(cd "$out" && for a in $arches; do
	echo "zfs-tierd_${version}_$a.deb"
	echo "zfs-tierd_${version}_linux_$a.tar.gz"
done | sort)
assets=$(echo "$assets" | tr '\n' ' ')SHA256SUMS
for f in $assets; do
	[ -f "$out/$f" ] || die "the build made no $out/$f"
done
if [ -n "$build_only" ]; then
	echo "$out (not signed, HEAD $head_short):"
	for f in $assets; do echo "  $f"; done
	exit 0
fi
{
	section "$notes_sec" RELEASE-NOTES.md
	printf '\n---\n\nAll changes: [CHANGELOG.md](%s/blob/%s/CHANGELOG.md)\n' "$homepage" "$tag"
} >"$out/NOTES.md"

# --- the repository, before the signatures ---
# OUT/.repo-vX: old/ the older releases, site/ the repository, sign/ its
# signatures (from signdir, checked).
signdir=$outbase/.sign-$tag
rm -rf "$signdir"
mkdir -p "$signdir"
# repo MODE ARGS: tools/repo.sh in the repository container: no
# network, read-only, no capabilities, OUT mounted at /o.
repo() {
	docker run --rm --network none --read-only --cap-drop ALL --security-opt no-new-privileges \
		--tmpfs /tmp:mode=1777,noexec,nosuid,size=64m --user "$(id -u):$(id -g)" -e HOME=/tmp \
		-e SOURCE_DATE_EPOCH="$epoch" -v "$outabs:/o" "$image" tools/repo.sh "$@"
}
tosign="SHA256SUMS"
sigs="SHA256SUMS.asc"
if [ -n "$apt" ]; then
	work=$outbase/.repo-$tag
	rm -rf "$work"
	mkdir -p "$work/old"
	for v in $olds; do
		d=$work/old/v$v
		mkdir -p "$d"
		if [ -f "$outbase/v$v/SHA256SUMS.asc" ]; then
			for f in SHA256SUMS SHA256SUMS.asc $(debs "$v"); do
				cp "$outbase/v$v/$f" "$d/" || die "no $outbase/v$v/$f"
			done
			echo "v$v: from $outbase/v$v"
			continue
		fi
		code=$(curl -sSL --connect-timeout 10 --max-time 30 -o "$d/SHA256SUMS" -w '%{http_code}' \
			"$homepage/releases/download/v$v/SHA256SUMS" 2>/dev/null) || code=
		case $code in
		200) ;;
		404)
			rm -rf "$d"
			echo "v$v: no release on GitHub, skipped"
			continue
			;;
		*) die "cannot download v$v's SHA256SUMS from GitHub (HTTP ${code:-none})" "check the network, then run it again" ;;
		esac
		for f in SHA256SUMS.asc $(debs "$v"); do
			curl -fsSL --connect-timeout 10 --max-time 900 -o "$d/$f" "$homepage/releases/download/v$v/$f" ||
				die "cannot download v$v's $f from GitHub"
		done
		echo "v$v: from GitHub"
	done
	repo --prepare "$version" "/o/$tag" "/o/.repo-$tag/old" "/o/.repo-$tag" ||
		die "the repository was not built (above)"
	cp "$work/site/$debdir/Release" "$signdir/Release"
	tosign="$tosign Release"
	sigs="$sigs InRelease Release.gpg"
fi
cp "$out/SHA256SUMS" "$signdir/SHA256SUMS"

# --- the signatures, on your machine ---
# The block for your machine (one step a line, set -e: it stops at the
# first failure; the temp folder goes on every exit): the files by name
# into a fresh temp folder there (scp: your machine never reads or
# writes this folder itself), each a plain file with exactly the sha256
# printed here, signed there, the signatures back by name. No glob, no
# folder copied.
sabs=$outabs/.sign-$tag
echo
echo "sign on your machine with the repository key $fpr (gpg asks its password; scp from and to $via, ZFS_TIERD_RELEASE_VIA):"
echo
echo "    ( set -e"
echo "      export GNUPGHOME=\"\$HOME/.zfs-tierd-release-gnupg\""
echo "      d=\$(mktemp -d); trap 'rm -rf \"\$d\"' EXIT; cd \"\$d\""
printf '      scp --'
for f in $tosign; do printf ' %s' "$(q "$via:$sabs/$f")"; done
echo " ."
echo "      h() { (sha256sum -- \"\$1\" 2>/dev/null || shasum -a 256 -- \"\$1\") | cut -c1-64; }"
for f in $tosign; do
	h=$(sha256sum -- "$signdir/$f" | cut -c1-64)
	echo "      [ -f $f ] && [ ! -L $f ] && [ \"\$(h $f)\" = $h ] ||"
	echo "        { echo '$f is not the one release.sh made: not signed' >&2; exit 1; }"
done
g="gpg --local-user $fpr --digest-algo SHA512"
echo "      $g --armor --detach-sign --output SHA256SUMS.asc -- SHA256SUMS"
if [ -n "$apt" ]; then
	echo "      $g --clearsign --output InRelease -- Release"
	echo "      $g --armor --detach-sign --output Release.gpg -- Release"
fi
echo "      scp -- $sigs $(q "$via:$sabs/")"
echo "    )"
echo
echo "waiting for $sigs in $signdir (at most $sig_wait s; Ctrl+C stops) …"

# strict: signdir holds only the files to sign, the signatures waited
# for and those moved aside (NAME.badN); anything else (something here
# writes there) stops it.
strict() {
	for p in "$signdir"/* "$signdir"/.[!.]* "$signdir"/..?*; do
		[ -e "$p" ] || [ -L "$p" ] || continue
		n=${p##*/}
		ok=
		for s in $tosign $sigs; do
			case $n in
			"$s") ok=1 ;;
			"$s".bad*) case ${n#"$s".bad} in '' | *[!0-9]*) ;; *) ok=1 ;; esac ;;
			esac
		done
		[ -n "$ok" ] || die "$signdir holds a name release.sh did not write: $(printf '%s' "$n" | tr -c 'A-Za-z0-9._+=-' '?')" \
			"something on this machine writes there: find out what before you sign anything"
	done
}
# The signature checks run on copies in good/, which nothing else
# writes: the signed data are the originals (OUT/vX/SHA256SUMS, the
# repository's Release).
good=$outbase/.good-$tag
rm -rf "$good"
mkdir -p "$good"
data_of() {
	case $1 in
	SHA256SUMS.asc) echo "det /o/$tag/SHA256SUMS" ;;
	InRelease) echo "clear /o/.repo-$tag/site/$debdir/Release" ;;
	Release.gpg) echo "det /o/.repo-$tag/site/$debdir/Release" ;;
	esac
}
waited=0
bad=0
left=$sigs
while [ -n "$left" ]; do
	strict
	still=
	for s in $left; do
		f=$signdir/$s
		if [ ! -f "$f" ] || [ -L "$f" ]; then
			still="$still $s"
			continue
		fi
		size=$(wc -c <"$f")
		last=$(cat "$good/$s.size" 2>/dev/null) || last=
		echo "$size" >"$good/$s.size"
		if [ "$size" -eq 0 ] || [ "$size" != "$last" ]; then
			still="$still $s"
			continue
		fi
		cp "$f" "$good/$s"
		# shellcheck disable=SC2046 # two words: the kind, the data
		set -- $(data_of "$s")
		if said=$(repo --check-sig "$1" "/o/.good-$tag/$s" "$2" 2>&1); then
			echo "  $said"
		else
			bad=$((bad + 1))
			mv "$f" "$f.bad$bad"
			rm -f "$good/$s" "$good/$s.size"
			echo "$f does not verify, moved to $s.bad$bad; waiting on:" >&2
			echo "$said" | sed 's/^/  /' >&2
			still="$still $s"
		fi
	done
	left=${still# }
	[ -n "$left" ] || break
	[ "$waited" -lt "$sig_wait" ] || die "no good $left in $signdir after $sig_wait s" \
		"sign and run tools/release.sh $version again (the build is cached), or --sig-wait SECONDS"
	sleep 1
	waited=$((waited + 1))
done
cp "$good/SHA256SUMS.asc" "$out/SHA256SUMS.asc"
assets="$assets SHA256SUMS.asc"

if [ -n "$apt" ]; then
	mkdir -p "$work/sign"
	cp "$good/InRelease" "$good/Release.gpg" "$work/sign/"
	repo --finish "$version" "/o/$tag" "/o/.repo-$tag/old" "/o/.repo-$tag" ||
		die "the repository was not packed (above)"
	[ -f "$out/zfs-tierd-repo-$tag.tar.gz" ] || die "no $out/zfs-tierd-repo-$tag.tar.gz"
	assets="$assets zfs-tierd-repo-$tag.tar.gz"
fi
rm -rf "$good" "$signdir"
signdir=
[ -z "${work:-}" ] || rm -rf "$work"
work=

# --- publish, by hand ---
echo
echo "release $tag in $out (notes: $out/NOTES.md, from RELEASE-NOTES.md):"
for f in $assets; do
	echo "  $f ($(du -h "$out/$f" | cut -f1))"
done
r=$(q "${remote:-origin}")
note=
[ -z "$pre" ] || note=" (a pre-release: GitHub marks it \"latest\" unless you add --prerelease; it is in the apt repository either way)"
echo
echo "nothing is pushed. To publish$note:"
echo
echo "1. the branch and the tag $tag (HEAD $head_short), where you push from (here: $(pwd)):"
echo
echo "    git push $r${branch:+ $(q "$branch")} $tag"
echo
echo "2. the release on GitHub, on the machine with your gh login (scp from $via):"
echo
echo "    ( set -e"
echo "      d=\$(mktemp -d); trap 'rm -rf \"\$d\"' EXIT"
echo "      scp -r $(q "$via:$abs") \"\$d/\""
echo "      cd \"\$d/$tag\""
echo "      gh release create $tag --repo $ghrepo --verify-tag \\"
echo "        --title 'zfs-tierd $version' --notes-file NOTES.md \\"
last=${assets##* }
for f in $assets; do
	if [ "$f" = "$last" ]; then echo "        $f"; else echo "        $f \\"; fi
done
echo "    )"
if [ -n "$apt" ]; then
	echo
	echo "the apt repository: the Pages workflow (.github/workflows/pages.yml) checks and publishes zfs-tierd-repo-$tag.tar.gz on \"release published\" (once: Settings, Pages, Source: GitHub Actions)"
fi
