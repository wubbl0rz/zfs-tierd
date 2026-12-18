package main

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"zfs-tierd/internal/config"
)

// Parallel config set calls on different keys all apply: each rewrites
// the config under the write lock, on top of the one before.
func TestConfigSetParallel(t *testing.T) {
	const n = 24
	var b strings.Builder
	b.WriteString("schedule: \"02:00-06:00\"\ndatasets:\n")
	for i := range n {
		fmt.Fprintf(&b, "  - name: tank/d%02d\n", i)
	}
	path := writeConfigFile(t, b.String(), 0o600)
	var wg sync.WaitGroup
	rcs := make([]int, n)
	errs := make([]string, n)
	for i := range n {
		wg.Go(func() {
			rcs[i], _, errs[i] = runSet(t, path, fmt.Sprintf("tank/d%02d", i), "rules.min_age", strconv.Itoa(i+1)+"h")
		})
	}
	wg.Wait()
	text, _ := os.ReadFile(path)
	cfg, err := config.Parse(text)
	if err != nil {
		t.Fatalf("%v\n%s", err, text)
	}
	for i := range n {
		if rcs[i] != 0 {
			t.Errorf("set %d: rc %d %s", i, rcs[i], errs[i])
		}
		d := cfg.Datasets[i]
		if want := config.Duration(time.Duration(i+1) * time.Hour); d.Rules.MinAge != want {
			t.Errorf("%s: min_age %v, want %v (update lost)", d.Name, d.Rules.MinAge, want)
		}
	}
	if fs := dirFiles(t, path); !slices.Equal(fs, []string{"config.yaml"}) {
		t.Errorf("files left next to the config: %q", fs)
	}
}

// A writer that holds the write lock longer than configLockWait: config
// set, dataset add and dataset remove give up, name the holder and the
// command to run again; a config edit keeps its copy. The config stays
// as it was.
func TestConfigWriteLocked(t *testing.T) {
	path := writeConfigFile(t, existing, 0o600)
	unlock, err := lockConfig(writeLockPath(path), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	configLockWait = 50 * time.Millisecond
	t.Cleanup(func() { configLockWait = 10 * time.Second })

	rc, _, stderr := runSet(t, path, "batch.max_seconds", "6")
	want := fmt.Sprintf("error: another command is changing the config (pid %d): nothing written  path=%s\n"+
		"  zfs-tierd config set batch.max_seconds 6\n", os.Getpid(), path)
	if b, _ := os.ReadFile(path); rc != 1 || string(b) != existing || !strings.Contains(stderr, want) {
		t.Errorf("config set: rc %d\n%s\nwant\n%s", rc, stderr, want)
	}

	rc, _, stderr = runCmd(t, nil, path, "dataset remove", "tiertest/gone")
	if b, _ := os.ReadFile(path); rc != 1 || string(b) != existing ||
		!strings.Contains(stderr, "  zfs-tierd dataset remove tiertest/gone\n") {
		t.Errorf("dataset remove: rc %d\n%s", rc, stderr)
	}
	rc, _, stderr = runCmd(t, nil, path, "dataset add", "--yes", "tiertest/new")
	if b, _ := os.ReadFile(path); rc != 1 || string(b) != existing ||
		!strings.Contains(stderr, "  zfs-tierd dataset add --yes tiertest/new\n") {
		t.Errorf("dataset add: rc %d\n%s", rc, stderr)
	}

	fakeEditor(t, validEdit, "")
	rc, _, stderr = runEdit(t, path)
	if b, _ := os.ReadFile(path); rc != 1 || string(b) != existing ||
		!strings.Contains(stderr, "another command is changing the config: not saved") || !strings.Contains(stderr, "copy=") {
		t.Errorf("config edit: rc %d\n%s", rc, stderr)
	}

	// Released in time: the waiting writer goes on.
	configLockWait = 5 * time.Second
	go func() {
		time.Sleep(100 * time.Millisecond)
		unlock()
	}()
	if rc, _, stderr := runSet(t, path, "batch.max_seconds", "6"); rc != 0 {
		t.Errorf("after the unlock: rc %d\n%s", rc, stderr)
	}
}
