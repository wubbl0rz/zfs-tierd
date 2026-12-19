//go:build integration

package test

import (
	"os"
	"strings"
	"testing"
	"time"
)

// min_age counts from the newer of creation and modification time: files
// older than min_age that are renamed, chmod'ed or chown'ed (a new ctime)
// still move; a copy (cp -a: new creation time, old mtime) and a file
// written in place stay young.
func TestMinAgeAge(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "age")
	for _, f := range []string{"mv.bin", "chmod.bin", "chown.bin", "orig.bin", "written.bin"} {
		writeRandom(t, mp+"/"+f, 2*MiB)
	}
	poolSync(t)
	cfg := config(t, ds, "    rules:\n      min_age: 10s\n")
	time.Sleep(11 * time.Second) // older than min_age

	if err := os.Mkdir(mp+"/sub", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(mp+"/mv.bin", mp+"/sub/mv.bin"); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(mp+"/chmod.bin", 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(mp+"/chown.bin", 65534, 65534); err != nil {
		t.Fatal(err)
	}
	run(t, "cp", "-a", "--reflink=never", mp+"/orig.bin", mp+"/copy.bin")
	f, err := os.OpenFile(mp+"/written.bin", os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("new"), 0); err != nil {
		t.Fatal(err)
	}
	f.Close()
	poolSync(t)

	// explain names the time the copy's age counts from.
	ex := cli(t, nil, "--config", cfg, "explain", mp+"/copy.bin")
	if e := ex.must(t, "explain"); e.str("reason") != "younger_than_min_age" || e.str("created") == "" {
		t.Errorf("explain copy.bin: %v", e)
	}

	r := runOnce(t, cfg)
	if p := r.must(t, "plan"); p.num("move.files") != 4 || !strings.HasPrefix(p.str("skipped.younger_than_min_age"), "2 ") {
		t.Errorf("plan: %v", p)
	}
	expectPlaces(t, placement(t, ds, mp), map[string]place{
		"sub/mv.bin": onHDD, "chmod.bin": onHDD, "chown.bin": onHDD, "orig.bin": onHDD,
		"copy.bin": onSSD, "written.bin": onSSD,
	})
}
