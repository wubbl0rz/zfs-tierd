//go:build integration

package test

import (
	"os/exec"
	"strings"
	"testing"
)

// Something mounted over a tree member's mountpoint – a
// tmpfs, or another dataset bind-mounted there (like a received replica
// with the same mountpoint) – is never scanned or rewritten in the
// member's place: the member is skipped with "mountpoint ... shows ...",
// check reports it, dry-run and run-once log it, the rest of the tree is
// moved.
func TestMountedOverMember(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "overmember")
	child := ds + "/c"
	run(t, "zfs", "create", child)
	other, omp := dataset(t, "e5other")
	// Same object numbers in both: without the check the other
	// dataset's file would be joined with the member's inventory.
	writeRandom(t, mp+"/c/x.bin", 2*MiB)
	writeRandom(t, omp+"/x.bin", 2*MiB)
	writeRandom(t, mp+"/root.bin", 2*MiB)
	if a, b := inode(t, mp+"/c/x.bin"), inode(t, omp+"/x.bin"); a != b {
		t.Logf("object numbers differ: %d %d", a, b)
	}
	poolSync(t)
	cfg := config(t, ds, "")
	// Unmounts what the test mounted over the member (not the member).
	mounted := 0
	umount := func() {
		for ; mounted > 0; mounted-- {
			exec.Command("umount", mp+"/c").Run()
		}
	}
	t.Cleanup(umount)

	skipped := func(name string, r result, shows string) {
		t.Helper()
		for _, l := range r.logs {
			if l.msg() == "tree member skipped" && l.str("member") == child && l.str("level") == "WARN" &&
				l.str("reason") == "mountpoint "+mp+"/c shows "+shows {
				return
			}
		}
		t.Errorf("%s: member not skipped for %q:\n%s", name, shows, r.raw)
	}

	// A tmpfs over the member.
	run(t, "mount", "-t", "tmpfs", "tmpfs", mp+"/c")
	mounted++
	writeRandom(t, mp+"/c/x.bin", MiB)
	c := cli(t, nil, "--config", cfg, "check")
	found := false
	for _, l := range c.logs {
		if strings.HasPrefix(l.msg(), "tree member "+child+" is skipped by the mover: mountpoint "+mp+"/c shows tmpfs (tmpfs)") {
			found = true
		}
	}
	if !found {
		t.Errorf("check: no warning:\n%s", c.raw)
	}
	dr := cli(t, nil, "--config", cfg, "dry-run")
	if dr.code != 0 {
		t.Fatalf("dry-run exit %d:\n%s", dr.code, dr.raw)
	}
	skipped("dry-run", dr, "tmpfs (tmpfs)")
	umount()

	// Another dataset bind-mounted over the member.
	run(t, "mount", "--bind", omp, mp+"/c")
	mounted++
	r := cli(t, nil, "--config", cfg, "--now", "run-once")
	if r.code != 0 {
		t.Fatalf("run-once exit %d:\n%s", r.code, r.raw)
	}
	skipped("run-once", r, other+" (zfs)")
	if d := r.must(t, "mover done"); d.num("moved.files") != 1 {
		t.Errorf("mover done: %v", d)
	}
	umount()
	expectPlaces(t, placement(t, ds, mp), map[string]place{"root.bin": onHDD})
	expectPlaces(t, placement(t, child, mp+"/c"), map[string]place{"x.bin": onSSD})
	expectPlaces(t, placement(t, other, omp), map[string]place{"x.bin": onSSD})
}
