package mover

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"zfs-tierd/internal/zfs"
)

// openDirs counts the fds of this process on dir.
func openDirs(t *testing.T, dir string) int {
	t.Helper()
	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range ents {
		if l, err := os.Readlink(filepath.Join("/proc/self/fd", e.Name())); err == nil && l == dir {
			n++
		}
	}
	return n
}

// While a window is open the mover holds the root of every member of the
// batch open (zpool export then fails busy);
// closed again with the window.
func TestWindowHoldsMemberRoots(t *testing.T) {
	d0, d1 := t.TempDir(), t.TempDir()
	r := &scriptRunner{zdb: zdbAll(0)}
	p := scriptPlan(t, 4096, 2, d0, d1)
	held := map[string]int{}
	r.rewrite = func([]string) error {
		// The most seen: a correction run (no window) may rewrite too.
		held[d0], held[d1] = max(held[d0], openDirs(t, d0)), max(held[d1], openDirs(t, d1))
		return nil
	}
	env, logs := scriptEnv(r)
	if _, err := env.Move(context.Background(), p, scriptOpt(64<<20)); err != nil {
		t.Fatal(err)
	}
	if held[d0] != 1 || held[d1] != 1 {
		t.Errorf("held during the window: %v\n%s", held, logs)
	}
	if n0, n1 := openDirs(t, d0), openDirs(t, d1); n0 != 0 || n1 != 0 {
		t.Errorf("still open after the run: %d %d", n0, n1)
	}
}

// A member whose mountpoint shows another filesystem now is not held.
func TestHoldRootsOtherDevice(t *testing.T) {
	d0 := t.TempDir()
	p := scriptPlan(t, 4096, 1, d0)
	p.Members[0].Tree.Dev++
	env, _ := scriptEnv(&scriptRunner{})
	res := newResult()
	n, release := env.holdRoots(p, splitUnits(p.Selection.Move, 1<<20), &res)
	defer release()
	if n != 0 || openDirs(t, d0) != 0 {
		t.Errorf("held %d", n)
	}
}

// After a window: a member no longer mounted (a refused zpool export
// unmounted it) gets one WARN with the fix and is left alone for the
// rest of the run; a pool gone after a failed close gets the PoolGone
// WARN.
func TestAfterWindow(t *testing.T) {
	d0, d1 := t.TempDir(), t.TempDir()
	r := &scriptRunner{zdb: zdbAll(0)}
	p := scriptPlan(t, 4096, 2, d0, d1)
	env, logs := scriptEnv(r)
	env.MountInfo = filepath.Join(t.TempDir(), "mountinfo")
	info := "1 0 0:1 / / rw - ext4 /dev/sda1 rw\n2 1 0:50 / " + d0 + " rw - zfs " + p.Members[0].Name + " rw\n"
	if err := os.WriteFile(env.MountInfo, []byte(info), 0o644); err != nil {
		t.Fatal(err)
	}
	res := &Result{}
	env.afterWindow(context.Background(), p, res, nil)
	env.afterWindow(context.Background(), p, res, nil)
	if res.lost[0] || !res.lost[1] {
		t.Errorf("lost %v", res.lost)
	}
	if n := strings.Count(logs.String(), UnmountedInWindowMsg); n != 1 || !strings.Contains(logs.String(), "member="+p.Members[1].Name) ||
		!strings.Contains(logs.String(), "zfs mount -a && zfs share -a") {
		t.Errorf("%d warnings:\n%s", n, logs)
	}

	logs.Reset()
	env.afterWindow(context.Background(), p, &Result{}, errors.New("close failed"))
	if strings.Contains(logs.String(), PoolGoneMsg) {
		t.Errorf("pool still imported, but:\n%s", logs)
	}
	r.hook = func(_ context.Context, cmd string) error {
		if strings.HasPrefix(cmd, "zpool list") {
			return &zfs.CmdError{Cmd: cmd, Err: errors.New("exit status 1"), Stderr: "cannot open 'tank': no such pool"}
		}
		return nil
	}
	env.afterWindow(context.Background(), p, &Result{}, errors.New("close failed"))
	if !strings.Contains(logs.String(), PoolGoneMsg) || !strings.Contains(logs.String(), "zpool import tank && zfs-tierd recover") {
		t.Errorf("no pool-gone warning:\n%s", logs)
	}
}

// A member renamed with `zfs rename -u` during a window stays mounted on
// its mountpoint under the new name (chaos 2026-12-18): the WARN says
// renamed with the fix that mounts it on its own mountpoint, not "zfs
// mount -a", and the away record and marker take the new name.
func TestAfterWindowRenamed(t *testing.T) {
	d0, d1 := t.TempDir(), t.TempDir()
	r := &scriptRunner{zdb: zdbAll(0)}
	p := scriptPlan(t, 4096, 2, d0, d1)
	p.Members[1].GUID = 77
	r.answer = func(cmd string) (string, bool) {
		if cmd == "zfs get -H -p -o name,value guid tank/d/m1-r" {
			return "tank/d/m1-r\t77\n", true
		}
		return "", false
	}
	env, logs := scriptEnv(r)
	env.MountInfo = filepath.Join(t.TempDir(), "mountinfo")
	info := "1 0 0:1 / / rw - ext4 /dev/sda1 rw\n2 1 0:50 / " + d0 + " rw - zfs " + p.Members[0].Name + " rw\n" +
		"3 1 0:51 / " + d1 + " rw - zfs tank/d/m1-r rw\n"
	if err := os.WriteFile(env.MountInfo, []byte(info), 0o644); err != nil {
		t.Fatal(err)
	}
	res := &Result{}
	env.afterWindow(context.Background(), p, res, nil)
	if !res.lost[1] || res.renamed[1] != "tank/d/m1-r" {
		t.Errorf("lost %v renamed %v", res.lost, res.renamed)
	}
	if !strings.Contains(logs.String(), RenamedInWindowMsg) || strings.Contains(logs.String(), UnmountedInWindowMsg) ||
		!strings.Contains(logs.String(), "zfs unmount tank/d/m1-r && zfs mount tank/d/m1-r") {
		t.Errorf("log:\n%s", logs)
	}
	if a := p.away(res, nil); len(a) != 1 || a[0].name != "tank/d/m1-r" || a[0].guid != 77 {
		t.Errorf("away %+v", a)
	}
}

// A window whose dataset was renamed while it was open cannot be closed
// under the old name: the fix is recover --all (the window is outside
// the configured trees now), not plain recover (chaos 2026-12-18).
func TestCloseFix(t *testing.T) {
	gone := fmt.Errorf("tank/d: read special_small_blocks: %w",
		&zfs.CmdError{Cmd: "zfs get", Err: errors.New("exit status 1"), Stderr: "cannot open 'tank/d': dataset does not exist"})
	if f := closeFix(gone); f != "zfs-tierd recover --all" {
		t.Errorf("renamed: %q", f)
	}
	if f := closeFix(errors.New("timeout")); f != "zfs-tierd recover" {
		t.Errorf("other: %q", f)
	}
}
