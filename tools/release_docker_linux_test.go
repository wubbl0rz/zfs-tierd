package tools

// The real release build with docker buildx (slow: about 2 min the
// first time, it downloads Go, nfpm and Debian packages; BuildKit caches
// them):
//
//	ZFS_TIERD_RELEASE_DOCKER=1 go test -count=1 -v -run TestReleaseDocker ./tools/
//
// It builds HEAD's commit (git archive: commit first) twice with
// tools/release.sh --build-only, the second time with --no-cache, into
// temp folders, and needs the same bytes; then looks into the .deb.

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestReleaseDockerReproducible(t *testing.T) {
	if os.Getenv("ZFS_TIERD_RELEASE_DOCKER") == "" {
		t.Skip("ZFS_TIERD_RELEASE_DOCKER=1 runs it (docker buildx, two full release builds)")
	}
	if out, err := exec.Command("docker", "buildx", "version").CombinedOutput(); err != nil {
		t.Skipf("no docker buildx: %v %s", err, out)
	}
	d := t.TempDir()
	build := func(out string, flags string) {
		cmd := exec.Command("tools/release.sh", "--build-only", "--out", out, "0.0.0-test")
		cmd.Dir = ".."
		cmd.Env = append(os.Environ(), "ZFS_TIERD_RELEASE_BUILD_FLAGS="+flags)
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("release.sh --build-only %s: %v\n%s", flags, err, b)
		}
	}
	a, b := filepath.Join(d, "a"), filepath.Join(d, "b")
	build(a, "")
	build(b, "--no-cache")
	names := []string{"SHA256SUMS", "zfs-tierd_0.0.0-test_amd64.deb", "zfs-tierd_0.0.0-test_arm64.deb",
		"zfs-tierd_0.0.0-test_linux_amd64.tar.gz", "zfs-tierd_0.0.0-test_linux_arm64.tar.gz"}
	for _, n := range names {
		x, y := read(t, filepath.Join(a, "v0.0.0-test", n)), read(t, filepath.Join(b, "v0.0.0-test", n))
		if string(x) != string(y) {
			t.Errorf("%s differs between the two builds", n)
		}
	}
	deb := filepath.Join(a, "v0.0.0-test/zfs-tierd_0.0.0-test_amd64.deb")
	info, err := exec.Command("dpkg-deb", "--info", deb).Output()
	if err != nil {
		t.Skipf("no dpkg-deb: %v", err)
	}
	for _, w := range []string{" Version: 0.0.0~test\n", " Architecture: amd64\n", " Depends: zfsutils-linux (>= 2.4.1)\n",
		" Section: admin\n", " postinst ", " prerm ", " postrm "} {
		if !strings.Contains(string(info), w) {
			t.Errorf("dpkg-deb --info lacks %q:\n%s", w, info)
		}
	}
}
