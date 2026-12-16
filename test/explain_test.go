//go:build integration

package test

import (
	"encoding/json"
	"testing"
)

// explain gives the verdict of the night: a young file stays with the
// time it moves, a pinned file stays with its pattern, the directory
// sums them up by reason; after a run that moved a file it is on the
// HDDs with nothing to move. A path outside the configured trees is
// explained, not an error.
func TestExplain(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "explain")
	writeRandom(t, mp+"/dir/a.bin", 2*MiB)
	writeRandom(t, mp+"/dir/p.db", MiB)
	writeRandom(t, mp+"/old.bin", 2*MiB)
	poolSync(t)
	young := config(t, ds, "    rules:\n      min_age: 24h\n      pinned: [\"*.db\"]\n")
	now := config(t, ds, "    rules:\n      min_age: 0\n      pinned: [\"*.db\"]\n")

	r := cli(t, nil, "--config", young, "explain", mp+"/dir/a.bin")
	if r.code != 0 {
		t.Fatalf("explain file: %d\n%s", r.code, r.raw)
	}
	e := r.must(t, "explain")
	if e.str("action") != "skip" || e.str("reason") != "younger_than_min_age" || e.str("moves_at") == "" || e.str("on_hdd") != "0 B" {
		t.Errorf("young file: %v", e)
	}

	// --json: the same verdict as one document on stdout, a path outside
	// the trees as its own entry.
	out, err := tierd(t, "--config", young, "explain", "--json", mp+"/dir/a.bin", "/etc/hostname").Output()
	if err != nil {
		t.Fatalf("explain --json: %v\n%s", err, out)
	}
	var doc struct {
		Version int              `json:"version"`
		Paths   []map[string]any `json:"paths"`
	}
	if err := json.Unmarshal(out, &doc); err != nil || doc.Version != 1 || len(doc.Paths) != 2 {
		t.Fatalf("explain --json: %v\n%s", err, out)
	}
	if f := record(doc.Paths[0]); f.str("kind") != "file" || f.str("action") != "skip" || f.str("reason") != "younger_than_min_age" ||
		f.str("moves_at") == "" || f.num("ssd_bytes") == 0 || f.num("hdd_bytes") != 0 {
		t.Errorf("explain --json, young file: %v", f)
	}
	if o := record(doc.Paths[1]); o.str("kind") != "never_moved" || o.str("reason") == "" {
		t.Errorf("explain --json, outside: %v", o)
	}

	r = cli(t, nil, "--config", young, "explain", "-v", mp+"/dir")
	if r.code != 0 {
		t.Fatalf("explain dir: %d\n%s", r.code, r.raw)
	}
	if e := r.must(t, "explain"); e.num("files") != 2 || e.num("move.files") != 0 {
		t.Errorf("dir: %v", e)
	}
	stays := map[string]int{}
	for _, l := range r.logs {
		if l.msg() == "explain stays" {
			stays[l.str("reason")] = l.num("files")
		}
	}
	if stays["younger_than_min_age"] != 1 || stays["pinned"] != 1 {
		t.Errorf("stays: %v\n%s", stays, r.raw)
	}

	r = cli(t, nil, "--config", now, "explain", mp+"/old.bin")
	if e := r.must(t, "explain"); e.str("action") != "move" {
		t.Errorf("old file before the run: %v", e)
	}
	runOnce(t, now)
	r = cli(t, nil, "--config", now, "explain", mp+"/old.bin", mp+"/dir/p.db")
	if r.code != 0 {
		t.Fatalf("explain after the run: %d\n%s", r.code, r.raw)
	}
	var got []record
	for _, l := range r.logs {
		if l.msg() == "explain" {
			got = append(got, l)
		}
	}
	if len(got) != 2 || got[0].str("action") != "none" || got[0].str("on_ssd") != "0 B" ||
		got[1].str("reason") != "pinned" || got[1].str("pinned") != "*.db" {
		t.Errorf("after the run: %v", got)
	}

	r = cli(t, nil, "--config", now, "explain", "/etc/hostname")
	if r.code != 0 || r.find("never moved") == nil {
		t.Errorf("outside the trees: %d\n%s", r.code, r.raw)
	}
}
