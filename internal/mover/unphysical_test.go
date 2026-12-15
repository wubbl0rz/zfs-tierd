package mover

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/rewrite"
	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/zfs"
	"zfs-tierd/internal/zfs/zfstest"
)

// appendRunner is okRunner that appends to the files named in touch
// while a zfs rewrite -P call runs: a writer nobody can see (kernel NFS,
// ksmbd, another namespace).
type appendRunner struct {
	okRunner
	mu       sync.Mutex
	touch    map[string]bool
	rewrites []string
}

func (r *appendRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if name == "zfs" && len(args) > 0 && args[0] == "rewrite" {
		r.mu.Lock()
		r.rewrites = append(r.rewrites, strings.Join(args[1:], " "))
		r.mu.Unlock()
		if slices.Contains(args, "-P") {
			for _, a := range args {
				if r.touch[filepath.Base(a)] {
					f, err := os.OpenFile(a, os.O_WRONLY|os.O_APPEND, 0)
					if err == nil {
						f.Write([]byte("appended"))
						f.Close()
					}
				}
			}
		}
	}
	return r.okRunner.Run(ctx, name, args...)
}

// OpenZFS #19368: a file that changed while zfs rewrite -P
// ran is rewritten again, same range, without -P, in the moves (whole
// files and ranges) and in the correction run; one INFO per dataset.
// Unchanged files are rewritten once; without -P nothing is checked.
func TestChangedDuringPhysicalRewrite(t *testing.T) {
	for _, physical := range []bool{true, false} {
		changedDuringPhysical(t, physical)
	}
}

func changedDuringPhysical(t *testing.T, physical bool) {
	dir := t.TempDir()
	for _, n := range []string{"a.bin", "grow.bin", "part.bin", "pin.bin", "pingrow.bin"} {
		if err := os.WriteFile(filepath.Join(dir, n), make([]byte, 4096), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	tree, err := scan.Walk(dir)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]*scan.File{}
	for _, f := range tree.Files() {
		byName[f.Paths[0]] = f
	}
	whole := func(n string) Candidate {
		c := candidate(byName[n], nil)
		c.Bytes = uint64(c.Size)
		return c
	}
	part := candidate(byName["part.bin"], []zfs.Extent{ssd(0, 1024)})
	pin := candidate(byName["pin.bin"], []zfs.Extent{hdd(0, 4096)})
	pin.Why = SkipPinned
	pingrow := candidate(byName["pingrow.bin"], []zfs.Extent{hdd(0, 4096)})
	pingrow.Why = SkipPinned

	{
		p := &Plan{Dataset: config.Dataset{Name: "tank/d"}, Pool: "tank", Mountpoint: dir, Members: oneMember(dir, tree),
			Selection: Selection{Move: []Candidate{whole("a.bin"), whole("grow.bin"), part}, Correct: []Candidate{pin, pingrow}}}
		r := &appendRunner{touch: map[string]bool{"grow.bin": true, "part.bin": true, "pingrow.bin": true}}
		var logs bytes.Buffer
		env := NewEnv(&zfs.Client{R: zfstest.Plain(r)}, slog.New(slog.NewTextHandler(&logs, nil)))
		env.Now = func() time.Time { return time.Now().Add(time.Hour) }
		env.Sleep = func(context.Context, time.Duration) error { return nil }
		ratio := 0.5
		opt := Options{Batch: config.Batch{MaxBytes: 64 << 20, MaxSeconds: 60, MaxOpenRatio: &ratio},
			Deadline: time.Now().Add(2 * time.Hour),
			Flags:    rewrite.Flags{Physical: physical}}
		if _, err := env.Move(context.Background(), p, opt); err != nil {
			t.Fatal(err)
		}
		abs := func(n string) string { return filepath.Join(dir, n) }
		var want []string
		if physical {
			want = []string{
				"-P " + abs("a.bin"),
				"-P " + abs("grow.bin"),
				abs("grow.bin"), // again, without -P
				"-P -o 0 -l 1024 " + abs("part.bin"),
				"-o 0 -l 1024 " + abs("part.bin"),
				"-P -o 0 -l 4096 " + abs("pin.bin"),
				"-P -o 0 -l 4096 " + abs("pingrow.bin"),
				"-o 0 -l 4096 " + abs("pingrow.bin"),
			}
		} else {
			want = []string{
				abs("a.bin"),
				abs("grow.bin"),
				"-o 0 -l 1024 " + abs("part.bin"),
				"-o 0 -l 4096 " + abs("pin.bin"),
				"-o 0 -l 4096 " + abs("pingrow.bin"),
			}
		}
		var got []string
		for _, c := range r.rewrites {
			got = append(got, strings.TrimSpace(c))
		}
		for i := range want {
			want[i] = strings.TrimSpace(want[i])
		}
		// The correction run sees the appended files changed since the
		// windows; only rewrites up to the planned ones matter here.
		if len(got) < len(want) || !slices.Equal(got[:len(want)], want) {
			t.Errorf("physical=%v rewrites:\n%s\nwant:\n%s", physical, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		info := `level=INFO msg="` + UnphysicalMsg + `" dataset=tank/d files=3 first="[grow.bin part.bin pingrow.bin]"`
		if physical != strings.Contains(logs.String(), info) {
			t.Errorf("physical=%v: INFO %q:\n%s", physical, info, logs.String())
		}
	}
}
