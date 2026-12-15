package scan

import (
	"os"
	"path/filepath"
	"testing"
)

// capsProc writes a /proc/self/status with CapEff eff below a temp dir.
func capsProc(t *testing.T, eff string) string {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "self"), 0o755); err != nil {
		t.Fatal(err)
	}
	st := "Name:\tzfs-tierd\nCapInh:\t0000000000000000\nCapPrm:\t" + eff + "\nCapEff:\t" + eff + "\n"
	if err := os.WriteFile(filepath.Join(root, "self", "status"), []byte(st), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

// The capability self-test names each missing capability the runs
// cannot work without; CAP_FOWNER is reported on its own.
func TestCapsAccess(t *testing.T) {
	for _, c := range []struct {
		eff, cause string
		fowner     bool
	}{
		// Everything of the shipped unit (caps.Needed).
		{"00000000102a000a", "", true},
		// Without CAP_DAC_OVERRIDE (bit 1).
		{"00000000102a0008", "CAP_DAC_OVERRIDE is missing", true},
		// Without CAP_SYS_ADMIN (bit 21).
		{"000000001008000a", "CAP_SYS_ADMIN is missing", true},
		// Without CAP_FOWNER (bit 3).
		{"00000000102a0002", "", false},
		{"0000000000000000", "CAP_SYS_ADMIN is missing; CAP_DAC_OVERRIDE is missing", false},
	} {
		root := capsProc(t, c.eff)
		err := CapsAccess(root)
		got := ""
		if err != nil {
			ce, ok := err.(*CapsError)
			if !ok {
				t.Fatalf("%s: %T %v", c.eff, err, err)
			}
			got = ce.Cause
		}
		if got != c.cause {
			t.Errorf("%s: cause %q, want %q", c.eff, got, c.cause)
		}
		if f := FownerAccess(root); f != c.fowner {
			t.Errorf("%s: fowner %v", c.eff, f)
		}
	}
	// Unreadable: passes, the run fails loudly later.
	if err := CapsAccess(t.TempDir()); err != nil || !FownerAccess(t.TempDir()) {
		t.Errorf("no status file: %v", err)
	}
}
