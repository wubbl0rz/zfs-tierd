//go:build integration

package test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// run-once runs the before and the after hook; the after hook gets
// what the run moved. check runs no hook.
func TestHooks(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "hooks")
	writeRandom(t, mp+"/a.bin", 3*MiB)
	writeRandom(t, mp+"/b.bin", 2*MiB)
	poolSync(t)

	dir := t.TempDir()
	out := filepath.Join(dir, "out")
	script := filepath.Join(dir, "hook.sh")
	body := "#!/bin/sh\necho \"$ZFS_TIERD_HOOK $ZFS_TIERD_KIND $ZFS_TIERD_STATUS $ZFS_TIERD_MOVED_FILES" +
		" $ZFS_TIERD_DATASETS\" >> " + out + "\necho hello from $ZFS_TIERD_HOOK\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config(t, ds, "hooks:\n  before: "+script+"\n  after: "+script+"\n  timeout: 10s\n")

	if r := cli(t, nil, "--config", cfg, "check"); r.find("before hook skipped").msg() != "" {
		t.Fatalf("check warns about a good hook:\n%s", r.raw)
	}
	if _, err := os.Stat(out); err == nil {
		t.Fatal("check ran a hook")
	}

	r := runOnce(t, cfg)
	r.must(t, "before hook done")
	r.must(t, "after hook done")
	r.must(t, "after hook: hello from after")
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	want := []string{"before manual   " + ds, "after manual ok 2 " + ds}
	if len(lines) != 2 || lines[0] != want[0] || lines[1] != want[1] {
		t.Errorf("hook calls:\n%s\nwant:\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
}
