//go:build integration

package test

import (
	"os"
	"strings"
	"testing"

	"zfs-tierd/internal/check"
)

// Messages of the files zfs rewrite can never process.
const (
	immutableMsg  = "files with the immutable attribute (chattr +i) are never moved: zfs rewrite can't write them"
	appendOnlyMsg = "files with the append-only attribute (chattr +a) are never moved: zfs rewrite can't write them"
	quotaMsg      = "files of users or groups at their quota are never moved: zfs rewrite fails on them (Disk quota exceeded)"
	refusedQuota  = "zfs rewrite refused files whose user, group or project is at its quota (Disk quota exceeded); they stay where they are"
	readonlyWhy   = "readonly=on (zfs rewrite can't write there; a replication target must not be rewritten anyway)"
)

// Files zfs rewrite can never process – chattr +i, chattr
// +a, a user over its userquota, a readonly=on member, a project over
// its projectquota (found only by the rewrite: EDQUOT) and the running
// zfs-tierd binary itself in the tree – do not fail the run (exit 0):
// they are skipped with their reasons. check reports them, and dry-run
// and run-once log the same warnings.
func TestUnrewritableFiles(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "unrewritable")
	writeRandom(t, mp+"/ok.bin", 2*MiB)
	writeRandom(t, mp+"/imm.bin", 2*MiB)
	writeRandom(t, mp+"/app.log", 2*MiB)
	writeRandom(t, mp+"/quota.bin", 3*MiB)
	writeRandom(t, mp+"/project.bin", 3*MiB)
	ro := ds + "/ro"
	run(t, "zfs", "create", ro)
	writeRandom(t, mp+"/ro/r.bin", 2*MiB)
	run(t, "zfs", "set", "readonly=on", ro)
	// No useradd: a numeric uid over its quota.
	if err := os.Chown(mp+"/quota.bin", 4242, 4242); err != nil {
		t.Fatal(err)
	}
	run(t, "zfs", "set", "userquota@4242=1M", ds)
	run(t, "zfs", "project", "-p", "77", mp+"/project.bin")
	run(t, "zfs", "set", "projectquota@77=1M", ds)
	run(t, "chattr", "+i", mp+"/imm.bin")
	run(t, "chattr", "+a", mp+"/app.log")
	t.Cleanup(func() { run(t, "chattr", "-i", "-a", mp+"/imm.bin", mp+"/app.log") })
	// The zfs-tierd binary itself lies in the tree and runs from there.
	run(t, "cp", bin, mp+"/zfs-tierd")
	useBin(t, mp+"/zfs-tierd")
	poolSync(t)
	cfg := config(t, ds, "")

	expectWarnings := func(name string, r result) {
		t.Helper()
		for msg, files := range map[string]int{immutableMsg: 1, appendOnlyMsg: 1, quotaMsg: 1} {
			if w := r.find(msg); w == nil || w.num("files") != files || w.str("level") != "WARN" {
				t.Errorf("%s: %q: %v\n%s", name, msg, w, r.raw)
			}
		}
		if w := r.find(quotaMsg); w != nil && !strings.HasPrefix(w.str("over_quota"), "user 4242 (") {
			t.Errorf("%s: over_quota %q", name, w.str("over_quota"))
		}
		found := false
		for _, l := range r.logs {
			if l.msg() == "tree member skipped" && l.str("member") == ro && l.str("reason") == readonlyWhy {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: no warning about the readonly member:\n%s", name, r.raw)
		}
		p := r.must(t, "plan")
		for k, want := range map[string]string{"skipped.immutable": "1 ", "skipped.append_only": "1 ", "skipped.quota_exceeded": "1 "} {
			if !strings.HasPrefix(p.str(k), want) {
				t.Errorf("%s: plan %s = %q", name, k, p.str(k))
			}
		}
	}

	// Plain check does not walk the files: only the readonly member and
	// the hint to --full.
	c := cli(t, nil, "--config", cfg, "check")
	for _, l := range c.logs {
		for _, msg := range []string{immutableMsg, appendOnlyMsg, quotaMsg} {
			if strings.HasPrefix(l.msg(), msg) {
				t.Errorf("check without --full scanned files: %q", l.msg())
			}
		}
	}
	c.must(t, check.NotScannedMsg)
	c = cli(t, nil, "--config", cfg, "check", "--full")
	if c.find(check.NotScannedMsg) != nil {
		t.Errorf("check --full: %s", check.NotScannedMsg)
	}
	for _, msg := range []string{immutableMsg, appendOnlyMsg, quotaMsg, "tree member " + ro + " is " + readonlyWhy + ", the mover skips it"} {
		found := false
		for _, l := range c.logs {
			if strings.HasPrefix(l.msg(), msg) && l.str("level") == "WARN" {
				found = true
			}
		}
		if !found {
			t.Errorf("check: no warning %q:\n%s", msg, c.raw)
		}
	}

	dr := cli(t, nil, "--config", cfg, "dry-run")
	if dr.code != 0 {
		t.Fatalf("dry-run exit %d:\n%s", dr.code, dr.raw)
	}
	expectWarnings("dry-run", dr)

	r := cli(t, nil, "--config", cfg, "--now", "run-once")
	if r.code != 0 {
		t.Fatalf("run-once exit %d:\n%s", r.code, r.raw)
	}
	expectWarnings("run-once", r)
	// The project quota is only found by zfs rewrite (EDQUOT): skipped,
	// one warning.
	if w := r.find(refusedQuota); w == nil || w.num("files") != 1 || w.str("reason") != "quota_exceeded" {
		t.Errorf("run-once: refused warning %v\n%s", w, r.raw)
	}
	// The own binary counts as a running program (skipped as open when
	// its rewrite fails with ETXTBSY), not as a failure.
	if d := r.must(t, "mover done"); d.num("moved.files") != 1 || d.num("skipped.failed") != 0 || d.num("skipped.open_for_writing") != 1 {
		t.Errorf("mover done: %v", d)
	}
	if r.find("zfs rewrite failed") != nil {
		t.Errorf("run-once: a rewrite failed:\n%s", r.raw)
	}
	expectPlaces(t, placement(t, ds, mp), map[string]place{
		"ok.bin": onHDD, "imm.bin": onSSD, "app.log": onSSD, "quota.bin": onSSD, "project.bin": onSSD, "zfs-tierd": onSSD,
	})
	expectPlaces(t, placement(t, ro, mp+"/ro"), map[string]place{"r.bin": onSSD})

	// Human run-once -v: the reasons in the file table, exit 0.
	h := human(t, "--config", cfg, "--now", "run-once", "-v")
	if h.code != 0 {
		t.Fatalf("run-once -v: %s", h)
	}
	for _, want := range []string{"immutable", "append_only", "quota_exceeded", "member " + ro + " skipped: " + readonlyWhy} {
		if !strings.Contains(h.stdout, want) {
			t.Errorf("run-once -v without %q:\n%s", want, h)
		}
	}
	for _, want := range []string{immutableMsg, appendOnlyMsg, quotaMsg, refusedQuota} {
		if !strings.Contains(h.stderr, want) {
			t.Errorf("run-once -v stderr without %q:\n%s", want, h)
		}
	}
}
