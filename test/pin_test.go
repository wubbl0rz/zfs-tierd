//go:build integration

package test

import (
	"encoding/json"
	"os"
	"strings"
	"syscall"
	"testing"
)

// pin moves a directory and a file to the SSD without a window and pins
// them: no expiry in the keep list; the nights skip their files
// (pinned_on_ssd) and record where they are; pins, status and explain
// show the pins. A file moved into a pinned directory from the HDDs
// comes back in the correction run; move --to hdd refuses pinned paths.
// A pinned file replaced by a new one at its path (editor save by
// rename) keeps its pin: the next run moves the pin to the new file
// (INFO) and leaves the new file on the SSD, though it is old enough to
// move; a dry run and explain show it pinned first. A deleted pinned file
// loses its pin at the next run (INFO). unpin removes the pin and moves
// nothing; the next night moves the files to the HDDs. --dry-run
// changes nothing.
func TestPin(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "pin")
	writeRandom(t, mp+"/dir/a.bin", 3*MiB)
	writeRandom(t, mp+"/dir/sub/b.bin", 2*MiB)
	writeRandom(t, mp+"/lone.bin", MiB)
	writeRandom(t, mp+"/lone2.bin", MiB)
	writeRandom(t, mp+"/other.bin", 2*MiB)
	poolSync(t)
	state := t.TempDir()
	cfg := config(t, ds, "")
	st := []string{"--state-dir", state, "--config", cfg}

	runOnceSt := func() result {
		t.Helper()
		r := cli(t, nil, append(st, "--now", "run-once")...)
		if r.code != 0 {
			t.Fatalf("run-once: %d\n%s", r.code, r.raw)
		}
		return r
	}
	runOnceSt()
	expectPlaces(t, placement(t, ds, mp), map[string]place{"dir/a.bin": onHDD, "dir/sub/b.bin": onHDD, "lone.bin": onHDD})

	if r := cli(t, nil, append(st, "pin", "--dry-run", mp+"/dir")...); r.code != 0 || keepEntries(t, state) != nil {
		t.Fatalf("dry run: %d %v\n%s", r.code, keepEntries(t, state), r.raw)
	}
	r := cli(t, nil, append(st, "pin", "--yes", mp+"/dir", mp+"/lone.bin")...)
	if r.code != 0 {
		t.Fatalf("pin: %d\n%s", r.code, r.raw)
	}
	if s := r.must(t, "run started"); s.str("move_to") != "ssd" || s.get("pin") != true || s.str("run") != "move" {
		t.Errorf("run started: %v", s)
	}
	if d := r.must(t, "mover done"); d.num("moved_to_ssd.files") != 3 || d.num("windows.count") != 0 {
		t.Errorf("mover done: %v", d)
	}
	if p := r.must(t, "pinned on the SSD"); p.str("target") == "" {
		t.Errorf("pinned: %v", p)
	}
	expectPlaces(t, placement(t, ds, mp), map[string]place{"dir/a.bin": onSSD, "dir/sub/b.bin": onSSD, "lone.bin": onSSD, "other.bin": onHDD})
	ks := keepEntries(t, state)
	if len(ks) != 2 || ks[0]["pinned"] != true || ks[1]["pinned"] != true || ks[0]["until"] != nil {
		t.Fatalf("keep list: %v", ks)
	}

	// The night leaves them on the SSD and records where they are.
	writeRandom(t, mp+"/other2.bin", MiB)
	r = runOnceSt()
	if p := r.must(t, "plan"); !strings.HasPrefix(p.str("skipped.pinned_on_ssd"), "3 ") {
		t.Errorf("plan: %v", p)
	}
	if k := r.must(t, "pinned on the SSD by zfs-tierd pin"); k.num("files") == 0 {
		t.Errorf("pinned: %v", k)
	}
	expectPlaces(t, placement(t, ds, mp), map[string]place{"dir/a.bin": onSSD, "lone.bin": onSSD, "other2.bin": onHDD})

	var doc struct {
		Entries []map[string]any `json:"entries"`
	}
	out, err := tierd(t, append(st, "pins", "--json")...).Output()
	if err != nil || json.Unmarshal(out, &doc) != nil || len(doc.Entries) != 2 {
		t.Fatalf("pins --json: %v\n%s", err, out)
	}
	for _, e := range doc.Entries {
		if e["kind"] != "pin" || e["status"] != "on_ssd" || e["checked"] == nil {
			t.Errorf("pins entry: %v", e)
		}
	}
	out, err = tierd(t, append(st, "explain", "--json", mp+"/dir/sub/b.bin")...).Output()
	if err != nil || !strings.Contains(string(out), `"reason":"pinned_on_ssd"`) || !strings.Contains(string(out), `"kept_until":null`) {
		t.Errorf("explain: %v\n%s", err, out)
	}

	// A file moved from the HDDs into a pinned directory: the correction
	// run of the night brings it back, like a rules.pinned file.
	if err := os.Rename(mp+"/other.bin", mp+"/dir/other.bin"); err != nil {
		t.Fatal(err)
	}
	r = runOnceSt()
	expectPlaces(t, placement(t, ds, mp), map[string]place{"dir/other.bin": onSSD, "dir/a.bin": onSSD})
	if d := r.must(t, "mover done"); d.num("to_ssd.files") != 1 {
		t.Errorf("mover done: %v", d)
	}

	// move --to hdd of a pin, of a path inside one or holding one: an
	// error naming the pin, nothing moves, the pins stay.
	for _, c := range []struct {
		args []string
		msg  string
	}{
		{[]string{"--yes", mp + "/dir"}, mp + "/dir: pinned, nothing moved"},
		{[]string{"--dry-run", mp + "/dir/sub"}, mp + "/dir/sub: inside the pinned " + mp + "/dir, nothing moved"},
		{[]string{"--yes", "--dataset", ds}, ds + ": holds the pinned " + mp + "/dir, nothing moved"},
	} {
		r = cli(t, nil, append(append(st, "move", "--to", "hdd"), c.args...)...)
		e := r.find(c.msg)
		if r.code != 1 || e == nil || e.str("level") != "ERROR" || e.str("fix") != "zfs-tierd unpin "+mp+"/dir" ||
			len(keepEntries(t, state)) != 2 {
			t.Errorf("move --to hdd %q: exit %d\n%s", c.args, r.code, r.raw)
		}
	}
	expectPlaces(t, placement(t, ds, mp), map[string]place{"dir/a.bin": onSSD, "dir/sub/b.bin": onSSD, "lone.bin": onSSD})

	// Replaced by a new file (written next to it, renamed over it): the
	// pin moves to the new file, which stays on the SSD in the same run.
	// min_age 0: the new file is old enough to move (an old mtime would
	// not help, its creation time counts too).
	r = cli(t, nil, append(st, "pin", "--yes", mp+"/lone2.bin")...)
	if r.code != 0 || len(keepEntries(t, state)) != 3 {
		t.Fatalf("pin lone2.bin: %d %v\n%s", r.code, keepEntries(t, state), r.raw)
	}
	writeRandom(t, mp+"/.lone2.bin.tmp", MiB)
	if err := os.Rename(mp+"/.lone2.bin.tmp", mp+"/lone2.bin"); err != nil {
		t.Fatal(err)
	}
	var fi syscall.Stat_t
	if err := syscall.Stat(mp+"/lone2.bin", &fi); err != nil {
		t.Fatal(err)
	}
	keepBefore, err := os.ReadFile(state + "/keep.json")
	if err != nil {
		t.Fatal(err)
	}
	r = cli(t, nil, append(st, "run-once", "--dry-run")...)
	if p := r.must(t, "plan"); r.code != 0 || p.num("move.files") != 0 {
		t.Errorf("dry run after the replace: exit %d, plan %v", r.code, p)
	}
	if b, _ := os.ReadFile(state + "/keep.json"); string(b) != string(keepBefore) || r.find("pinned file replaced: pin moved to the new file") != nil {
		t.Errorf("dry run moved the pin:\n%s\n%s", b, r.raw)
	}
	out, err = tierd(t, append(st, "explain", "--json", mp+"/lone2.bin")...).Output()
	if err != nil || !strings.Contains(string(out), `"reason":"pinned_on_ssd"`) {
		t.Errorf("explain after the replace: %v\n%s", err, out)
	}
	r = runOnceSt()
	if p := r.must(t, "plan"); p.num("move.files") != 0 {
		t.Errorf("plan after the replace: %v", p)
	}
	expectPlaces(t, placement(t, ds, mp), map[string]place{"lone2.bin": onSSD})
	if g := r.must(t, "pinned file replaced: pin moved to the new file"); g.str("level") != "INFO" || g.str("path") != mp+"/lone2.bin" {
		t.Errorf("replaced: %v", g)
	}
	if r.find("pinned path gone: pin removed") != nil {
		t.Errorf("pin removed:\n%s", r.raw)
	}
	ks = keepEntries(t, state)
	moved := false
	for _, k := range ks {
		if k["path"] == mp+"/lone2.bin" {
			moved = k["pinned"] == true && k["inode"] == float64(fi.Ino)
		}
	}
	if len(ks) != 3 || !moved {
		t.Fatalf("keep list after the replace (inode %d): %v", fi.Ino, ks)
	}
	if r = cli(t, nil, append(st, "unpin", mp+"/lone2.bin")...); r.code != 0 || len(keepEntries(t, state)) != 2 {
		t.Fatalf("unpin lone2.bin: %d\n%s", r.code, r.raw)
	}

	// Deleted: the next run removes the pin, at INFO.
	if err := os.Remove(mp + "/lone.bin"); err != nil {
		t.Fatal(err)
	}
	r = runOnceSt()
	if g := r.must(t, "pinned path gone: pin removed"); g.str("level") != "INFO" || g.str("path") != mp+"/lone.bin" {
		t.Errorf("gone: %v", g)
	}
	if ks := keepEntries(t, state); len(ks) != 1 || ks[0]["path"] != mp+"/dir" {
		t.Fatalf("keep list after the delete: %v", ks)
	}
	out, err = tierd(t, append(st, "status", "--json")...).Output()
	if err != nil || !strings.Contains(string(out), `"pinned_on_ssd":[{"path":"`+mp+`/dir"}]`) {
		t.Errorf("status: %v\n%s", err, out)
	}

	// unpin: nothing moves now; the next night moves them.
	r = cli(t, nil, append(st, "unpin", mp+"/dir")...)
	if r.code != 0 || keepEntries(t, state) != nil || r.find("pin removed") == nil {
		t.Fatalf("unpin: %d %v\n%s", r.code, keepEntries(t, state), r.raw)
	}
	expectPlaces(t, placement(t, ds, mp), map[string]place{"dir/a.bin": onSSD, "dir/sub/b.bin": onSSD})
	runOnceSt()
	expectPlaces(t, placement(t, ds, mp), map[string]place{"dir/a.bin": onHDD, "dir/sub/b.bin": onHDD})
}
