package tools

// Tests of tools/repo.sh and tools/pages-check.sh: a repository of two
// releases built as release.sh builds it (--prepare, the signatures,
// --finish, which runs pages-check.sh itself), then pages-check.sh on
// it and on tampered copies. gpg is the fake of helpers_linux_test.go.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

type repoBox struct {
	dir, tools, bin string
	nv              string // the new release's version
}

// newRepoBox: the repo tools with the fake key, the releases 1.0.0
// (older, signed, in old/) and 1.1.0 (new, in new/).
func newRepoBox(t *testing.T) *repoBox {
	return newRepoBoxV(t, "1.1.0")
}

// newRepoBoxV: newRepoBox with the new release nv.
func newRepoBoxV(t *testing.T, nv string) *repoBox {
	t.Helper()
	d := t.TempDir()
	b := &repoBox{dir: d, tools: filepath.Join(d, "src"), bin: filepath.Join(d, "bin"), nv: nv}
	linkTools(t, b.bin, realTools...)
	installFakeGpg(t, b.bin)
	for _, f := range []string{"tools/repo.sh", "tools/pages-check.sh"} {
		copyFile(t, f, filepath.Join(b.tools, f), 0o755)
	}
	for _, f := range []string{"tools/repo-site.sh", "tools/nfpm.yaml"} {
		copyFile(t, f, filepath.Join(b.tools, f), 0o644)
	}
	write(t, filepath.Join(b.tools, "deploy/apt/zfs-tierd.asc"), fakePubKey(testFpr), 0o644)
	write(t, filepath.Join(b.tools, "guide/install.md"), "fingerprint "+testFpr+"\n", 0o644)
	write(t, filepath.Join(d, "mkdebs"), mkDebs, 0o755)
	b.mkdebs(t, "1.0.0", filepath.Join(d, "old/v1.0.0"))
	b.signSums(t, filepath.Join(d, "old/v1.0.0"))
	b.mkdebs(t, nv, filepath.Join(d, "new"))
	return b
}

// oldRelease: the signed release v in old/.
func (b *repoBox) oldRelease(t *testing.T, v string) {
	t.Helper()
	d := filepath.Join(b.dir, "old/v"+v)
	b.mkdebs(t, v, d)
	b.signSums(t, d)
}

func (b *repoBox) env() []string {
	return []string{"PATH=" + b.bin, "HOME=" + b.dir, "LC_ALL=C", "TMPDIR=" + b.dir, "SOURCE_DATE_EPOCH=1797424999"}
}

func (b *repoBox) mkdebs(t *testing.T, version, dir string) {
	t.Helper()
	cmd := exec.Command(filepath.Join(b.dir, "mkdebs"), version, dir)
	cmd.Env = b.env()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("mkdebs: %v\n%s", err, out)
	}
}

func (b *repoBox) signSums(t *testing.T, dir string) {
	t.Helper()
	write(t, filepath.Join(dir, "SHA256SUMS.asc"), fakeSig(testFpr, "10", read(t, filepath.Join(dir, "SHA256SUMS"))), 0o644)
}

func (b *repoBox) run(t *testing.T, script string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(filepath.Join(b.tools, "tools", script), args...)
	cmd.Dir = b.dir
	cmd.Env = b.env()
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// build: --prepare, the signatures, --finish; the tarball's path.
func (b *repoBox) build(t *testing.T) string {
	t.Helper()
	w := filepath.Join(b.dir, "work")
	if out, err := b.run(t, "repo.sh", "--prepare", b.nv, filepath.Join(b.dir, "new"), filepath.Join(b.dir, "old"), w); err != nil {
		t.Fatalf("--prepare: %v\n%s", err, out)
	}
	b.signSums(t, filepath.Join(b.dir, "new"))
	rel := read(t, filepath.Join(w, "site/deb/Release"))
	write(t, filepath.Join(w, "sign/InRelease"), fakeClear(testFpr, "10", rel), 0o644)
	write(t, filepath.Join(w, "sign/Release.gpg"), fakeSig(testFpr, "8", rel), 0o644)
	out, err := b.run(t, "repo.sh", "--finish", b.nv, filepath.Join(b.dir, "new"), filepath.Join(b.dir, "old"), w)
	if err != nil {
		t.Fatalf("--finish: %v\n%s", err, out)
	}
	if !strings.Contains(out, "the site checked into") {
		t.Errorf("--finish did not run pages-check.sh:\n%s", out)
	}
	return filepath.Join(b.dir, "new/zfs-tierd-repo-v"+b.nv+".tar.gz")
}

// releases: a RELEASES folder for pages-check.sh with tarball tb.
func (b *repoBox) releases(t *testing.T, tb []byte) string {
	t.Helper()
	r, err := os.MkdirTemp(b.dir, "releases")
	if err != nil {
		t.Fatal(err)
	}
	olds, _ := filepath.Glob(filepath.Join(b.dir, "old/v*"))
	for _, src := range append(olds, filepath.Join(b.dir, "new")) {
		v := filepath.Base(src)
		if v == "new" {
			v = "v" + b.nv
		}
		for _, f := range []string{"SHA256SUMS", "SHA256SUMS.asc"} {
			write(t, filepath.Join(r, v, f), string(read(t, filepath.Join(src, f))), 0o644)
		}
	}
	write(t, filepath.Join(r, "v"+b.nv, "zfs-tierd-repo-v"+b.nv+".tar.gz"), string(tb), 0o644)
	return r
}

func (b *repoBox) check(t *testing.T, tb []byte, tag string) (string, error) {
	t.Helper()
	r := b.releases(t, tb)
	return b.run(t, "pages-check.sh", tag, r, filepath.Join(r, "site"))
}

type tarFile struct {
	name string
	flag byte
	body []byte
	link string
}

func readTarGz(t *testing.T, path string) ([]tarFile, []byte) {
	t.Helper()
	raw := read(t, path)
	z, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(z)
	var fs []tarFile
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(tr)
		fs = append(fs, tarFile{name: h.Name, flag: h.Typeflag, body: body, link: h.Linkname})
	}
	sort.Slice(fs, func(i, j int) bool { return fs[i].name < fs[j].name })
	return fs, raw
}

func packTarGz(t *testing.T, fs []tarFile) []byte {
	t.Helper()
	var buf bytes.Buffer
	z := gzip.NewWriter(&buf)
	tw := tar.NewWriter(z)
	for _, f := range fs {
		h := &tar.Header{Name: f.name, Typeflag: f.flag, Mode: 0o644, Size: int64(len(f.body)), Linkname: f.link, Format: tar.FormatGNU}
		if f.flag != tar.TypeReg {
			h.Size = 0
			h.Mode = 0o755
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if f.flag == tar.TypeReg {
			if _, err := tw.Write(f.body); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// tamper: the tarball's files with f applied, packed again.
func tamper(t *testing.T, fs []tarFile, f func([]tarFile) []tarFile) []byte {
	t.Helper()
	c := make([]tarFile, len(fs))
	copy(c, fs)
	return packTarGz(t, f(c))
}

func set(fs []tarFile, name string, body []byte) []tarFile {
	for i := range fs {
		if fs[i].name == name {
			fs[i].body = body
			return fs
		}
	}
	return append(fs, tarFile{name: name, flag: tar.TypeReg, body: body})
}

func get(fs []tarFile, name string) []byte {
	for _, f := range fs {
		if f.name == name {
			return f.body
		}
	}
	return nil
}

func drop(fs []tarFile, name string) []tarFile {
	var out []tarFile
	for _, f := range fs {
		if f.name != name {
			out = append(out, f)
		}
	}
	return out
}

// The repository as built passes; the tarball is the same bytes when
// built again from the same files.
func TestRepoGood(t *testing.T) {
	b := newRepoBox(t)
	tbPath := b.build(t)
	fs, raw := readTarGz(t, tbPath)
	var names []string
	for _, f := range fs {
		if f.flag != tar.TypeReg {
			t.Errorf("not a plain file: %s", f.name)
		}
		names = append(names, f.name)
	}
	if got, want := strings.Join(names, " "), "deb/InRelease deb/Packages deb/Packages.gz deb/Release deb/Release.gpg "+
		"deb/zfs-tierd_1.0.0_amd64.deb deb/zfs-tierd_1.0.0_arm64.deb deb/zfs-tierd_1.1.0_amd64.deb deb/zfs-tierd_1.1.0_arm64.deb "+
		"zfs-tierd.asc zfs-tierd.gpg"; got != want {
		t.Errorf("files: %s\nwant: %s", got, want)
	}
	if out, err := b.check(t, raw, "v1.1.0"); err != nil || !strings.Contains(out, "versions 1.1.0 1.0.0") {
		t.Fatalf("pages-check.sh: %v\n%s", err, out)
	}
	// --finish again on the same site: the same tarball.
	w := filepath.Join(b.dir, "work")
	out, err := b.run(t, "repo.sh", "--finish", "1.1.0", filepath.Join(b.dir, "new"), filepath.Join(b.dir, "old"), w)
	if err != nil {
		t.Fatalf("--finish again: %v\n%s", err, out)
	}
	if !bytes.Equal(read(t, tbPath), raw) {
		t.Error("the tarball is not the same bytes the second time")
	}
}

// Every file must be vouched for: each tampered tarball fails.
func TestPagesCheckRefuses(t *testing.T) {
	b := newRepoBox(t)
	fs, _ := readTarGz(t, b.build(t))
	rel := get(fs, "deb/Release")
	for _, c := range []struct {
		name string
		f    func([]tarFile) []tarFile
		want string
	}{
		{"extra file", func(c []tarFile) []tarFile { return set(c, "evil.html", []byte("x")) }, "a file no rule covers: evil.html"},
		{"symlink", func(c []tarFile) []tarFile {
			return append(c, tarFile{name: "link", flag: tar.TypeSymlink, link: "/etc/passwd"})
		}, "not a plain file"},
		{"folder", func(c []tarFile) []tarFile { return append(c, tarFile{name: "sub/", flag: tar.TypeDir}) }, "not a plain file"},
		{"unsafe name", func(c []tarFile) []tarFile { return set(c, "../x", []byte("x")) }, "unsafe name"},
		{"InRelease by another key", func(c []tarFile) []tarFile { return set(c, "deb/InRelease", []byte(fakeClear(otherFpr, "10", rel))) },
			"InRelease: not a good signature of Release by the repository key " + testFpr},
		{"InRelease of another text", func(c []tarFile) []tarFile {
			return set(c, "deb/InRelease", []byte(fakeClear(testFpr, "10", append([]byte("Old: 1\n"), rel...))))
		}, "InRelease: its text is not this Release"},
		{"Release.gpg over SHA-1", func(c []tarFile) []tarFile { return set(c, "deb/Release.gpg", []byte(fakeSig(testFpr, "2", rel))) },
			"Release.gpg: not signed over SHA-256 or stronger"},
		{"a .deb changed", func(c []tarFile) []tarFile {
			return set(c, "deb/zfs-tierd_1.0.0_amd64.deb", get(c, "deb/zfs-tierd_1.1.0_amd64.deb"))
		}, "zfs-tierd_1.0.0_amd64.deb does not match v1.0.0's SHA256SUMS"},
		{"a .deb missing", func(c []tarFile) []tarFile { return drop(c, "deb/zfs-tierd_1.0.0_arm64.deb") }, "no deb/zfs-tierd_1.0.0_arm64.deb"},
		{"an index.html", func(c []tarFile) []tarFile { return set(c, "index.html", []byte("x")) }, "a file no rule covers: index.html"},
		{"a key in deb/", func(c []tarFile) []tarFile { return set(c, "deb/zfs-tierd.asc", get(c, "zfs-tierd.asc")) },
			"a file no rule covers: deb/zfs-tierd.asc"},
		{"Packages at the top", func(c []tarFile) []tarFile { return set(c, "Packages", get(c, "deb/Packages")) },
			"a file no rule covers: Packages"},
		{"deeper folder", func(c []tarFile) []tarFile { return set(c, "deb/x/y", []byte("x")) }, "unsafe name: deb/x/y"},
		{"zfs-tierd.asc changed", func(c []tarFile) []tarFile { return set(c, "zfs-tierd.asc", []byte(fakePubKey(otherFpr))) },
			"zfs-tierd.asc is not deploy/apt/zfs-tierd.asc"},
		{"zfs-tierd.gpg changed", func(c []tarFile) []tarFile { return set(c, "zfs-tierd.gpg", []byte("FAKERING "+otherFpr+"\n")) },
			"zfs-tierd.gpg is not the key"},
		{"Packages changed", func(c []tarFile) []tarFile {
			return set(c, "deb/Packages", append(get(c, "deb/Packages"), []byte("\n")...))
		}, "Packages does not match Release"},
		{"Release.gpg missing", func(c []tarFile) []tarFile { return drop(c, "deb/Release.gpg") }, "no deb/Release.gpg"},
	} {
		t.Run(c.name, func(t *testing.T) {
			out, err := b.check(t, tamper(t, fs, c.f), "v1.1.0")
			mustFail(t, out, err, c.want)
		})
	}
}

// The trust anchor: a release's SHA256SUMS must be signed by the key;
// a tag must be a release's; the tarball must hold the tag's .debs.
func TestPagesCheckSums(t *testing.T) {
	b := newRepoBox(t)
	_, raw := readTarGz(t, b.build(t))
	r := b.releases(t, raw)
	write(t, filepath.Join(r, "v1.0.0/SHA256SUMS.asc"), fakeSig(otherFpr, "10", read(t, filepath.Join(r, "v1.0.0/SHA256SUMS"))), 0o644)
	out, err := b.run(t, "pages-check.sh", "v1.1.0", r, filepath.Join(r, "site"))
	mustFail(t, out, err, "v1.0.0: SHA256SUMS.asc: not a good signature of SHA256SUMS")
	gone(t, filepath.Join(r, "site"))
	for _, tag := range []string{"1.1.0", "v1.1.0-rc1", "v1.1.0-beta.0", "v1.1.0-gamma.1"} {
		out, err = b.check(t, raw, tag)
		mustFail(t, out, err, "not a release's tag: \""+tag+"\" (v1.2.3, v1.2.3-beta.1)")
	}
	// A pre-release's tag with the final's tarball.
	r = b.releases(t, raw)
	for _, f := range []string{"SHA256SUMS", "SHA256SUMS.asc", "zfs-tierd-repo-v1.1.0.tar.gz"} {
		write(t, filepath.Join(r, "v1.1.0-beta.1", strings.Replace(f, "v1.1.0", "v1.1.0-beta.1", 1)),
			string(read(t, filepath.Join(r, "v1.1.0", f))), 0o644)
	}
	out, err = b.run(t, "pages-check.sh", "v1.1.0-beta.1", r, filepath.Join(r, "site"))
	mustFail(t, out, err, "no .debs of v1.1.0-beta.1 in zfs-tierd-repo-v1.1.0-beta.1.tar.gz (only 1.0.0 1.1.0)")
}

// --prepare checks the older releases and keeps the newest ones only.
func TestRepoPrepare(t *testing.T) {
	b := newRepoBox(t)
	for _, v := range []string{"0.1.0", "0.2.0", "0.3.0", "0.4.0"} {
		d := filepath.Join(b.dir, "old/v"+v)
		b.mkdebs(t, v, d)
		b.signSums(t, d)
	}
	w := filepath.Join(b.dir, "work")
	out, err := b.run(t, "repo.sh", "--prepare", "1.1.0", filepath.Join(b.dir, "new"), filepath.Join(b.dir, "old"), w)
	if err != nil {
		t.Fatalf("--prepare: %v\n%s", err, out)
	}
	if !strings.Contains(out, "the repository in "+w+"/site: v1.1.0 v1.0.0 v0.4.0 v0.3.0 v0.2.0") {
		t.Errorf("not the newest five:\n%s", out)
	}
	gone(t, filepath.Join(w, "site/deb/zfs-tierd_0.1.0_amd64.deb"))
	there(t, filepath.Join(w, "site/deb/zfs-tierd_0.2.0_amd64.deb"))
	pk := string(read(t, filepath.Join(w, "site/deb/Packages")))
	if n := strings.Count(pk, "Package: zfs-tierd\n"); n != 10 {
		t.Errorf("%d entries in Packages, want 10:\n%s", n, pk)
	}
	// A changed .deb of an older release stops it.
	write(t, filepath.Join(b.dir, "old/v0.4.0/zfs-tierd_0.4.0_amd64.deb"), "x", 0o644)
	out, err = b.run(t, "repo.sh", "--prepare", "1.1.0", filepath.Join(b.dir, "new"), filepath.Join(b.dir, "old"), w)
	mustFail(t, out, err, "zfs-tierd_0.4.0_amd64.deb does not match its SHA256SUMS")
	// Not a release's version.
	for _, v := range []string{"1.1.0-rc1", "1.1.0-beta.0", "1.1.0-gamma.1"} {
		out, err = b.run(t, "repo.sh", "--prepare", v, filepath.Join(b.dir, "new"), filepath.Join(b.dir, "old"), w)
		mustFail(t, out, err, v+" is no release version", "X.Y.Z, or X.Y.Z-beta.N (also alpha, rc)")
	}
}

// A pre-release's repository: the newest five releases, pre-releases
// counted, built, packed and passing pages-check.sh.
func TestRepoPrerelease(t *testing.T) {
	b := newRepoBoxV(t, "1.1.0-beta.2")
	for _, v := range []string{"0.9.0", "1.1.0-alpha.1", "1.1.0-alpha.2", "1.1.0-beta.1"} {
		b.oldRelease(t, v)
	}
	fs, raw := readTarGz(t, b.build(t))
	var names []string
	for _, f := range fs {
		names = append(names, f.name)
	}
	if got, want := strings.Join(names, " "), "deb/InRelease deb/Packages deb/Packages.gz deb/Release deb/Release.gpg "+
		"deb/zfs-tierd_1.0.0_amd64.deb deb/zfs-tierd_1.0.0_arm64.deb "+
		"deb/zfs-tierd_1.1.0-alpha.1_amd64.deb deb/zfs-tierd_1.1.0-alpha.1_arm64.deb "+
		"deb/zfs-tierd_1.1.0-alpha.2_amd64.deb deb/zfs-tierd_1.1.0-alpha.2_arm64.deb "+
		"deb/zfs-tierd_1.1.0-beta.1_amd64.deb deb/zfs-tierd_1.1.0-beta.1_arm64.deb "+
		"deb/zfs-tierd_1.1.0-beta.2_amd64.deb deb/zfs-tierd_1.1.0-beta.2_arm64.deb "+
		"zfs-tierd.asc zfs-tierd.gpg"; got != want {
		t.Errorf("files: %s\nwant: %s", got, want)
	}
	if !strings.Contains(string(get(fs, "deb/Packages")), "\nVersion: 1.1.0~beta.2\n") {
		t.Errorf("Packages lacks Version: 1.1.0~beta.2:\n%s", get(fs, "deb/Packages"))
	}
	out, err := b.check(t, raw, "v1.1.0-beta.2")
	if err != nil || !strings.Contains(out, "versions 1.1.0-beta.2 1.1.0-beta.1 1.1.0-alpha.2 1.1.0-alpha.1 1.0.0,") {
		t.Fatalf("pages-check.sh: %v\n%s", err, out)
	}
	// An older folder newer than the new release stops it.
	b.oldRelease(t, "1.1.0-beta.10")
	out, err = b.run(t, "repo.sh", "--prepare", b.nv, filepath.Join(b.dir, "new"), filepath.Join(b.dir, "old"), filepath.Join(b.dir, "work"))
	mustFail(t, out, err, "old/v1.1.0-beta.10 is newer than 1.1.0-beta.2")
}

// The release versions: X.Y.Z or X.Y.Z-(alpha|beta|rc).N, ordered alpha
// < beta < rc < final, N by number; dpkg orders their Debian versions
// (nfpm: X.Y.Z~PRE) the same way.
func TestRepoSiteVersions(t *testing.T) {
	sh := func(script string, args ...string) (string, error) {
		cmd := exec.Command("sh", append([]string{"-c", ". tools/repo-site.sh; " + script, "sh"}, args...)...)
		cmd.Dir = ".."
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	for v, ok := range map[string]bool{
		"0.1.0": true, "0.1.0-alpha.1": true, "0.1.0-beta.1": true, "0.1.0-rc.1": true, "10.20.30-beta.12": true,
		"0.1.0-beta1": false, "0.1.0-beta.0": false, "0.1.0-beta.01": false, "0.1.0-gamma.1": false,
		"0.1.0-rc1": false, "0.1.0-rc": false, "0.1.0-beta.1.2": false, "01.1.0": false, "0.1": false,
	} {
		_, err := sh(`echo "$1" | grep -Eq "$relversion"`, v)
		if (err == nil) != ok {
			t.Errorf("relversion %s: %v, want ok %v", v, err, ok)
		}
	}
	want := []string{"0.0.9", "0.1.0-alpha.1", "0.1.0-alpha.2", "0.1.0-beta.1", "0.1.0-beta.9", "0.1.0-beta.10",
		"0.1.0-rc.1", "0.1.0-rc.2", "0.1.0", "0.1.1-alpha.1", "0.1.1", "0.2.0-beta.1", "0.10.0", "1.0.0-rc.1", "1.0.0"}
	shuffled := []string{want[5], want[0], want[13], want[8], want[2], want[11], want[4], want[14], want[1],
		want[7], want[10], want[3], want[12], want[6], want[9]}
	out, err := sh(`printf '%s\n' "$@" | vsort`, shuffled...)
	if err != nil {
		t.Fatalf("vsort: %v\n%s", err, out)
	}
	var newest []string
	for i := len(want) - 1; i >= 0; i-- {
		newest = append(newest, want[i])
	}
	if got := strings.Fields(out); strings.Join(got, " ") != strings.Join(newest, " ") {
		t.Errorf("vsort: %v\nwant: %v", got, newest)
	}
	if _, err := exec.LookPath("dpkg"); err != nil {
		t.Skip("no dpkg")
	}
	for i := 1; i < len(want); i++ {
		a, b := strings.Replace(want[i-1], "-", "~", 1), strings.Replace(want[i], "-", "~", 1)
		if out, err := exec.Command("dpkg", "--compare-versions", a, "lt", b).CombinedOutput(); err != nil {
			t.Errorf("dpkg: %s is not before %s: %v %s", a, b, err, out)
		}
	}
}

// --key: the placeholder and a fingerprint missing in guide/install.md
// are refused.
func TestRepoKey(t *testing.T) {
	b := newRepoBox(t)
	if out, err := b.run(t, "repo.sh", "--key"); err != nil || strings.TrimSpace(out) != testFpr {
		t.Fatalf("--key: %v\n%s", err, out)
	}
	write(t, filepath.Join(b.tools, "guide/install.md"), "fingerprint FINGERPRINT-TO-BE-FILLED-IN\n", 0o644)
	out, err := b.run(t, "repo.sh", "--key")
	mustFail(t, out, err, "guide/install.md does not show the key's fingerprint "+testFpr)
	write(t, filepath.Join(b.tools, "deploy/apt/zfs-tierd.asc"), "Placeholder: no key yet.\n", 0o644)
	out, err = b.run(t, "repo.sh", "--key")
	mustFail(t, out, err, "deploy/apt/zfs-tierd.asc holds no public key, or more than one (the placeholder?)")
	write(t, filepath.Join(b.tools, "deploy/apt/zfs-tierd.asc"), fakePubKey(testFpr)+fakePubKey(otherFpr), 0o644)
	out, err = b.run(t, "repo.sh", "--key")
	mustFail(t, out, err, "holds no public key, or more than one")
}
