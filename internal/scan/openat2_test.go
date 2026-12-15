package scan

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// openat2 works here; a seccomp filter's ENOSYS or EPERM is an
// *Openat2Error naming the errno.
func TestOpenat2Access(t *testing.T) {
	if err := Openat2Access(); err != nil {
		t.Fatal(err)
	}
	old := openat2Root
	defer func() { openat2Root = old }()
	for errno, want := range map[unix.Errno]string{unix.ENOSYS: "ENOSYS: function not implemented", unix.EPERM: "EPERM: operation not permitted"} {
		openat2Root = func() error { return errno }
		err := Openat2Access()
		o, ok := err.(*Openat2Error)
		if !ok || o.Cause != want || err.Error() != Openat2Msg+": "+want {
			t.Errorf("%v: %v", errno, err)
		}
	}
}

// Without CAP_SYS_PTRACE in CapEff the send detection is blind; with it,
// or with no status to read, it is not.
func TestSendAccess(t *testing.T) {
	for _, tc := range []struct {
		capEff string
		want   bool
	}{
		{"000001ffffffffff", true},
		{"00000000102a000a", true},
		{"000000001022000a", false},
		{"", true},
	} {
		root := t.TempDir()
		if tc.capEff != "" {
			if err := os.MkdirAll(filepath.Join(root, "self"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "self", "status"), []byte("Name:\tx\nCapEff:\t"+tc.capEff+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if got := SendAccess(root); got != tc.want {
			t.Errorf("CapEff %q: %v, want %v", tc.capEff, got, tc.want)
		}
	}
}
