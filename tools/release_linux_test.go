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

type sandbox struct {
	dir, repo, bin, log, gh string
}

// newSandbox: a repo with the release tools, a key whose fingerprint
// guide/install.md shows, a CHANGELOG.md with the section 9.9.9, and a
// bin folder of real tools and fakes.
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
	install := strings.Replace(string(read(t, "../guide/install.md")), "FINGERPRINT-TO-BE-FILLED-IN", testFpr, 1)
	if !strings.Contains(install, testFpr) {
		t.Fatal("guide/install.md has no FINGERPRINT-TO-BE-FILLED-IN")
	}
	write(t, filepath.Join(r, "guide/install.md"), install, 0o644)
	write(t, filepath.Join(r, "CHANGELOG.md"), "# Changelog\n\n## Unreleased\n\n- next\n\n## 9.9.9 - 2026-12-16\n\n- the notes of 9.9.9\n- more\n\n## 9.9.8\n\n- old\n", 0o644)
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
	if strings.Contains(s.dockerLog(t), "--target out") {
		t.Error("the release was built")
	}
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
		!strings.Contains(out, "notes      CHANGELOG.md ## 9.9.9") || !strings.Contains(out, "checks     gofmt, go vet") {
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

// The preflight says every problem at once and builds nothing: the
// placeholder key, no changelog section, a dirty tree, another Go, the
// stage check.
func TestReleasePreflightAll(t *testing.T) {
	s := newSandbox(t)
	copyFile(t, "deploy/apt/zfs-tierd.asc", filepath.Join(s.repo, "deploy/apt/zfs-tierd.asc"), 0o644)
	write(t, filepath.Join(s.repo, "CHANGELOG.md"), "# Changelog\n\n## Unreleased\n\n- next\n", 0o644)
	df := filepath.Join(s.repo, "tools/release/Dockerfile")
	write(t, df, strings.Replace(string(read(t, df)), "\nARG GO_VERSION=", "\nARG GO_VERSION=1.0.", 1), 0o644)
	s.git(t, "commit", "-q", "-am", "broken")
	write(t, filepath.Join(s.repo, "untracked"), "x", 0o644)
	out, err := s.run(t, []string{"FAKE_CHECK=fail"}, "--yes", "9.9.9")
	mustFail(t, out, err,
		"error: CHANGELOG.md has no section \"## 9.9.9\" with entries",
		"error: the tree has 1 changed or untracked files",
		"tools/release/Dockerfile has GO_VERSION=1.0.",
		"error: the checks in the build container failed", "gofmt -l: cmd/zfs-tierd/x.go",
		"error: deploy/apt/zfs-tierd.asc holds no public key, or more than one (the placeholder?)")
	s.untouched(t)
	if strings.Contains(out, "waiting for") {
		t.Error("it waited for signatures")
	}
}

// The version: X.Y.Z or X.Y.Z-rcN, newer than every tag; a tag that
// exists must be at HEAD.
func TestReleaseVersion(t *testing.T) {
	s := newSandbox(t)
	for _, v := range []string{"1.2", "9.9.9-beta1", "09.1.1"} {
		out, err := s.run(t, nil, "--dry-run", v)
		mustFail(t, out, err, "error: "+v+" is no release version", "a release is X.Y.Z, a pre-release X.Y.Z-rcN")
	}
	s.tagOld(t, "9.9.9")
	write(t, filepath.Join(s.repo, "x"), "x", 0o644)
	s.git(t, "add", "x")
	s.git(t, "commit", "-q", "-m", "x")
	out, err := s.run(t, nil, "--dry-run", "9.9.9")
	mustFail(t, out, err, "error: tag v9.9.9 exists, at ")
	out, err = s.run(t, nil, "--dry-run", "9.9.8")
	mustFail(t, out, err, "error: v9.9.8 is not newer than v9.9.9")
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

// A final release, the whole run: the build, the older releases (one
// on GitHub, one tag never released), the repository, the block for
// the maintainer's machine, a signature by another key moved aside, the
// good ones taken, the repository packed and checked, the commands to
// publish. Nothing tagged or pushed.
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
	head := strings.TrimSpace(s.git(t, "rev-parse", "HEAD"))
	for _, w := range []string{
		"SHA256SUMS.asc: signed by the repository key " + testFpr,
		"the site checked into", "versions 9.9.9 9.9.7",
		"release v9.9.9 in dist/v9.9.9",
		"    git tag -a v9.9.9 -m 'zfs-tierd 9.9.9' " + head + "\n    git push 'github' 'main' v9.9.9\n",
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
		"- the notes of 9.9.9\n- more\n\n---\n\nAll changes: [CHANGELOG.md](https://github.com/wubbl0rz/zfs-tierd/blob/v9.9.9/CHANGELOG.md)\n"; got != want {
		t.Errorf("NOTES.md:\n%s\nwant:\n%s", got, want)
	}
	if got := string(read(t, filepath.Join(rel, "SHA256SUMS.asc"))); got != fakeSig(testFpr, "10", read(t, filepath.Join(rel, "SHA256SUMS"))) {
		t.Errorf("SHA256SUMS.asc: %q", got)
	}
	names := tarNames(t, filepath.Join(rel, "zfs-tierd-repo-v9.9.9.tar.gz"))
	if want := "InRelease Packages Packages.gz Release Release.gpg index.html zfs-tierd.asc zfs-tierd.gpg " +
		"zfs-tierd_9.9.7_amd64.deb zfs-tierd_9.9.7_arm64.deb zfs-tierd_9.9.9_amd64.deb zfs-tierd_9.9.9_arm64.deb"; names != want {
		t.Errorf("the repository tarball: %s\nwant: %s", names, want)
	}
	for _, p := range []string{"dist/.sign-v9.9.9", "dist/.repo-v9.9.9", "dist/.good-v9.9.9"} {
		gone(t, filepath.Join(s.repo, p))
	}
	if tags := s.git(t, "tag", "-l"); tags != "v9.9.7\nv9.9.8\n" {
		t.Errorf("tags: %q", tags)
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

// A pre-release: SHA256SUMS signed alone, no repository, --prerelease;
// its notes may come from a non-empty Unreleased.
func TestReleasePrerelease(t *testing.T) {
	s := newSandbox(t)
	r := s.start(t, nil, "--yes", "--sig-wait", "60", "10.0.0-rc1")
	r.waitFor(t, "waiting for SHA256SUMS.asc in dist/.sign-v10.0.0-rc1")
	out := r.out.String()
	if strings.Contains(out, "InRelease") || strings.Contains(out, "/Release") || strings.Contains(out, "--prepare") {
		t.Errorf("a repository for a pre-release:\n%s", out)
	}
	s.sign(t, "v10.0.0-rc1", testFpr)
	if err := r.wait(t); err != nil {
		t.Fatalf("release.sh: %v\n%s", err, r.out)
	}
	out = r.out.String()
	t.Log(out)
	for _, w := range []string{
		"repo       none: a pre-release is not in the apt repository",
		"notes      CHANGELOG.md ## Unreleased",
		"gh release create v10.0.0-rc1 --repo wubbl0rz/zfs-tierd --verify-tag --prerelease \\\n",
		"        SHA256SUMS.asc\n    )\n",
	} {
		if !strings.Contains(out, w) {
			t.Errorf("output lacks %q", w)
		}
	}
	gone(t, filepath.Join(s.repo, "dist/v10.0.0-rc1/zfs-tierd-repo-v10.0.0-rc1.tar.gz"))
	if strings.Contains(out, "Pages workflow") {
		t.Error("the Pages line for a pre-release")
	}
	if string(read(t, filepath.Join(s.repo, "dist/v10.0.0-rc1/NOTES.md")))[:7] != "- next\n" {
		t.Error("NOTES.md is not Unreleased")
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
	r := s.start(t, nil, "--yes", "--sig-wait", "60", "10.0.0-rc1")
	r.waitFor(t, "waiting for SHA256SUMS.asc")
	write(t, filepath.Join(s.repo, "dist/.sign-v10.0.0-rc1/evil;rm"), "x", 0o644)
	err := r.wait(t)
	mustFail(t, r.out.String(), err, "dist/.sign-v10.0.0-rc1 holds a name release.sh did not write: evil?rm",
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
	out, err := s.run(t, nil, "--yes", "--sig-wait", "2", "10.0.0-rc1")
	mustFail(t, out, err, "no good SHA256SUMS.asc in dist/.sign-v10.0.0-rc1 after 2 s",
		"sign and run tools/release.sh 10.0.0-rc1 again")
	gone(t, filepath.Join(s.repo, "dist/.sign-v10.0.0-rc1"))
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
