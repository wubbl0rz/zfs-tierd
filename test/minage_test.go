//go:build integration

package test

import (
	"strings"
	"testing"
	"time"
)

// run-once [--dry-run] --min-age replace the config's min_age for one run:
// with min_age 24h a file a few seconds old stays on the SSD; --min-age
// 1s moves it. Pinned files stay pinned.
func TestMinAgeOverride(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "minage")
	writeRandom(t, mp+"/a.bin", 3*MiB)
	writeRandom(t, mp+"/pinned.db", 2*MiB)
	poolSync(t)
	cfg := config(t, ds, "    rules:\n      min_age: 24h\n      pinned: [\"*.db\"]\n")
	time.Sleep(1100 * time.Millisecond) // older than --min-age 1s

	// The config's min_age: nothing moves.
	r := runOnce(t, cfg)
	if r.find("min_age overridden for this run") != nil {
		t.Errorf("override logged without --min-age:\n%s", r.raw)
	}
	if p := r.must(t, "plan"); p.num("move.files") != 0 || !strings.HasPrefix(p.str("skipped.younger_than_min_age"), "1 ") {
		t.Errorf("plan with min_age 24h: %v", p)
	}
	expectPlaces(t, placement(t, ds, mp), map[string]place{"a.bin": onSSD, "pinned.db": onSSD})

	// run-once --dry-run --min-age shows the move, changes nothing.
	dr := cli(t, nil, "--config", cfg, "run-once", "--dry-run", "--min-age", "1s")
	if dr.code != 0 {
		t.Fatalf("dry run: %s", dr.raw)
	}
	if o := dr.must(t, "min_age overridden for this run"); o.str("dataset") != ds || o.str("min_age") != "1s" || o.str("config_min_age") != "24h" {
		t.Errorf("override log: %v", o)
	}
	if p := dr.must(t, "plan"); p.num("move.files") != 1 || !strings.HasPrefix(p.str("skipped.pinned"), "1 ") {
		t.Errorf("--dry-run --min-age plan: %v", p)
	}
	h := human(t, "--config", cfg, "run-once", "--dry-run", "--min-age", "1s")
	if h.code != 0 || !strings.HasPrefix(h.stdout, "min_age overridden: 1s (config: 24h)\n") {
		t.Errorf("human dry run: exit %d\n%s\nstderr:\n%s", h.code, h.stdout, h.stderr)
	}
	expectPlaces(t, placement(t, ds, mp), map[string]place{"a.bin": onSSD, "pinned.db": onSSD})

	// run-once --now --min-age moves it; pinned stays.
	r = cli(t, nil, "--config", cfg, "--now", "run-once", "--min-age", "1s")
	if r.code != 0 {
		t.Fatalf("run-once --min-age: exit %d\n%s", r.code, r.raw)
	}
	r.must(t, "min_age overridden for this run")
	if d := r.must(t, "mover done"); d.num("moved.files") != 1 {
		t.Errorf("mover done: %v", d)
	}
	expectPlaces(t, placement(t, ds, mp), map[string]place{"a.bin": onHDD, "pinned.db": onSSD})

	// The daemon and move do not take the flag.
	for _, args := range [][]string{{"daemon", "--min-age", "1s"}, {"move", "--target", "hdd", "--min-age", "1s", mp}} {
		if h := human(t, append([]string{"--config", cfg}, args...)...); h.code != 2 || !strings.Contains(h.stderr, "flag --min-age is not valid for "+args[0]) {
			t.Errorf("%v: exit %d stderr %q", args, h.code, h.stderr)
		}
	}
}
