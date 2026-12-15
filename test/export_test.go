//go:build integration

package test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"zfs-tierd/internal/mover"
)

// While a window is open the mover holds the member roots open, so
// `zpool export` and `zpool export -f` fail busy instead of carrying the
// window (special_small_blocks=0 and the journal) to another host. The
// exports run from the window test hook, right after the window opened
// and before the rewrite child starts (the gap where an export could slip
// through). The refused export unmounts the empty child data/sub (a
// tree member not in the batch, so not held) before it fails at data:
// the mover warns about it after the window with the fix
// `zfs mount -a && zfs share -a`.
func TestExportDuringWindow(t *testing.T) {
	pool := testPool(t, "cfixhold", 12, "h1", "special", "s1")
	ds := mkds(t, pool+"/data")
	sub := mkds(t, pool+"/data/sub", "special_small_blocks=")
	mp := "/var/tmp/" + pool + "/mnt/data"
	writeRandom(t, mp+"/a.bin", MiB)
	run(t, "zpool", "sync", pool)
	dir := t.TempDir()
	hook := filepath.Join(dir, "hook")
	script := fmt.Sprintf(`#!/bin/sh
zpool export "$1" >%[1]s/export.out 2>&1; echo $? >%[1]s/export.rc
zpool export -f "$1" >%[1]s/exportf.out 2>&1; echo $? >%[1]s/exportf.rc
zfs get -H -o value special_small_blocks "$2" >%[1]s/ssb
zfs get -H -o value mounted "$2/sub" >%[1]s/submounted
`, dir)
	if err := os.WriteFile(hook, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Whatever happened: the pool back, so testPool can destroy it.
		if exec.Command("zpool", "list", "-H", pool).Run() != nil {
			exec.Command("zpool", "import", "-d", "/var/tmp/"+pool, pool).Run()
		}
	})
	r := cliEnv(t, []string{mover.WindowHookEnv + "=" + hook}, nil, "--config", writeConfig(t, "name: "+ds), "--now", "run-once")
	read := func(name string) string {
		b, _ := os.ReadFile(filepath.Join(dir, name))
		return strings.TrimSpace(string(b))
	}
	if read("ssb") != "0" {
		t.Fatalf("hook did not run inside the window (ssb %q):\n%s", read("ssb"), r.raw)
	}
	for _, f := range []string{"export", "exportf"} {
		if rc := read(f + ".rc"); rc == "0" || rc == "" {
			t.Errorf("%s succeeded during the window (rc %q): %s", f, rc, read(f+".out"))
		} else if !strings.Contains(read(f+".out"), "busy") {
			t.Errorf("%s: %s", f, read(f+".out"))
		}
	}
	if r.code != 0 {
		t.Errorf("run-once exit %d:\n%s", r.code, r.raw)
	}
	expectClosed(t, ds)
	if read("submounted") != "no" {
		t.Fatalf("the refused export left %s mounted (%q): the unmount order changed?", sub, read("submounted"))
	}
	w := r.must(t, mover.UnmountedInWindowMsg)
	if w.str("level") != "WARN" || w.str("member") != sub || w.str("fix") != mover.UnmountedInWindowFix {
		t.Errorf("warning: %v", w)
	}
	run(t, "zfs", "mount", sub) // not -a: other pools are not ours
	// After the run the pool exports normally.
	run(t, "zpool", "export", pool)
	run(t, "zpool", "import", "-d", "/var/tmp/"+pool, pool)
}
