package mover

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"zfs-tierd/internal/night"
	"zfs-tierd/internal/zfs"
)

// shortWindowTimeouts makes the open/close timeouts short for a test.
func shortWindowTimeouts(t *testing.T, close, sync time.Duration) {
	oc, os := closeTimeout, closeSyncTimeout
	closeTimeout, closeSyncTimeout = close, sync
	t.Cleanup(func() { closeTimeout, closeSyncTimeout = oc, os })
}

// A zpool sync before closing that hangs does not use up the time of
// the close: the window is closed with a context of its own.
func TestCloseSurvivesSlowSync(t *testing.T) {
	shortWindowTimeouts(t, 2*time.Second, 50*time.Millisecond)
	r := &scriptRunner{zdb: zdbAll(0)}
	p := scriptPlan(t, 4096, 1, t.TempDir())
	trackWindow(t, p.Dataset.Name)
	var mu sync.Mutex
	rewritten := false
	var closeCtxErr []error
	r.hook = func(ctx context.Context, cmd string) error {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasPrefix(cmd, "zfs rewrite"):
			rewritten = true
		case rewritten && cmd == "zpool sync tank":
			rewritten = false // the sync before closing hangs until killed
			mu.Unlock()
			<-ctx.Done()
			mu.Lock()
			return ctx.Err()
		case strings.HasPrefix(cmd, "zfs inherit zfs-tierd:window"), strings.HasPrefix(cmd, "zfs set special_small_blocks="):
			closeCtxErr = append(closeCtxErr, ctx.Err())
		}
		return nil
	}
	env, logs := scriptEnv(r)
	if _, err := env.Move(context.Background(), p, scriptOpt(64<<20)); err != nil {
		t.Fatalf("move: %v\n%s", err, logs)
	}
	if len(closeCtxErr) != 2 || closeCtxErr[0] != nil || closeCtxErr[1] != nil {
		t.Errorf("close commands saw %v", closeCtxErr)
	}
	if v, _ := windowJournals.Load(p.Dataset.Name); v != "" {
		t.Errorf("window still open: %v", v)
	}
	if !strings.Contains(logs.String(), "zpool sync before closing the window failed") {
		t.Errorf("no warning about the sync:\n%s", logs)
	}
}

// The zfs set of a window killed at its timeout after it applied: the
// window is found by its journal and closed again; the dataset fails
// with an ordinary error.
func TestOpenTimeoutAfterSetCloses(t *testing.T) {
	shortWindowTimeouts(t, 100*time.Millisecond, 100*time.Millisecond)
	r := &scriptRunner{zdb: zdbAll(0)}
	p := scriptPlan(t, 4096, 1, t.TempDir())
	ds := p.Dataset.Name
	trackWindow(t, ds)
	r.hook = func(ctx context.Context, cmd string) error {
		if strings.HasPrefix(cmd, "zfs set zfs-tierd:window=") && ctx.Err() == nil {
			windowAnswer(cmd) // applied, then killed while it waits
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}
	env, logs := scriptEnv(r)
	_, err := env.Move(context.Background(), p, scriptOpt(64<<20))
	if err == nil || errors.Is(err, ErrCloseWindow) || !strings.Contains(err.Error(), "open window") {
		t.Fatalf("err %v", err)
	}
	if v, _ := windowJournals.Load(ds); v != "" {
		t.Errorf("window left open: %v", v)
	}
	if v, _ := ssbValues.Load(ds); v != "1048576\tlocal" {
		t.Errorf("special_small_blocks %v", v)
	}
	if len(r.cmds("zfs rewrite")) != 0 || !strings.Contains(logs.String(), "closed it again") {
		t.Errorf("rewrites %v\n%s", r.cmds("zfs rewrite"), logs)
	}
}

// A killed zfs set that left no window may still apply: the run aborts like
// a failed close (ErrCloseWindow), so recovery runs. A set that failed by
// itself (exit 1) is an ordinary error.
func TestOpenTimeoutUnknownAborts(t *testing.T) {
	shortWindowTimeouts(t, 100*time.Millisecond, 100*time.Millisecond)
	for _, killed := range []bool{true, false} {
		r := &scriptRunner{zdb: zdbAll(0)}
		p := scriptPlan(t, 4096, 1, t.TempDir())
		trackWindow(t, p.Dataset.Name)
		r.hook = func(ctx context.Context, cmd string) error {
			if strings.HasPrefix(cmd, "zfs set zfs-tierd:window=") {
				if killed {
					<-ctx.Done()
					return ctx.Err()
				}
				return errors.New("exit status 1")
			}
			return nil
		}
		env, logs := scriptEnv(r)
		_, err := env.Move(context.Background(), p, scriptOpt(64<<20))
		if err == nil || errors.Is(err, ErrCloseWindow) != killed {
			t.Errorf("killed %v: err %v", killed, err)
		}
		if killed != strings.Contains(logs.String(), OpenUnknownMsg) {
			t.Errorf("killed %v: log\n%s", killed, logs)
		}
	}
}

// Members away when the correction run finishes are recorded in the
// state directory before the night closes, and get the marker property
// as a hint: the night of a carried entry keeps its older start and txg,
// a record that covers the night already is left alone, an older night
// is merged in. If the record cannot be written the night stays; a
// marker property that cannot be set is only a warning.
func TestMoveMarksAwayMembers(t *testing.T) {
	old := time.Now().Add(-24 * time.Hour)
	oldMark := zfs.NewPending(4242, 10, old).String()
	for _, tc := range []struct {
		name     string
		carried  bool
		away     bool
		cur      *night.Away // record of the member before
		failSet  bool
		badStore bool
		set      string // the marker set, "" none; "*" any of a fresh night
		keep     bool
	}{
		{name: "carried, locked member", carried: true, away: true, set: oldMark},
		{name: "carried, all members there", carried: true},
		{name: "fresh night, locked member", away: true, set: "*"},
		{name: "covered already", away: true, cur: &night.Away{PoolGUID: 4242, Txg: 1, Started: time.Unix(old.Unix(), 0)}},
		{name: "record of another pool GUID updated", away: true, cur: &night.Away{PoolGUID: 77, Txg: 1, Started: time.Unix(old.Unix(), 0)},
			set: zfs.NewPending(4242, 1, old).String()},
		{name: "newer record merged", carried: true, away: true, cur: &night.Away{PoolGUID: 4242, Txg: 50, Started: time.Now()}, set: oldMark},
		{name: "set fails", away: true, failSet: true},
		{name: "record cannot be written", away: true, badStore: true, keep: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &scriptRunner{zdb: zdbAll(0)}
			p := scriptPlan(t, 4096, 1, t.TempDir())
			ds := p.Dataset.Name
			if tc.away {
				p.SkippedMembers = []SkippedMember{{Name: ds + "/x", GUID: 99, Status: "locked"},
					{Name: ds + "/off", GUID: 98, Status: "unmounted", Quiet: true}}
			}
			if tc.failSet {
				r.fail = func(cmd string) error {
					if strings.HasPrefix(cmd, "zfs set "+zfs.PropPending) {
						return errors.New("boom")
					}
					return nil
				}
			}
			store := night.Store{Dir: t.TempDir()}
			away := night.AwayStore{Dir: store.Dir}
			if tc.carried {
				if _, err := store.Begin(p.Pool, 4242, 10, old, ds, 0); err != nil {
					t.Fatal(err)
				}
			}
			if tc.cur != nil {
				a := *tc.cur
				a.Pool, a.Dataset, a.GUID = p.Pool, ds+"/x", 99
				if _, err := away.Mark([]night.Away{a}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.badStore {
				if err := os.Mkdir(away.Path(), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			env, logs := scriptEnv(r)
			env.KstatDir = ""
			opt := scriptOpt(64 << 20)
			opt.Night = store
			if _, err := env.Move(context.Background(), p, opt); err != nil {
				t.Fatal(err)
			}
			n, err := store.Load(p.Pool)
			if err != nil || (n != nil) != tc.keep {
				t.Fatalf("night %+v %v\n%s", n, err, logs)
			}
			sets := r.cmds("zfs set " + zfs.PropPending)
			switch {
			case tc.failSet:
				if !strings.Contains(logs.String(), MarkPropMsg) {
					t.Errorf("no warning:\n%s", logs)
				}
			case tc.set == "":
				if len(sets) != 0 {
					t.Errorf("set %q", sets)
				}
			case len(sets) != 1 || !strings.HasSuffix(sets[0], " "+ds+"/x") ||
				tc.set != "*" && sets[0] != "zfs set "+zfs.PropPending+"="+tc.set+" "+ds+"/x" ||
				tc.set == "*" && !strings.HasPrefix(sets[0], "zfs set "+zfs.PropPending+"=4242,"):
				t.Errorf("set %q, want %s", sets, tc.set)
			}
			if tc.badStore {
				return
			}
			recs, err := away.Load()
			if err != nil {
				t.Fatal(err)
			}
			if !tc.away {
				if len(recs) != 0 {
					t.Errorf("records %+v", recs)
				}
				return
			}
			// Only the away member, never the canmount=off one.
			if len(recs) != 1 || recs[0].GUID != 99 || recs[0].Dataset != ds+"/x" || recs[0].PoolGUID != 4242 {
				t.Fatalf("records %+v", recs)
			}
			if want := tc.set; want != "" && want != "*" {
				if got := zfs.NewPending(recs[0].PoolGUID, recs[0].Txg, recs[0].Started).String(); got != want {
					t.Errorf("record %s, want %s", got, want)
				}
			}
		})
	}
}
