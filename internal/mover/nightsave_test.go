package mover

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"zfs-tierd/internal/night"
	"zfs-tierd/internal/zfs"
)

// A night state that cannot be written keeps the window closed: without
// it a crash would leave the window's writes on the HDDs. The dataset
// fails with an ERROR; windows closed before still get their correction
// run.
func TestMoveNightStateUnwritable(t *testing.T) {
	for _, tc := range []struct {
		name    string
		after   int // windows that open before the state dir breaks
		windows int
	}{
		{name: "before the first window", after: 0, windows: 0},
		{name: "before the second window", after: 1, windows: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "state")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			// A file in place of the directory: fails for root too.
			breakDir := func() {
				if err := os.RemoveAll(dir); err != nil {
					t.Error(err)
				}
				if err := os.WriteFile(dir, nil, 0o600); err != nil {
					t.Error(err)
				}
			}
			if tc.after == 0 {
				breakDir()
			}
			var once sync.Once
			r := &scriptRunner{zdb: zdbAll(0), rewrite: func([]string) error {
				once.Do(breakDir)
				return nil
			}}
			p := scriptPlan(t, 1<<20, 3, t.TempDir())
			env, logs := scriptEnv(r)
			env.KstatDir = ""
			opt := scriptOpt(1 << 20) // one file per batch
			opt.Night = night.Store{Dir: dir}
			res, err := env.Move(context.Background(), p, opt)
			if err != nil {
				t.Fatal(err)
			}
			opens := r.cmds("zfs set " + zfs.PropWindow + "=")
			if len(opens) != tc.windows || len(res.Windows) != tc.windows {
				t.Errorf("windows %d %q, want %d\n%s", len(res.Windows), opens, tc.windows, logs)
			}
			if !res.NightFailed || res.Moved.Files != tc.windows {
				t.Errorf("night failed %v, moved %d\n%s", res.NightFailed, res.Moved.Files, logs)
			}
			want := `level=ERROR msg="` + NightSaveMsg + `" dataset=tank/d`
			if got := strings.Count(logs.String(), want); got != 1 {
				t.Errorf("%d x %q:\n%s", got, want, logs)
			}
			if !strings.Contains(logs.String(), "fix=\"df -h "+dir) {
				t.Errorf("no fix:\n%s", logs)
			}
			// The correction run still covers the windows closed before.
			if (len(r.cmds("zdb")) > 0) != (tc.windows > 0) {
				t.Errorf("correction run %q, want %v", r.cmds("zdb"), tc.windows > 0)
			}
		})
	}
}
