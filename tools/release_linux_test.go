package tools

// Tests of tools/release.sh. Each run is in its own temp git repo with a
// PATH of real tools plus fakes: docker logs its calls, writes small
// real .debs for the stage out and runs tools/repo.sh of the temp repo
// for the repository container (its /o mapped to the folder mounted);
// gpg and gpgv are the fakes of helpers_linux_test.go; curl serves the
// files of a fake GitHub folder. Nothing can be built, pushed or tagged
// outside the temp repo.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fakeDocker: version, buildx version, buildx build (the stage out
// writes the release files with mkdebs; check fails with
// FAKE_CHECK=fail), run (the repository container: tools/repo.sh of
// FAKE_IMAGE, /o/ mapped to the mounted folder), image rm. Every call
// goes to $FAKE_DOCKER_LOG, one line each.
const fakeDocker = `#!/bin/sh
echo "$*" >>"$FAKE_DOCKER_LOG"
case $1 in
version) [ -z "${FAKE_DOCKER_DOWN:-}" ] || exit 1; echo 29.10.2; exit 0 ;;
buildx) ;;
run)
	shift
	src=
	while [ $# -gt 0 ]; do
		case $1 in
		-v) src=${2%:/o}; shift ;;
		-e) case $2 in SOURCE_DATE_EPOCH=*) export "$2" ;; esac; shift ;;
		--tmpfs | --user | --security-opt | --cap-drop | --network) shift ;;
		zfs-tierd-release-tools) shift; break ;;
		esac
		shift
	done
	n=$#
	while [ $n -gt 0 ]; do
		a=$1
		shift
		case $a in /o/*) a=$src/${a#/o/} ;; esac
		set -- "$@" "$a"
		n=$((n - 1))
	done
	cd "$FAKE_IMAGE"
	exec "$@"
	;;
*) exit 0 ;;
esac
[ "$2" != version ] || { echo "github.com/docker/buildx v0.39.1 0123456"; exit 0; }
shift 2
target= dest= ver=
while [ $# -gt 0 ]; do
	case $1 in
	--target) target=$2; shift ;;
	--output) case $2 in type=local,dest=*) dest=${2#type=local,dest=} ;; esac; shift ;;
	--build-arg) case $2 in VERSION=*) ver=${2#VERSION=} ;; esac; shift ;;
	-f | -t) shift ;;
	esac
	shift
done
tar -tf - >"$FAKE_DOCKER_LOG.context.$target"
case $target in
check) [ "${FAKE_CHECK:-}" != fail ] || { echo "gofmt -l: cmd/zfs-tierd/x.go" >&2; exit 1; } ;;
out)
	[ "${FAKE_BUILD:-}" != fail ] || { echo "fake build: failed" >&2; exit 1; }
	"$FAKE_MKDEBS" "$ver" "$dest"
	;;
esac
exit 0
`

// fakeCurl: -o FILE [-w '%{http_code}'] URL, served from $FAKE_GH
// (URL .../releases/download/TAG/NAME → $FAKE_GH/TAG/NAME); 404 else.
// .../releases/latest redirects to the tag in $FAKE_GH/latest (none: 404).
const fakeCurl = `#!/bin/sh
echo "curl $*" >>"$FAKE_DOCKER_LOG"
out= w= f= url=
while [ $# -gt 0 ]; do
	case $1 in
	-o) out=$2; shift ;;
	-w) w=$2; shift ;;
	-*f*) f=1 ;;
	-*) ;;
	*) url=$1 ;;
	esac
	shift
done
case $url in
*/releases/latest)
	[ -f "$FAKE_GH/latest" ] || exit 22
	[ "$w" != '%{redirect_url}' ] || printf '%s/tag/%s' "${url%/latest}" "$(cat "$FAKE_GH/latest")"
	exit 0
	;;
esac
p=$FAKE_GH/${url#*/releases/download/}
if [ -f "$p" ]; then
	cp "$p" "$out"
	[ -z "$w" ] || printf 200
	exit 0
fi
echo "Not Found" >"$out"
[ -z "$w" ] || printf 404
[ -z "$f" ] || exit 22
exit 0
`

const sandboxChangelog = "# Changelog\n\n## Unreleased\n\n- next\n- more\n\n## 9.9.8 - 2026-12-01\n\n- old\n"

// sandboxNotes is the RELEASE-NOTES.md of the sandbox.
const sandboxNotes = "# Release notes\n\n## Unreleased\n\nTry the new thing.\n\n## 9.9.8 - 2026-12-01\n\nOld notes.\n"

type sandbox struct {
	dir, repo, bin, log, gh string
}

// installFpr: the fingerprint in guide/install.md, real or the placeholder.
var installFpr = regexp.MustCompile("(fingerprint is `)([0-9A-F]{40}|FINGERPRINT-TO-BE-FILLED-IN)")

// newSandbox: a repo with the release tools, a key whose fingerprint
// guide/install.md shows, a CHANGELOG.md with two entries under
// Unreleased and a section 9.9.8, and a bin folder of real tools and
// fakes.
func newSandbox(t *testing.T) *sandbox {
	t.Helper()
	d := t.TempDir()
	s := &sandbox{dir: d, repo: filepath.Join(d, "repo"), bin: filepath.Join(d, "bin"),
		log: filepath.Join(d, "docker.log"), gh: filepath.Join(d, "gh")}
	linkTools(t, s.bin, realTools...)
	installFakeGpg(t, s.bin)
	write(t, filepath.Join(s.bin, "docker"), fakeDocker, 0o755)
	write(t, filepath.Join(s.bin, "curl"), fakeCurl, 0o755)
	write(t, filepath.Join(s.bin, "hostname"), "#!/bin/sh\necho devvm\n", 0o755)
	write(t, filepath.Join(d, "mkdebs"), mkDebs, 0o755)
	r := s.repo
	for _, f := range []string{"tools/release.sh", "tools/repo.sh", "tools/pages-check.sh"} {
		copyFile(t, f, filepath.Join(r, f), 0o755)
	}
	for _, f := range []string{"tools/repo-site.sh", "tools/nfpm.yaml", "tools/release/Dockerfile", "go.mod"} {
		copyFile(t, f, filepath.Join(r, f), 0o644)
	}
	write(t, filepath.Join(r, "deploy/apt/zfs-tierd.asc"), fakePubKey(testFpr), 0o644)
	// The real key's fingerprint (or the placeholder) becomes the fake key's.
	install := installFpr.ReplaceAllString(string(read(t, "../guide/install.md")), "${1}"+testFpr)
	if !strings.Contains(install, testFpr) {
		t.Fatal("guide/install.md shows no fingerprint")
	}
	write(t, filepath.Join(r, "guide/install.md"), install, 0o644)
	write(t, filepath.Join(r, "CHANGELOG.md"), sandboxChangelog, 0o644)
	write(t, filepath.Join(r, "RELEASE-NOTES.md"), sandboxNotes, 0o644)
	write(t, filepath.Join(r, ".gitignore"), "/dist/\n", 0o644)
	s.git(t, "init", "-q", "-b", "main")
	s.git(t, "add", "-A")
	s.git(t, "commit", "-q", "-m", "init")
	s.git(t, "remote", "add", "github", "git@github.com:wubbl0rz/zfs-tierd.git")
	return s
}

func (s *sandbox) env(extra []string) []string {
	return append([]string{
		"PATH=" + s.bin, "HOME=" + filepath.Join(s.dir, "home"), "LC_ALL=C", "TMPDIR=" + s.dir,
		"FAKE_DOCKER_LOG=" + s.log, "FAKE_IMAGE=" + s.repo, "FAKE_MKDEBS=" + filepath.Join(s.dir, "mkdebs"),
		"FAKE_GH=" + s.gh, "ZFS_TIERD_RELEASE_VIA=devvm.test",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
	}, extra...)
}

func (s *sandbox) git(t *testing.T, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = s.repo
	cmd.Env = s.env(nil)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// run runs release.sh with stdin /dev/null (no terminal), for at most
// two minutes.
func (s *sandbox) run(t *testing.T, extra []string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(s.repo, "tools/release.sh"), args...)
	cmd.Dir = s.repo
	cmd.Env = s.env(extra)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (s *sandbox) start(t *testing.T, extra []string, args ...string) *started {
	t.Helper()
	cmd := exec.Command(filepath.Join(s.repo, "tools/release.sh"), args...)
	cmd.Dir = s.repo
	cmd.Env = s.env(extra)
	return startCmd(t, cmd)
}

func (s *sandbox) dockerLog(t *testing.T) string {
	t.Helper()
	b, _ := os.ReadFile(s.log)
	return string(b)
}

// untouched: no tag, no new commit, nothing built.
func (s *sandbox) untouched(t *testing.T) {
	t.Helper()
	if tags := s.git(t, "tag", "-l"); tags != "" {
		t.Errorf("tagged: %s", tags)
	}
	if log := s.git(t, "log", "--format=%s"); strings.Contains(log, "CHANGELOG:") {
		t.Errorf("committed:\n%s", log)
	}
	if strings.Contains(s.dockerLog(t), "--target out") {
		t.Error("the release was built")
	}
}

// commit: one more commit, so that HEAD is not the first.
func (s *sandbox) commit(t *testing.T) {
	t.Helper()
	write(t, filepath.Join(s.repo, "x"), "x", 0o644)
	s.git(t, "add", "x")
	s.git(t, "commit", "-q", "-m", "x")
}

// oldRelease puts the signed release files of version on the fake
// GitHub (with sigFpr's signature) and tags an earlier commit with it.
func (s *sandbox) oldRelease(t *testing.T, version, sigFpr string) {
	t.Helper()
	d := filepath.Join(s.gh, "v"+version)
	cmd := exec.Command(filepath.Join(s.dir, "mkdebs"), version, d)
	cmd.Env = s.env(nil)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("mkdebs: %v\n%s", err, out)
	}
	write(t, filepath.Join(d, "SHA256SUMS.asc"), fakeSig(sigFpr, "10", read(t, filepath.Join(d, "SHA256SUMS"))), 0o644)
	s.tagOld(t, version)
}

// tagOld tags the first commit vVERSION.
func (s *sandbox) tagOld(t *testing.T, version string) {
	t.Helper()
	first := strings.TrimSpace(s.git(t, "rev-list", "--max-parents=0", "HEAD"))
	s.git(t, "tag", "-a", "v"+version, "-m", version, first)
}

// sign writes the signatures release.sh waits for into its sign
// folder: SHA256SUMS.asc, and with Release there InRelease and
// Release.gpg.
func (s *sandbox) sign(t *testing.T, tag, fpr string) {
	t.Helper()
	d := filepath.Join(s.repo, "dist/.sign-"+tag)
	sums := read(t, filepath.Join(d, "SHA256SUMS"))
	// The data to sign is exactly the release's.
	if string(sums) != string(read(t, filepath.Join(s.repo, "dist", tag, "SHA256SUMS"))) {
		t.Fatal("the SHA256SUMS to sign is not the release's")
	}
	write(t, filepath.Join(d, "SHA256SUMS.asc"), fakeSig(fpr, "10", sums), 0o644)
	if rel, err := os.ReadFile(filepath.Join(d, "Release")); err == nil {
		write(t, filepath.Join(d, "InRelease"), fakeClear(fpr, "10", rel), 0o644)
		write(t, filepath.Join(d, "Release.gpg"), fakeSig(fpr, "10", rel), 0o644)
	}
}

func TestReleaseNoDocker(t *testing.T) {
	s := newSandbox(t)
	_ = os.Remove(filepath.Join(s.bin, "docker"))
	out, err := s.run(t, nil, "--dry-run", "9.9.9")
	mustFail(t, out, err, "missing: docker (a release needs git, docker with buildx and curl here; nothing done)")
	s = newSandbox(t)
	out, err = s.run(t, []string{"FAKE_DOCKER_DOWN=1"}, "--dry-run", "9.9.9")
	mustFail(t, out, err, "docker does not answer")
	s.untouched(t)
}

// Without a terminal "go on?" names --yes; --dry-run asks nothing and
// builds nothing, but runs every check.
func TestReleaseNoTerminal(t *testing.T) {
	s := newSandbox(t)
	out, err := s.run(t, nil, "9.9.9")
	mustFail(t, out, err, "release v9.9.9", "go on? · no terminal to answer: pass --yes (nothing done)")
	s.untouched(t)
	out, err = s.run(t, nil, "--dry-run", "9.9.9")
	if err != nil || strings.Contains(out, "--yes") || !strings.Contains(out, "key        repository key "+testFpr) ||
		!strings.Contains(out, `notes      RELEASE-NOTES.md and CHANGELOG.md ## Unreleased (2 entries), becomes "## 9.9.9 - `) || !strings.Contains(out, "checks     gofmt, go vet") {
		t.Errorf("--dry-run: %v\n%s", err, out)
	}
	s.untouched(t)
	log := s.dockerLog(t)
	for _, w := range []string{"--target check --output type=cacheonly -", "--target repotools --load -t zfs-tierd-release-tools -",
		"run --rm --network none zfs-tierd-release-tools tools/repo.sh --key", "image rm -f zfs-tierd-release-tools"} {
		if !strings.Contains(log, w) {
			t.Errorf("docker log lacks %q:\n%s", w, log)
		}
	}
}

// A new version needs text under the release notes' Unreleased: the
// notes on GitHub come from there.
func TestReleaseNotesEmpty(t *testing.T) {
	s := newSandbox(t)
	write(t, filepath.Join(s.repo, "RELEASE-NOTES.md"), "# Release notes\n\n## Unreleased\n\n## 9.9.8 - 2026-12-01\n\nOld notes.\n", 0o644)
	s.git(t, "commit", "-q", "-am", "no notes")
	out, err := s.run(t, nil, "--dry-run", "9.9.9")
	mustFail(t, out, err, "error: RELEASE-NOTES.md's \"## Unreleased\" is empty\n  write there what users must do and what they can try, commit")
	s.git(t, "rm", "-q", "RELEASE-NOTES.md")
	s.git(t, "commit", "-q", "-m", "no file")
	out, err = s.run(t, nil, "--dry-run", "9.9.9")
	mustFail(t, out, err, "error: RELEASE-NOTES.md's \"## Unreleased\" is empty")
	s.untouched(t)
}

// The preflight says every problem at once and builds nothing: the
// placeholder key, no changelog section, a dirty tree, another Go, the
// stage check.
func TestReleasePreflightAll(t *testing.T) {
	s := newSandbox(t)
	copyFile(t, "deploy/apt/zfs-tierd.asc", filepath.Join(s.repo, "deploy/apt/zfs-tierd.asc"), 0o644)
	write(t, filepath.Join(s.repo, "CHANGELOG.md"), "# Changelog\n\n## Unreleased\n\n## 9.9.8\n\n- old\n", 0o644)
	write(t, filepath.Join(s.repo, "RELEASE-NOTES.md"), "# Release notes\n\n## Unreleased\n\n## 9.9.8\n\nOld.\n", 0o644)
	df := filepath.Join(s.repo, "tools/release/Dockerfile")
	write(t, df, strings.Replace(string(read(t, df)), "\nARG GO_VERSION=", "\nARG GO_VERSION=1.0.", 1), 0o644)
	s.git(t, "commit", "-q", "-am", "broken")
	write(t, filepath.Join(s.repo, "untracked"), "x", 0o644)
	out, err := s.run(t, []string{"FAKE_CHECK=fail"}, "--yes", "9.9.9")
	mustFail(t, out, err,
		"error: CHANGELOG.md's \"## Unreleased\" has no entries", "write what changed there (\"- \" lines), commit",
		"error: the tree has 1 changed or untracked files",
		"tools/release/Dockerfile has GO_VERSION=1.0.",
		"error: the checks in the build container failed", "gofmt -l: cmd/zfs-tierd/x.go",
		"error: deploy/apt/zfs-tierd.asc holds no public key, or more than one (the placeholder?)")
	s.untouched(t)
	if strings.Contains(out, "waiting for") {
		t.Error("it waited for signatures")
	}
}

// The version: X.Y.Z or X.Y.Z-(alpha|beta|rc).N, newer than every tag;
// a tag that exists must be at HEAD.
func TestReleaseVersion(t *testing.T) {
	s := newSandbox(t)
	for _, v := range []string{"1.2", "9.9.9-beta1", "09.1.1", "9.9.9-beta.0", "9.9.9-gamma.1", "9.9.9-rc1"} {
		out, err := s.run(t, nil, "--dry-run", v)
		mustFail(t, out, err, "error: "+v+" is no release version", "a release is X.Y.Z, a pre-release X.Y.Z-beta.N (also alpha, rc)")
	}
	if out, err := s.run(t, nil, "--dry-run", "v9.9.9-beta.1"); err != nil || !strings.Contains(out, "release v9.9.9-beta.1\n") {
		t.Errorf("9.9.9-beta.1: %v\n%s", err, out)
	}
	s.tagOld(t, "9.9.9")
	write(t, filepath.Join(s.repo, "CHANGELOG.md"), "# Changelog\n\n## Unreleased\n\n## 9.9.9 - 2026-12-16\n\n- x\n", 0o644)
	write(t, filepath.Join(s.repo, "RELEASE-NOTES.md"), "# Release notes\n\n## Unreleased\n\n## 9.9.9 - 2026-12-16\n\nx\n", 0o644)
	s.git(t, "add", "CHANGELOG.md", "RELEASE-NOTES.md")
	s.git(t, "commit", "-q", "-m", "x")
	out, err := s.run(t, nil, "--dry-run", "9.9.9")
	mustFail(t, out, err, "error: tag v9.9.9 exists, at ")
	out, err = s.run(t, nil, "--dry-run", "9.9.8")
	mustFail(t, out, err, "error: v9.9.8 is not newer than v9.9.9")
	out, err = s.run(t, nil, "--dry-run", "9.9.9-rc.1")
	mustFail(t, out, err, "error: v9.9.9-rc.1 is not newer than v9.9.9")
	s.git(t, "tag", "-d", "v9.9.9")
	s.git(t, "tag", "-a", "v9.9.9", "-m", "x")
	if out, err := s.run(t, nil, "--dry-run", "9.9.9"); err != nil || !strings.Contains(out, "v9.9.9 exists at HEAD") {
		t.Errorf("the tag at HEAD: %v\n%s", err, out)
	}
}

// The values in the commands printed for the maintainer's shell: a
// branch or ssh name a shell would read is refused before anything.
func TestReleaseHostCommandValues(t *testing.T) {
	s := newSandbox(t)
	s.git(t, "checkout", "-q", "-b", "x$(touch${IFS}PWNED)")
	out, err := s.run(t, nil, "--dry-run", "9.9.9")
	mustFail(t, out, err, `the branch "x$(touch${IFS}PWNED)" has characters a shell reads`, "use only letters, digits and ._/:@+=- (not first: -)")
	s.git(t, "checkout", "-q", "-b", "fine/branch-1.2")
	out, err = s.run(t, []string{"ZFS_TIERD_RELEASE_VIA=-oProxyCommand=sh"}, "--dry-run", "9.9.9")
	mustFail(t, out, err, `the ZFS_TIERD_RELEASE_VIA "-oProxyCommand=sh" has characters`)
	if strings.Contains(out, "the branch") {
		t.Errorf("fine/branch-1.2 refused:\n%s", out)
	}
	if out, err := s.run(t, []string{"ZFS_TIERD_RELEASE_VIA=me@devvm.test"}, "--dry-run", "9.9.9"); err != nil {
		t.Errorf("a plain branch and ssh name: %v\n%s", err, out)
	}
	gone(t, filepath.Join(s.repo, "PWNED"))
	s.untouched(t)
}

// A final release, the whole run: CHANGELOG.md's Unreleased dated and
// committed, the tag, the build, the older releases (one on GitHub, one
// tag never released), the repository, the block for the maintainer's
// machine, a signature by another key moved aside, the good ones taken,
// the repository packed and checked, the commands to publish. Nothing
// pushed.
func TestReleaseFinal(t *testing.T) {
	s := newSandbox(t)
	s.oldRelease(t, "9.9.7", testFpr)
	s.tagOld(t, "9.9.8") // tagged, never released: skipped
	r := s.start(t, nil, "--yes", "--sig-wait", "60", "9.9.9")
	r.waitFor(t, "waiting for SHA256SUMS.asc InRelease Release.gpg in dist/.sign-v9.9.9 (at most 60 s")
	out := r.out.String()
	sd := s.repo + "/dist/.sign-v9.9.9"
	sumsHash := sha256hex(read(t, filepath.Join(sd, "SHA256SUMS")))
	relHash := sha256hex(read(t, filepath.Join(sd, "Release")))
	for _, w := range []string{
		"v9.9.7: from GitHub", "v9.9.8: no release on GitHub, skipped",
		"v9.9.7: SHA256SUMS signed by the repository key, .debs match",
		"    ( set -e\n      export GNUPGHOME=\"$HOME/.zfs-tierd-release-gnupg\"\n",
		"      scp -- 'devvm.test:" + sd + "/SHA256SUMS' 'devvm.test:" + sd + "/Release' .\n",
		"      [ -f SHA256SUMS ] && [ ! -L SHA256SUMS ] && [ \"$(h SHA256SUMS)\" = " + sumsHash + " ] ||\n",
		"      [ -f Release ] && [ ! -L Release ] && [ \"$(h Release)\" = " + relHash + " ] ||\n",
		"      gpg --local-user " + testFpr + " --digest-algo SHA512 --armor --detach-sign --output SHA256SUMS.asc -- SHA256SUMS\n",
		"      gpg --local-user " + testFpr + " --digest-algo SHA512 --clearsign --output InRelease -- Release\n",
		"      gpg --local-user " + testFpr + " --digest-algo SHA512 --armor --detach-sign --output Release.gpg -- Release\n",
		"      scp -- SHA256SUMS.asc InRelease Release.gpg 'devvm.test:" + sd + "/'\n    )\n",
	} {
		if !strings.Contains(out, w) {
			t.Errorf("output lacks %q", w)
		}
	}
	// Another key: moved aside, waited on.
	write(t, filepath.Join(sd, "SHA256SUMS.asc"), fakeSig(otherFpr, "10", read(t, filepath.Join(sd, "SHA256SUMS"))), 0o644)
	r.waitFor(t, "SHA256SUMS.asc does not verify, moved to SHA256SUMS.asc.bad1")
	there(t, filepath.Join(sd, "SHA256SUMS.asc.bad1"))
	s.sign(t, "v9.9.9", testFpr)
	if err := r.wait(t); err != nil {
		t.Fatalf("release.sh: %v\n%s", err, r.out)
	}
	out = r.out.String()
	t.Log(out)
	head := strings.TrimSpace(s.git(t, "rev-parse", "--short", "HEAD"))
	for _, w := range []string{
		"SHA256SUMS.asc: signed by the repository key " + testFpr,
		"the site checked into", "versions 9.9.9 9.9.7",
		"release v9.9.9 in dist/v9.9.9",
		"1. the branch and the tag v9.9.9 (HEAD " + head + "), where you push from (here: " + s.repo + "):\n\n    git push 'github' 'main' v9.9.9\n",
		"      scp -r 'devvm.test:" + s.repo + "/dist/v9.9.9' \"$d/\"\n      cd \"$d/v9.9.9\"\n",
		"      gh release create v9.9.9 --repo wubbl0rz/zfs-tierd --verify-tag \\\n        --title 'zfs-tierd 9.9.9' --notes-file NOTES.md \\\n" +
			"        zfs-tierd_9.9.9_amd64.deb \\\n        zfs-tierd_9.9.9_arm64.deb \\\n        zfs-tierd_9.9.9_linux_amd64.tar.gz \\\n" +
			"        zfs-tierd_9.9.9_linux_arm64.tar.gz \\\n        SHA256SUMS \\\n        SHA256SUMS.asc \\\n        zfs-tierd-repo-v9.9.9.tar.gz\n    )\n",
		"the Pages workflow (.github/workflows/pages.yml) checks and publishes zfs-tierd-repo-v9.9.9.tar.gz",
	} {
		if !strings.Contains(out, w) {
			t.Errorf("output lacks %q", w)
		}
	}
	rel := filepath.Join(s.repo, "dist/v9.9.9")
	if got, want := string(read(t, filepath.Join(rel, "NOTES.md"))),
		"Try the new thing.\n\n---\n\nAll changes: [CHANGELOG.md](https://github.com/wubbl0rz/zfs-tierd/blob/v9.9.9/CHANGELOG.md)\n"; got != want {
		t.Errorf("NOTES.md:\n%s\nwant:\n%s", got, want)
	}
	if got := string(read(t, filepath.Join(rel, "SHA256SUMS.asc"))); got != fakeSig(testFpr, "10", read(t, filepath.Join(rel, "SHA256SUMS"))) {
		t.Errorf("SHA256SUMS.asc: %q", got)
	}
	names := tarNames(t, filepath.Join(rel, "zfs-tierd-repo-v9.9.9.tar.gz"))
	if want := "deb/InRelease deb/Packages deb/Packages.gz deb/Release deb/Release.gpg " +
		"deb/zfs-tierd_9.9.7_amd64.deb deb/zfs-tierd_9.9.7_arm64.deb deb/zfs-tierd_9.9.9_amd64.deb deb/zfs-tierd_9.9.9_arm64.deb " +
		"zfs-tierd.asc zfs-tierd.gpg"; names != want {
		t.Errorf("the repository tarball: %s\nwant: %s", names, want)
	}
	for _, p := range []string{"dist/.sign-v9.9.9", "dist/.repo-v9.9.9", "dist/.good-v9.9.9"} {
		gone(t, filepath.Join(s.repo, p))
	}
	if tags := s.git(t, "tag", "-l"); tags != "v9.9.7\nv9.9.8\nv9.9.9\n" {
		t.Errorf("tags: %q", tags)
	}
	// Unreleased dated, committed, tagged; nothing else in the commit.
	today := time.Now().Format("2006-01-02")
	if got, want := s.git(t, "show", "HEAD:CHANGELOG.md"), "# Changelog\n\n## Unreleased\n\n## 9.9.9 - "+today+
		"\n\n- next\n- more\n\n## 9.9.8 - 2026-12-01\n\n- old\n"; got != want {
		t.Errorf("CHANGELOG.md:\n%s\nwant:\n%s", got, want)
	}
	if got, want := s.git(t, "show", "HEAD:RELEASE-NOTES.md"), "# Release notes\n\n## Unreleased\n\n## 9.9.9 - "+today+
		"\n\nTry the new thing.\n\n## 9.9.8 - 2026-12-01\n\nOld notes.\n"; got != want {
		t.Errorf("RELEASE-NOTES.md:\n%s\nwant:\n%s", got, want)
	}
	if got := s.git(t, "log", "-1", "--format=%s|%an", "--name-only"); got != "CHANGELOG: 9.9.9|t\n\nCHANGELOG.md\nRELEASE-NOTES.md\n" {
		t.Errorf("the commit: %q", got)
	}
	if got := s.git(t, "rev-parse", "v9.9.9^{commit}"); got != s.git(t, "rev-parse", "HEAD") {
		t.Errorf("v9.9.9 is not at HEAD")
	}
	if got := s.git(t, "tag", "-l", "--format=%(objecttype) %(contents:subject)", "v9.9.9"); got != "tag zfs-tierd 9.9.9\n" {
		t.Errorf("the tag: %q", got)
	}
	if s.git(t, "status", "--porcelain") != "" {
		t.Error("the tree is not clean")
	}
	log := s.dockerLog(t)
	for _, w := range []string{
		"--target out --build-arg VERSION=9.9.9 --build-arg SOURCE_DATE_EPOCH=",
		"run --rm --network none --read-only --cap-drop ALL --security-opt no-new-privileges --tmpfs /tmp:mode=1777,noexec,nosuid,size=64m --user ",
		" -v " + s.repo + "/dist:/o zfs-tierd-release-tools tools/repo.sh --prepare 9.9.9 /o/v9.9.9 /o/.repo-v9.9.9/old /o/.repo-v9.9.9\n",
		"tools/repo.sh --finish 9.9.9 /o/v9.9.9 /o/.repo-v9.9.9/old /o/.repo-v9.9.9\n",
		"image rm -f zfs-tierd-release-tools",
	} {
		if !strings.Contains(log, w) {
			t.Errorf("docker log lacks %q:\n%s", w, log)
		}
	}
	// The context is the commit's tree.
	ctx := string(read(t, s.log+".context.out"))
	if !strings.Contains(ctx, "tools/release.sh\n") || strings.Contains(ctx, "dist/") {
		t.Errorf("the context:\n%s", ctx)
	}
}

// A pre-release, the whole run, like a final: Unreleased dated and
// committed, the tag, the apt repository with the older releases
// (pre-releases too) signed with SHA256SUMS, packed and checked; no
// --prerelease, the Pages line.
func TestReleasePrerelease(t *testing.T) {
	s := newSandbox(t)
	s.oldRelease(t, "9.9.7", testFpr)
	s.oldRelease(t, "10.0.0-alpha.1", testFpr)
	r := s.start(t, nil, "--yes", "--sig-wait", "60", "10.0.0-beta.1")
	r.waitFor(t, "waiting for SHA256SUMS.asc InRelease Release.gpg in dist/.sign-v10.0.0-beta.1")
	s.sign(t, "v10.0.0-beta.1", testFpr)
	if err := r.wait(t); err != nil {
		t.Fatalf("release.sh: %v\n%s", err, r.out)
	}
	out := r.out.String()
	t.Log(out)
	for _, w := range []string{
		"repo       apt: the new .debs and those of v10.0.0-alpha.1 v9.9.7 (older tags here",
		`notes      RELEASE-NOTES.md and CHANGELOG.md ## Unreleased (2 entries), becomes "## 10.0.0-beta.1 - `,
		"v10.0.0-alpha.1: from GitHub", "v10.0.0-alpha.1: SHA256SUMS signed by the repository key, .debs match",
		"the site checked into", "versions 10.0.0-beta.1 10.0.0-alpha.1 9.9.7,",
		"nothing is pushed. To publish (a pre-release: GitHub marks it \"latest\" unless you add --prerelease; it is in the apt repository either way):\n",
		"gh release create v10.0.0-beta.1 --repo wubbl0rz/zfs-tierd --verify-tag \\\n",
		"        SHA256SUMS.asc \\\n        zfs-tierd-repo-v10.0.0-beta.1.tar.gz\n    )\n",
		"the Pages workflow (.github/workflows/pages.yml) checks and publishes zfs-tierd-repo-v10.0.0-beta.1.tar.gz",
	} {
		if !strings.Contains(out, w) {
			t.Errorf("output lacks %q", w)
		}
	}
	if strings.Contains(out, "--verify-tag --prerelease") {
		t.Error("gh release create with --prerelease")
	}
	rel := filepath.Join(s.repo, "dist/v10.0.0-beta.1")
	names := tarNames(t, filepath.Join(rel, "zfs-tierd-repo-v10.0.0-beta.1.tar.gz"))
	if want := "deb/InRelease deb/Packages deb/Packages.gz deb/Release deb/Release.gpg " +
		"deb/zfs-tierd_10.0.0-alpha.1_amd64.deb deb/zfs-tierd_10.0.0-alpha.1_arm64.deb " +
		"deb/zfs-tierd_10.0.0-beta.1_amd64.deb deb/zfs-tierd_10.0.0-beta.1_arm64.deb " +
		"deb/zfs-tierd_9.9.7_amd64.deb deb/zfs-tierd_9.9.7_arm64.deb zfs-tierd.asc zfs-tierd.gpg"; names != want {
		t.Errorf("the repository tarball: %s\nwant: %s", names, want)
	}
	if !strings.HasPrefix(string(read(t, filepath.Join(rel, "NOTES.md"))), "Try the new thing.\n\n---\n") {
		t.Error("NOTES.md is not Unreleased")
	}
	// Unreleased is the pre-release's section now, committed, tagged.
	today := time.Now().Format("2006-01-02")
	if got, want := s.git(t, "show", "HEAD:CHANGELOG.md"), "# Changelog\n\n## Unreleased\n\n## 10.0.0-beta.1 - "+today+
		"\n\n- next\n- more\n\n## 9.9.8 - 2026-12-01\n\n- old\n"; got != want {
		t.Errorf("CHANGELOG.md:\n%s\nwant:\n%s", got, want)
	}
	if got := s.git(t, "log", "-1", "--format=%s", "--name-only"); got != "CHANGELOG: 10.0.0-beta.1\n\nCHANGELOG.md\nRELEASE-NOTES.md\n" {
		t.Errorf("the commit: %q", got)
	}
	if s.git(t, "rev-parse", "v10.0.0-beta.1^{commit}") != s.git(t, "rev-parse", "HEAD") {
		t.Error("v10.0.0-beta.1 is not at HEAD")
	}
}

// --build-only: HEAD as any X.Y.Z-PRE, with a dirty tree and the
// placeholder key; no signing, no repository image.
func TestReleaseBuildOnly(t *testing.T) {
	s := newSandbox(t)
	copyFile(t, "deploy/apt/zfs-tierd.asc", filepath.Join(s.repo, "deploy/apt/zfs-tierd.asc"), 0o644)
	out, err := s.run(t, nil, "--build-only", "--out", filepath.Join(s.dir, "o"), "0.0.0-test")
	if err != nil {
		t.Fatalf("--build-only: %v\n%s", err, out)
	}
	for _, w := range []string{"release v0.0.0-test (--build-only, not signed)", "tree       1 uncommitted changes: not in the build",
		"/o/v0.0.0-test (not signed, HEAD "} {
		if !strings.Contains(out, w) {
			t.Errorf("output lacks %q:\n%s", w, out)
		}
	}
	there(t, filepath.Join(s.dir, "o/v0.0.0-test/zfs-tierd_0.0.0-test_arm64.deb"))
	if log := s.dockerLog(t); strings.Contains(log, "repotools") || strings.Contains(log, " run ") {
		t.Errorf("--build-only used the repository image:\n%s", log)
	}
	out, err = s.run(t, nil, "--build-only", "0.0.0-te-st")
	mustFail(t, out, err, "0.0.0-te-st is no version")
}

// A file in the sign folder that release.sh did not write stops it.
func TestReleaseStrayFile(t *testing.T) {
	s := newSandbox(t)
	r := s.start(t, nil, "--yes", "--sig-wait", "60", "10.0.0-rc.1")
	r.waitFor(t, "waiting for SHA256SUMS.asc")
	write(t, filepath.Join(s.repo, "dist/.sign-v10.0.0-rc.1/evil;rm"), "x", 0o644)
	err := r.wait(t)
	mustFail(t, r.out.String(), err, "dist/.sign-v10.0.0-rc.1 holds a name release.sh did not write: evil?rm",
		"something on this machine writes there")
}

// An older release whose SHA256SUMS.asc is another key's stops the
// repository before anything is signed.
func TestReleaseOldReleaseBadSig(t *testing.T) {
	s := newSandbox(t)
	s.oldRelease(t, "9.9.7", otherFpr)
	out, err := s.run(t, nil, "--yes", "--sig-wait", "5", "9.9.9")
	mustFail(t, out, err, "v9.9.7: SHA256SUMS.asc: not a good signature of SHA256SUMS by the repository key "+testFpr,
		"the repository was not built")
	if strings.Contains(out, "waiting for") {
		t.Error("it asked for signatures")
	}
	gone(t, filepath.Join(s.repo, "dist/.repo-v9.9.9"))
}

// No good signature in time: it stops, says how to go on, cleans up.
func TestReleaseSigTimeout(t *testing.T) {
	s := newSandbox(t)
	out, err := s.run(t, nil, "--yes", "--sig-wait", "2", "10.0.0-rc.1")
	mustFail(t, out, err, "no good SHA256SUMS.asc InRelease Release.gpg in dist/.sign-v10.0.0-rc.1 after 2 s",
		"sign and run tools/release.sh 10.0.0-rc.1 again")
	gone(t, filepath.Join(s.repo, "dist/.sign-v10.0.0-rc.1"))
	gone(t, filepath.Join(s.repo, "dist/.repo-v10.0.0-rc.1"))
}

// Ctrl+C (INT), TERM and HUP while it waits end it; the image and the
// work folders go.
func TestReleaseSignal(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP} {
		t.Run(sig.String(), func(t *testing.T) {
			s := newSandbox(t)
			r := s.start(t, nil, "--yes", "9.9.9")
			r.waitFor(t, "waiting for SHA256SUMS.asc")
			time.Sleep(300 * time.Millisecond)
			if err := r.cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			if err := r.wait(t); err == nil {
				t.Fatal("release.sh went through")
			}
			if !strings.Contains(s.dockerLog(t), "image rm -f zfs-tierd-release-tools") {
				t.Error("no docker image rm on exit")
			}
			gone(t, filepath.Join(s.repo, "dist/.sign-v9.9.9"))
			gone(t, filepath.Join(s.repo, "dist/.repo-v9.9.9"))
		})
	}
}

// --test builds the stage test of HEAD, nothing else.
func TestReleaseTestTarget(t *testing.T) {
	s := newSandbox(t)
	out, err := s.run(t, nil, "--test")
	if err != nil || !strings.Contains(out, "the tests passed") || !strings.Contains(s.dockerLog(t), "--target test --output type=cacheonly -") {
		t.Fatalf("--test: %v\n%s\n%s", err, out, s.dockerLog(t))
	}
	s.untouched(t)
}

// Without VERSION: HEAD's tag, else the next versions after the newest
// release are suggested; without a terminal that is an error naming the
// command.
func TestReleaseSuggest(t *testing.T) {
	for _, c := range []struct{ name, tag, want string }{
		{"none", "", "none at HEAD (%s); newest none; would suggest v0.1.0 v1.0.0"},
		{"final", "1.2.3", "none at HEAD (%s); newest v1.2.3; would suggest v1.2.4 v1.3.0 v2.0.0"},
		{"alpha", "1.3.0-alpha.1", "none at HEAD (%s); newest v1.3.0-alpha.1; would suggest v1.3.0-alpha.2 v1.3.0-beta.1 v1.3.0-rc.1 v1.3.0"},
		{"beta", "1.3.0-beta.2", "none at HEAD (%s); newest v1.3.0-beta.2; would suggest v1.3.0-beta.3 v1.3.0-rc.1 v1.3.0"},
		{"rc", "1.3.0-rc.9", "none at HEAD (%s); newest v1.3.0-rc.9; would suggest v1.3.0-rc.10 v1.3.0"},
		// The newest: beta.10 after beta.9, rc after beta, the final after its rc.
		{"beta.10", "1.3.0-beta.9 1.3.0-beta.10", "none at HEAD (%s); newest v1.3.0-beta.10; would suggest v1.3.0-beta.11 v1.3.0-rc.1 v1.3.0"},
		{"rc after beta", "1.3.0-beta.5 1.3.0-rc.1 1.3.0-alpha.7", "none at HEAD (%s); newest v1.3.0-rc.1; would suggest v1.3.0-rc.2 v1.3.0"},
		{"final after rc", "1.3.0-rc.2 1.3.0", "none at HEAD (%s); newest v1.3.0; would suggest v1.3.1 v1.4.0 v2.0.0"},
		{"old form ignored", "1.3.0-rc9", "none at HEAD (%s); newest v1.2.2; would suggest v1.2.3 v1.3.0 v2.0.0"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newSandbox(t)
			if c.tag != "" {
				s.tagOld(t, "1.2.2")
				for _, tag := range strings.Fields(c.tag) {
					s.tagOld(t, tag)
				}
				s.commit(t)
			}
			head := strings.TrimSpace(s.git(t, "rev-parse", "--short", "HEAD"))
			out, err := s.run(t, nil, "--dry-run")
			if want := "  tag        " + strings.Replace(c.want, "%s", head, 1) + "\n"; err != nil || !strings.Contains(out, want) ||
				!strings.Contains(out, "release (no version yet)\n") {
				t.Errorf("--dry-run: %v, want %q:\n%s", err, want, out)
			}
			first := strings.Fields(c.want[strings.Index(c.want, "suggest ")+8:])[0][1:]
			out, err = s.run(t, nil, "--yes")
			mustFail(t, out, err, "error: HEAD has no tag and there is no terminal to pick one\n  name it: tools/release.sh "+first+"\n")
		})
	}
	s := newSandbox(t)
	write(t, filepath.Join(s.repo, "CHANGELOG.md"), "# Changelog\n\n## Unreleased\n\n## 1.2.3 - 2026-12-16\n\n- x\n", 0o644)
	write(t, filepath.Join(s.repo, "RELEASE-NOTES.md"), "# Release notes\n\n## Unreleased\n\n## 1.2.3 - 2026-12-16\n\nx\n", 0o644)
	s.git(t, "commit", "-q", "-am", "1.2.3")
	s.git(t, "tag", "-a", "v1.2.3", "-m", "x")
	if out, err := s.run(t, nil, "--dry-run"); err != nil || !strings.Contains(out, "release v1.2.3\n  tag        v1.2.3 exists at HEAD") ||
		!strings.Contains(out, "notes      RELEASE-NOTES.md and CHANGELOG.md ## 1.2.3\n") {
		t.Errorf("HEAD's tag: %v\n%s", err, out)
	}
}

// On a terminal the suggestions are a numbered pick.
func TestReleasePick(t *testing.T) {
	s := newSandbox(t)
	linkTools(t, s.bin, "script")
	s.tagOld(t, "1.2.3")
	s.commit(t)
	cmd := exec.Command("script", "-qec", filepath.Join(s.repo, "tools/release.sh"), "/dev/null")
	cmd.Dir = s.repo
	cmd.Env = s.env(nil)
	cmd.Stdin = strings.NewReader("2\nn\n")
	b, err := cmd.CombinedOutput()
	out := string(b)
	mustFail(t, out, err, "HEAD (", ") has no tag; the newest release is v1.2.3. Release as:\r\n  1) v1.2.4\r\n  2) v1.3.0\r\n  3) v2.0.0\r\n",
		"number or version [1]: ", "release v1.3.0\r\n  tag        v1.3.0: new, made at HEAD after \"go on\"", "go on? [y/N] ", "stopped: nothing done")
	if tags := s.git(t, "tag", "-l"); tags != "v1.2.3\n" {
		t.Errorf("tags: %q", tags)
	}
	cmd = exec.Command("script", "-qec", filepath.Join(s.repo, "tools/release.sh"), "/dev/null")
	cmd.Dir = s.repo
	cmd.Env = s.env(nil)
	cmd.Stdin = strings.NewReader("0\n")
	b, err = cmd.CombinedOutput()
	mustFail(t, string(b), err, "error: no such choice: 0\r\n  a number from 1 to 3, or a version")
	// No release yet: a pre-release typed at the prompt.
	s = newSandbox(t)
	linkTools(t, s.bin, "script")
	cmd = exec.Command("script", "-qec", filepath.Join(s.repo, "tools/release.sh"), "/dev/null")
	cmd.Dir = s.repo
	cmd.Env = s.env(nil)
	cmd.Stdin = strings.NewReader("0.1.0-beta.1\nn\n")
	b, err = cmd.CombinedOutput()
	mustFail(t, string(b), err, "the newest release is none. Release as:\r\n  1) v0.1.0\r\n  2) v1.0.0\r\n",
		"release v0.1.0-beta.1\r\n  tag        v0.1.0-beta.1: new, made at HEAD after \"go on\"", "stopped: nothing done")
	cmd = exec.Command("script", "-qec", filepath.Join(s.repo, "tools/release.sh"), "/dev/null")
	cmd.Dir = s.repo
	cmd.Env = s.env(nil)
	cmd.Stdin = strings.NewReader("0.1.0-beta1\n")
	b, err = cmd.CombinedOutput()
	mustFail(t, string(b), err, "error: 0.1.0-beta1 is no release version")
	if tags := s.git(t, "tag", "-l"); tags != "" {
		t.Errorf("tags: %q", tags)
	}
}

// GitHub's latest release counts for the suggestions and "newer than";
// a release needs its tag here (the apt repository takes the older
// releases by their tags). A pre-release can be the latest.
func TestReleaseGitHubLatest(t *testing.T) {
	s := newSandbox(t)
	s.tagOld(t, "9.9.8")
	s.commit(t)
	write(t, filepath.Join(s.gh, "latest"), "v10.0.0", 0o644)
	note := "note: GitHub's latest release v10.0.0 has no tag here (git fetch --tags github); counted for the suggestions\n"
	out, err := s.run(t, nil, "--dry-run")
	if err != nil || !strings.Contains(out, note) || !strings.Contains(out, "newest v10.0.0; would suggest v10.0.1 v10.1.0 v11.0.0") {
		t.Errorf("--dry-run: %v\n%s", err, out)
	}
	if !strings.Contains(s.dockerLog(t), "curl -fsS --connect-timeout 5 --max-time 10 -o /dev/null -w %{redirect_url} https://github.com/wubbl0rz/zfs-tierd/releases/latest\n") {
		t.Errorf("curl not asked:\n%s", s.dockerLog(t))
	}
	out, err = s.run(t, nil, "--dry-run", "9.9.9")
	mustFail(t, out, err, note, "error: v9.9.9 is not newer than v10.0.0\n  pick a version after v10.0.0 (e.g. 10.0.1)")
	out, err = s.run(t, nil, "--dry-run", "10.0.1")
	mustFail(t, out, err, "error: GitHub's latest release v10.0.0 has no tag here: the apt repository would lack it\n  git fetch --tags github\n")
	// A pre-release's repository takes the older releases too.
	out, err = s.run(t, nil, "--dry-run", "10.0.1-rc.1")
	mustFail(t, out, err, note, "error: GitHub's latest release v10.0.0 has no tag here: the apt repository would lack it\n")
	s.tagOld(t, "10.0.0")
	if out, err := s.run(t, nil, "--dry-run", "10.0.1"); err != nil || strings.Contains(out, "note:") {
		t.Errorf("the tag here: %v\n%s", err, out)
	}
	write(t, filepath.Join(s.gh, "latest"), "v10.1.0-beta.2", 0o644)
	if out, err := s.run(t, nil, "--dry-run"); err != nil ||
		!strings.Contains(out, "newest v10.1.0-beta.2; would suggest v10.1.0-beta.3 v10.1.0-rc.1 v10.1.0") {
		t.Errorf("a pre-release as GitHub's latest: %v\n%s", err, out)
	}
}

// A new release, a pre-release too, needs entries under Unreleased and
// a branch; a section made by hand is taken as it is, without a commit.
func TestReleaseChangelog(t *testing.T) {
	s := newSandbox(t)
	s.git(t, "checkout", "-q", "--detach")
	out, err := s.run(t, nil, "--dry-run", "9.9.9")
	mustFail(t, out, err, "error: HEAD is detached: the commit \"CHANGELOG: 9.9.9\" would be on no branch\n  git switch BRANCH, then run it again")
	out, err = s.run(t, nil, "--dry-run", "9.9.9-rc.1")
	mustFail(t, out, err, "error: HEAD is detached: the commit \"CHANGELOG: 9.9.9-rc.1\" would be on no branch")
	s.git(t, "checkout", "-q", "main")
	write(t, filepath.Join(s.repo, "CHANGELOG.md"), "# Changelog\n\n## Unreleased\n\n## 9.9.9 - 2026-12-16\n\n- by hand\n", 0o644)
	// The release notes need their section by hand too.
	s.git(t, "commit", "-q", "-am", "by hand")
	out, err = s.run(t, nil, "--dry-run", "9.9.9")
	mustFail(t, out, err, "error: RELEASE-NOTES.md has no section \"## 9.9.9\"\n  add \"## 9.9.9 - YYYY-MM-DD\" with the notes, commit")
	write(t, filepath.Join(s.repo, "RELEASE-NOTES.md"), "# Release notes\n\n## Unreleased\n\n## 9.9.9 - 2026-12-16\n\nBy hand.\n", 0o644)
	s.git(t, "commit", "-q", "-am", "notes by hand")
	r := s.start(t, nil, "--yes", "--sig-wait", "60", "9.9.9")
	r.waitFor(t, "waiting for SHA256SUMS.asc")
	out = r.out.String()
	if !strings.Contains(out, "notes      RELEASE-NOTES.md and CHANGELOG.md ## 9.9.9\n") || strings.Contains(out, "is \"## 9.9.9") {
		t.Errorf("the section by hand:\n%s", out)
	}
	if n := strings.TrimSpace(s.git(t, "rev-list", "--count", "HEAD")); n != "3" {
		t.Errorf("%s commits, want 3", n)
	}
	there(t, filepath.Join(s.repo, "dist/v9.9.9/NOTES.md"))
}

// A failure after the commit and the tag says how to undo them; the
// commands given do.
func TestReleaseUndo(t *testing.T) {
	s := newSandbox(t)
	before := s.git(t, "rev-parse", "HEAD")
	out, err := s.run(t, []string{"FAKE_BUILD=fail"}, "--yes", "9.9.9")
	mustFail(t, out, err, "tagged v9.9.9 at HEAD", "error: the build failed (above)",
		"undo what release.sh did here: git tag -d v9.9.9; git reset --keep HEAD^\n",
		"or go on with v9.9.9: run tools/release.sh again\n")
	// Run again: HEAD's tag, its section.
	if out, err := s.run(t, nil, "--dry-run"); err != nil || !strings.Contains(out, "release v9.9.9\n  tag        v9.9.9 exists at HEAD") ||
		!strings.Contains(out, "notes      RELEASE-NOTES.md and CHANGELOG.md ## 9.9.9\n") {
		t.Errorf("again: %v\n%s", err, out)
	}
	s.git(t, "tag", "-d", "v9.9.9")
	s.git(t, "reset", "--keep", "HEAD^")
	if s.git(t, "rev-parse", "HEAD") != before || s.git(t, "status", "--porcelain") != "" || s.git(t, "tag", "-l") != "" {
		t.Error("the undo did not undo")
	}
	if got := string(read(t, filepath.Join(s.repo, "CHANGELOG.md"))); got != sandboxChangelog {
		t.Errorf("CHANGELOG.md:\n%s", got)
	}
	// A pre-release commits and tags like a final.
	out, err = s.run(t, []string{"FAKE_BUILD=fail"}, "--yes", "9.9.9-rc.1")
	mustFail(t, out, err, "undo what release.sh did here: git tag -d v9.9.9-rc.1; git reset --keep HEAD^\n")
}

// The ssh name in the commands for the maintainer's machine is
// <host name>.vmchamp unless ZFS_TIERD_RELEASE_VIA says otherwise.
func TestReleaseViaDefault(t *testing.T) {
	s := newSandbox(t)
	r := s.start(t, []string{"ZFS_TIERD_RELEASE_VIA="}, "--yes", "--sig-wait", "60", "10.0.0-rc.1")
	r.waitFor(t, "waiting for SHA256SUMS.asc")
	if out := r.out.String(); !strings.Contains(out, "(gpg asks its password; scp from and to devvm.vmchamp, ZFS_TIERD_RELEASE_VIA)") ||
		!strings.Contains(out, "      scp -- 'devvm.vmchamp:"+s.repo+"/dist/.sign-v10.0.0-rc.1/SHA256SUMS' 'devvm.vmchamp:"+s.repo+"/dist/.sign-v10.0.0-rc.1/Release' .\n") {
		t.Errorf("the ssh name:\n%s", out)
	}
}

func sha256hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// tarNames: the sorted names in a .tar.gz, one line.
func tarNames(t *testing.T, path string) string {
	t.Helper()
	files, _ := readTarGz(t, path)
	names := make([]string, 0, len(files))
	for _, f := range files {
		names = append(names, f.name)
	}
	return strings.Join(names, " ")
}
