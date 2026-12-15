//go:build integration

package test

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"zfs-tierd/internal/caps"
)

// zfs-tierd keeps only caps.Needed, also when started from a root shell
// with every capability: the process itself, its rewrite child and a
// program the child runs have exactly that bounding, permitted and
// effective set. The files still move, also one of another user that
// root may not read or write by its mode, in a directory only that user
// may enter.
func TestCapabilities(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "caps")
	writeRandom(t, mp+"/priv/u.bin", 2*MiB)
	writeRandom(t, mp+"/r.bin", 2*MiB)
	for _, c := range []struct {
		path string
		mode os.FileMode
	}{{mp + "/priv/u.bin", 0o400}, {mp + "/priv", 0o700}} {
		if err := os.Chown(c.path, 54321, 54321); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(c.path, c.mode); err != nil {
			t.Fatal(err)
		}
	}
	poolSync(t)
	out := filepath.Join(t.TempDir(), "caps")
	// The hook runs as a child of the rewrite child, which zfs-tierd
	// started: hook, child and tierd are the three generations.
	hook := rewriteHook(t, fmt.Sprintf(`c=$PPID
d=$(sed -n 's/^PPid:[[:space:]]*//p' /proc/$c/status)
echo "tierd exe $(readlink /proc/$d/exe)" >> %[1]q
for x in hook:self child:$c tierd:$d; do
	sed -n "s/^\(Cap[A-Za-z]*\):[[:space:]]*/${x%%%%:*} \1 /p" /proc/${x#*:}/status
done >> %[1]q
`, out))
	r := cliEnv(t, []string{hook}, nil, "--config", config(t, ds, ""), "--now", "run-once")
	if r.code != 0 {
		t.Fatalf("run-once exit %d:\n%s", r.code, r.raw)
	}
	if d := r.must(t, "mover done"); d.num("moved.files") != 2 {
		t.Errorf("mover done: %v", d)
	}
	expectPlaces(t, placement(t, ds, mp), map[string]place{"priv/u.bin": onHDD, "r.bin": onHDD})

	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("the rewrite hook did not run: %v", err)
	}
	seen := map[string]bool{}
	for l := range strings.Lines(string(b)) {
		f := strings.Fields(l)
		if len(f) != 3 {
			t.Fatalf("hook output: %q", l)
		}
		if f[1] == "exe" {
			if f[2] != binOf(t) {
				t.Errorf("grandparent of the hook is %s, not zfs-tierd", f[2])
			}
			continue
		}
		v, err := strconv.ParseUint(f[2], 16, 64)
		if err != nil {
			t.Fatal(err)
		}
		want, check := map[string]uint64{"CapBnd": caps.Mask(), "CapPrm": caps.Mask(), "CapEff": caps.Mask(), "CapAmb": 0}[f[1]]
		if check && v != want {
			t.Errorf("%s %s = %016x, want %016x", f[0], f[1], v, want)
		}
		seen[f[0]+" "+f[1]] = true
	}
	for _, who := range []string{"hook", "child", "tierd"} {
		if !seen[who+" CapBnd"] || !seen[who+" CapEff"] {
			t.Errorf("no capability sets of the %s in:\n%s", who, b)
		}
	}
}
