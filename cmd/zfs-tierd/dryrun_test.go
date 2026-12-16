package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"zfs-tierd/internal/lock"
)

// run-once --dry-run takes no lock: it neither creates the lock file nor
// stops while a run holds the lock. A missing config ends it right after
// the lock would have been taken, before any zfs call.
func TestRunOnceDryRunTakesNoLock(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.yaml")
	for _, extra := range [][]string{nil, {"--emergency"}, {"--now"}} {
		for _, held := range []bool{false, true} {
			lockPath := filepath.Join(t.TempDir(), "lock")
			if held {
				l, err := lock.TryLock(lockPath)
				if err != nil {
					t.Fatal(err)
				}
				defer l.Unlock()
			}
			args := append([]string{"run-once", "--dry-run", "--config", missing, "--lock", lockPath}, extra...)
			o, code, done, _, errs := parse(args...)
			if done || code != 0 {
				t.Fatalf("%v: parse code %d: %s", args, code, errs)
			}
			var logs bytes.Buffer
			code = runCommand(context.Background(), slog.New(slog.NewTextHandler(&logs, nil)), nil, o)
			if code != 1 || !strings.Contains(logs.String(), `msg="no config yet: `+missing+`" fix="zfs-tierd dataset"`) || strings.Contains(logs.String(), "another zfs-tierd run") {
				t.Errorf("%v (lock held %v): exit %d\n%s", args, held, code, logs.String())
			}
			if _, err := os.Stat(lockPath); !held && !os.IsNotExist(err) {
				t.Errorf("%v: lock file created (%v)", args, err)
			}
		}
	}
}
