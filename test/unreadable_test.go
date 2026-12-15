//go:build integration

package test

import (
	"strings"
	"testing"

	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/scan"
)

// A directory the scan cannot read (EIO, injected by the testhook build)
// is skipped with everything below it and reported in check --full,
// dry run and run-once; the rest of the dataset is moved. A file with a
// hard link in it stays where it is (the rules may name that path).
func TestUnreadableDir(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "eio")
	writeRandom(t, mp+"/ok/a.bin", MiB)
	writeRandom(t, mp+"/xbad/b.bin", MiB)
	writeRandom(t, mp+"/linked.bin", MiB)
	run(t, "ln", mp+"/linked.bin", mp+"/xbad/link.bin")
	poolSync(t)
	cfg := config(t, ds, "")
	env := []string{scan.UnreadableHookEnv + "=" + mp + "/xbad"}

	expect := func(name string, r result) {
		t.Helper()
		var w record
		for _, l := range r.logs {
			if strings.HasPrefix(l.msg(), mover.UnreadableMsg) { // check adds the path
				w = l
			}
		}
		if w == nil || w.str("level") != "WARN" || w.str("path") != mp+"/xbad" || w.str("err") != "input/output error" {
			t.Errorf("%s: warning %v\n%s", name, w, r.raw)
		}
	}
	chk := cliEnv(t, env, nil, "--config", cfg, "check", "--full")
	expect("check --full", chk)
	dr := cliEnv(t, env, nil, "--config", cfg, "run-once", "--dry-run")
	expect("dry run", dr)
	if p := dr.must(t, "plan"); dr.code != 0 || p.num("move.files") != 1 || p.num("skipped.unreadable") != 1 ||
		p.str("skipped.link_unreadable") != "1 (1.0 MiB)" {
		t.Errorf("dry run exit %d, plan %v", dr.code, p)
	}
	r := cliEnv(t, env, nil, "--config", cfg, "--now", "run-once")
	if r.code != 0 {
		t.Fatalf("run-once exit %d:\n%s", r.code, r.raw)
	}
	expect("run-once", r)
	if d := r.must(t, "mover done"); d.num("moved.files") != 1 || d.num("skipped.unreadable") != 1 {
		t.Errorf("mover done: %v", d)
	}
	expectPlaces(t, placement(t, ds, mp), map[string]place{
		"ok/a.bin":   onHDD,
		"xbad/b.bin": onSSD,
		"linked.bin": onSSD,
	})
}
