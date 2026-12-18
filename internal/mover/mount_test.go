package mover

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"zfs-tierd/internal/night"
)

// mountInfo writes a mountinfo with mp mounted from source (fstype) on
// the device of mp, and returns its path.
func mountInfo(t *testing.T, mp, fstype, source string) string {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Lstat(mp, &st); err != nil {
		t.Fatal(err)
	}
	info := fmt.Sprintf("1 0 0:1 / / rw - ext4 /dev/sda1 rw\n2 1 %d:%d / %s rw - %s %s rw\n",
		unix.Major(st.Dev), unix.Minor(st.Dev), mp, fstype, source)
	p := filepath.Join(t.TempDir(), "mountinfo")
	if err := os.WriteFile(p, []byte(info), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// Before every batch the mountpoint of each member must
// still show the member. Once something else is mounted there the
// member's files are skipped for the rest of the run (no rewrite, no
// correction), with one warning.
func TestMoveMountChanged(t *testing.T) {
	r := &scriptRunner{zdb: zdbAll(0)}
	dir := t.TempDir()
	p := scriptPlan(t, 4096, 3, dir)
	env, logs := scriptEnv(r)
	env.MountInfo = mountInfo(t, dir, "zfs", "tank/d")
	if err := env.CheckMount("tank/d", dir); err != nil {
		t.Fatalf("own mount: %v", err)
	}

	env.MountInfo = mountInfo(t, dir, "tmpfs", "tmpfs")
	// A window that opened before the files were written: the
	// correction run would look at them.
	res := newResult()
	nr := &nightRun{Txg: 100, Since: time.Now().Add(-time.Minute), Moved: map[key]bool{}}
	if got := env.verify(p, splitUnits(p.Selection.Move, 1<<20), &res); len(got) != 0 {
		t.Fatalf("verify kept %d units", len(got))
	}
	if _, err := env.correct(context.Background(), p, scriptOpt(64<<20), nr, nil, &res); err != nil {
		t.Fatal(err)
	}
	if rw := r.cmds("zfs rewrite"); len(rw) != 0 {
		t.Errorf("rewrites %q", rw)
	}
	if n := strings.Count(logs.String(), "tree member skipped for the rest of the run"); n != 1 ||
		!strings.Contains(logs.String(), "reason=\"mountpoint "+dir+" shows tmpfs (tmpfs)\"") {
		t.Errorf("logs:\n%s", logs.String())
	}

	// Through Move: nothing rewritten, every file skipped with the reason.
	r = &scriptRunner{zdb: zdbAll(0)}
	env, _ = scriptEnv(r)
	env.MountInfo = mountInfo(t, dir, "zfs", "backup/d")
	got, err := env.Move(context.Background(), p, scriptOpt(64<<20))
	if err != nil {
		t.Fatal(err)
	}
	if rw := r.cmds("zfs rewrite"); len(rw) != 0 || got.Moved.Files != 0 || got.Skipped != 3 || got.Failed != 0 {
		t.Errorf("rewrites %q, result %+v", rw, got)
	}
	for _, f := range got.Files {
		if f.Action != ActSkip || f.Reason != "remounted" {
			t.Errorf("file %+v", f)
		}
	}
}

// A member renamed with `zfs rename -u` stays mounted on its old path:
// its correction waits with the reason of its own mountpoint and the fix
// that mounts it there, not the tree's "no usable filesystem" (chaos
// 2026-12-18).
func TestMountedElsewhere(t *testing.T) {
	info := filepath.Join(t.TempDir(), "mountinfo")
	os.WriteFile(info, []byte("1 0 0:1 / / rw - ext4 /dev/sda1 rw\n2 1 0:50 / /tank/d rw - zfs tank/d rw\n"+
		"3 2 0:51 / /tank/d/sub rw - zfs tank/d/sub2 rw\n"), 0o644)
	if f := MountedElsewhereFix(info, "tank/d/sub2", "/tank/d/sub2"); f != "zfs unmount tank/d/sub2 && zfs mount tank/d/sub2" {
		t.Errorf("fix %q", f)
	}
	if f := MountedElsewhereFix(info, "tank/d", "/tank/d"); f != "" {
		t.Errorf("mounted on its mountpoint: fix %q", f)
	}
	if f := MountedElsewhereFix(info, "tank/d/x", "/tank/d/x"); f != "" {
		t.Errorf("not mounted: fix %q", f)
	}
	sk := &SkipError{Status: "skipped", Reason: "no usable filesystem in the tree",
		Members: []SkippedMember{{Name: "tank/d/sub2", Status: "skipped", Reason: "mountpoint /tank/d/sub2 shows tank/d", Fix: "F"}}}
	k := sk.kept([]night.Away{{Dataset: "tank/d/sub2"}, {Dataset: "tank/d/other"}})
	if len(k) != 2 || k[0].Reason != "mountpoint /tank/d/sub2 shows tank/d" || k[0].Fix != "F" ||
		k[1].Reason != "no usable filesystem in the tree" {
		t.Errorf("kept %+v", k)
	}
}
