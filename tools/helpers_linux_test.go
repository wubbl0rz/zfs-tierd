package tools

// Helpers of the release tools' tests: files, scripts running in the
// background, and a fake gpg. No key is made or used: gpg, gpgv and
// gpgconf are small scripts whose "signatures" name a fingerprint, a
// hash algorithm and the data's sha256, and whose gpgv prints the
// status lines the real one prints (VALIDSIG, BADSIG). The scripts under
// test parse those lines exactly as they parse gpgv's.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// The fingerprints of the fake keys.
const (
	testFpr  = "0123456789ABCDEF0123456789ABCDEF01234567"
	otherFpr = "FEDCBA9876543210FEDCBA9876543210FEDCBA98"
)

// fakePubKey is an armored "public key" the fake gpg reads.
func fakePubKey(fpr string) string {
	return "-----BEGIN PGP PUBLIC KEY BLOCK-----\n\nFAKEKEY " + fpr + "\n-----END PGP PUBLIC KEY BLOCK-----\n"
}

// fakeGpg: --show-keys lists the FAKEKEY lines of an armored file as
// gpg --with-colons does; --dearmor -o OUT FILE writes them as FAKERING
// lines.
const fakeGpg = `#!/bin/sh
mode= out=
for a; do
	case $a in
	--show-keys) mode=show ;;
	--dearmor) mode=dearmor ;;
	esac
done
while [ $# -gt 1 ]; do
	case $1 in -o | --output) out=$2; shift ;; esac
	shift
done
f=$1
grep -qx -- '-----BEGIN PGP PUBLIC KEY BLOCK-----' "$f" || exit 2
grep -q '^FAKEKEY ' "$f" || exit 2
case $mode in
show)
	sed -n 's/^FAKEKEY \(.*\)$/pub:-:255:22:0000000000000000:1797424999:::-:::scSC::::::23::0:\
fpr:::::::::\1:/p' "$f"
	;;
dearmor) sed -n 's/^FAKEKEY /FAKERING /p' "$f" >"$out" ;;
*) exit 2 ;;
esac
`

// fakeGpgv: --keyring RING --status-fd 1 [--output TEXT] SIG [DATA].
// A detached signature is "FAKESIG FPR ALGO SHA256-OF-DATA"; a clear
// signed file "FAKECLEAR FPR ALGO SHA256-OF-TEXT" followed by the text.
const fakeGpgv = `#!/bin/sh
ring= text=
while [ $# -gt 0 ]; do
	case $1 in
	--keyring) ring=$2; shift ;;
	--output) text=$2; shift ;;
	--status-fd) shift ;;
	--*) ;;
	*) break ;;
	esac
	shift
done
sig=$1 data=${2:-}
set -- $(head -1 "$sig")
kind=$1 fpr=$2 algo=$3 sum=$4
if [ -z "$data" ]; then
	[ "$kind" = FAKECLEAR ] || exit 2
	got=$(tail -n +2 "$sig" | sha256sum | cut -d' ' -f1)
	[ -z "$text" ] || tail -n +2 "$sig" >"$text"
else
	[ "$kind" = FAKESIG ] || exit 2
	got=$(sha256sum <"$data" | cut -d' ' -f1)
fi
if ! grep -qx "FAKERING $fpr" "$ring"; then
	echo "[GNUPG:] ERRSIG 0000000000000000 22 $algo 00 1797424999 9 $fpr"
	exit 2
fi
if [ "$got" != "$sum" ]; then
	echo "[GNUPG:] BADSIG 0000000000000000 test"
	exit 1
fi
echo "[GNUPG:] GOODSIG 0000000000000000 test"
echo "[GNUPG:] VALIDSIG $fpr 2026-12-16 1797424999 0 4 0 22 $algo 00 $fpr"
`

// fakeSig: a detached signature of data by fpr over hash algorithm
// algo (8: SHA-256, 10: SHA-512, 2: SHA-1).
func fakeSig(fpr, algo string, data []byte) string {
	h := sha256.Sum256(data)
	return "FAKESIG " + fpr + " " + algo + " " + hex.EncodeToString(h[:]) + "\n"
}

// fakeClear: data clear signed by fpr.
func fakeClear(fpr, algo string, data []byte) string {
	h := sha256.Sum256(data)
	return "FAKECLEAR " + fpr + " " + algo + " " + hex.EncodeToString(h[:]) + "\n" + string(data)
}

// installFakeGpg puts gpg, gpgv and gpgconf into bin.
func installFakeGpg(t *testing.T, bin string) {
	t.Helper()
	write(t, filepath.Join(bin, "gpg"), fakeGpg, 0o755)
	write(t, filepath.Join(bin, "gpgv"), fakeGpgv, 0o755)
	write(t, filepath.Join(bin, "gpgconf"), "#!/bin/sh\nexit 0\n", 0o755)
}

// linkTools links the named programs of PATH into bin; skips the test
// when one is missing.
func linkTools(t *testing.T, bin string, names ...string) {
	t.Helper()
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		p, err := exec.LookPath(n)
		if err != nil {
			t.Skipf("no %s here", n)
		}
		if err := os.Symlink(p, filepath.Join(bin, n)); err != nil {
			t.Fatal(err)
		}
	}
}

// The real programs the scripts use.
var realTools = []string{
	"sh", "git", "tar", "gzip", "sha256sum", "md5sum", "sed", "awk", "grep", "cut", "tr",
	"wc", "df", "mkdir", "rm", "mv", "chmod", "cat", "dirname", "basename", "head", "tail",
	"uname", "du", "env", "date", "ls", "sort", "mktemp", "id", "stat", "sleep", "cp",
	"touch", "find", "cmp", "xargs", "perl", "dpkg", "dpkg-deb", "dpkg-scanpackages",
}

// mkDebs writes the release files of version into dir: two small real
// .debs, two stand-in tarballs and SHA256SUMS.
const mkDebs = `#!/bin/sh
set -e
v=$1 d=$2
dv=$(echo "$v" | sed 's/-/~/')
mkdir -p "$d"
cd "$d"
for a in amd64 arm64; do
	r=$(mktemp -d)
	mkdir -p "$r/DEBIAN" "$r/usr/share/doc/zfs-tierd"
	printf 'Package: zfs-tierd\nVersion: %s\nArchitecture: %s\nMaintainer: t <t@t>\nDescription: test\n' "$dv" "$a" >"$r/DEBIAN/control"
	echo "$v $a ${FAKE_DEB_EXTRA:-}" >"$r/usr/share/doc/zfs-tierd/v"
	dpkg-deb --root-owner-group -Zgzip --build "$r" "zfs-tierd_${v}_$a.deb" >/dev/null
	rm -rf "$r"
	echo "tar $v $a" >"zfs-tierd_${v}_linux_$a.tar.gz"
done
sha256sum *.deb *.tar.gz >SHA256SUMS
`

func write(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// copyFile copies the repository's file rel (relative to the repo root)
// to dst.
func copyFile(t *testing.T, rel, dst string, mode os.FileMode) {
	t.Helper()
	write(t, dst, string(read(t, filepath.Join("..", rel))), mode)
}

func mustFail(t *testing.T, out string, err error, want ...string) {
	t.Helper()
	t.Logf("%v\n%s", err, out)
	if err == nil {
		t.Fatalf("it went through:\n%s", out)
	}
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Errorf("output lacks %q", w)
		}
	}
}

func gone(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); err == nil {
		t.Errorf("%s is still there", path)
	}
}

func there(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); err != nil {
		t.Errorf("%s is not there: %v", path, err)
	}
}

// syncBuf: a script's output while it runs.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// started: a script running in the background.
type started struct {
	cmd  *exec.Cmd
	out  *syncBuf
	done chan error
}

func startCmd(t *testing.T, cmd *exec.Cmd) *started {
	t.Helper()
	r := &started{cmd: cmd, out: &syncBuf{}, done: make(chan error, 1)}
	cmd.Stdout, cmd.Stderr = r.out, r.out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { r.done <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		r.done <- <-r.done
	})
	return r
}

// waitFor: until the output has want (or the script ended).
func (r *started) waitFor(t *testing.T, want string) {
	t.Helper()
	for end := time.Now().Add(60 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if strings.Contains(r.out.String(), want) {
			return
		}
		select {
		case err := <-r.done:
			r.done <- err
			t.Fatalf("it ended (%v) before %q:\n%s", err, want, r.out)
		default:
		}
	}
	t.Fatalf("no %q after 60 s:\n%s", want, r.out)
}

func (r *started) wait(t *testing.T) error {
	t.Helper()
	select {
	case err := <-r.done:
		r.done <- err
		return err
	case <-time.After(90 * time.Second):
		t.Fatalf("still runs after 90 s:\n%s", r.out)
		return nil
	}
}
