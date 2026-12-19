package mover

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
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

func props(kv ...string) map[string]zfs.Prop {
	m := map[string]zfs.Prop{"checksum": {Value: "on"}, "compression": {Value: "lz4"}, "dedup": {Value: "off"}, "encryptionroot": {Value: "-"}}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = zfs.Prop{Value: kv[i+1]}
	}
	return m
}

// The combinations measured on ZFS 2.4.4: dedup (any value but
// off) and a nopwrite checksum with any compression make rewrite a no-op.
func TestSafetyNoEffect(t *testing.T) {
	s := Safety{Kmod: zfs.Version{Major: 2, Minor: 4, Patch: 4}}
	for _, tc := range []struct {
		props map[string]zfs.Prop
		short string
	}{
		{props(), ""},
		{props("checksum", "sha256", "compression", "off"), ""},
		{props("checksum", "fletcher4", "compression", "zstd"), ""},
		{props("checksum", "sha256"), "checksum=sha256 with compression: zfs rewrite has no effect (nopwrite)"},
		{props("checksum", "sha512", "compression", "zle"), "checksum=sha512 with compression: zfs rewrite has no effect (nopwrite)"},
		{props("checksum", "skein"), "checksum=skein with compression: zfs rewrite has no effect (nopwrite)"},
		{props("checksum", "edonr"), "checksum=edonr with compression: zfs rewrite has no effect (nopwrite)"},
		{props("checksum", "blake3", "compression", "on"), "checksum=blake3 with compression: zfs rewrite has no effect (nopwrite)"},
		{props("dedup", "on", "compression", "off"), "dedup=on: zfs rewrite has no effect"},
		{props("dedup", "edonr,verify"), "dedup=edonr,verify: zfs rewrite has no effect"},
	} {
		rf := s.NoEffect("tank/a", tc.props)
		got := ""
		if rf != nil {
			got = rf.Short
			if len(rf.Fix) != 1 || !strings.Contains(rf.Fix[0], "tank/a") || !strings.Contains(rf.Msg, "tank/a") {
				t.Errorf("%v: %+v", tc.props, rf)
			}
		}
		if got != tc.short {
			t.Errorf("%v: got %q, want %q", tc.props, got, tc.short)
		}
	}
}

// Version gates: a release with the fix opens them.
func TestSafetyGates(t *testing.T) {
	enc := props("encryptionroot", "tank/a")
	s := Safety{Kmod: zfs.Version{Major: 9}, Physical: "on"}
	if !s.NoPhysical(enc) || s.NoPhysical(props()) {
		t.Fatal("NoPhysical: no release has #19601 yet")
	}
	if rf := s.Refuse("tank/a", enc); rf == nil || rf.Short != "encrypted, and rewrite_flags.physical is on" {
		t.Fatalf("refuse: %+v", rf)
	}
	for _, mode := range []string{"auto", "off", ""} {
		if rf := (Safety{Physical: mode}).Refuse("tank/a", enc); rf != nil {
			t.Errorf("%q refused an encrypted dataset: %+v", mode, rf)
		}
	}
	saved := []zfs.Version{zfs.FixEncryptedPhysical, zfs.FixNopwrite, zfs.FixDedup}
	defer func() { zfs.FixEncryptedPhysical, zfs.FixNopwrite, zfs.FixDedup = saved[0], saved[1], saved[2] }()
	zfs.FixEncryptedPhysical = zfs.Version{Major: 2, Minor: 4, Patch: 7}
	zfs.FixNopwrite = zfs.FixEncryptedPhysical
	zfs.FixDedup = zfs.FixEncryptedPhysical
	fixed := Safety{Kmod: zfs.Version{Major: 2, Minor: 4, Patch: 7}, Physical: "on"}
	if fixed.NoPhysical(enc) || fixed.Refuse("tank/a", props("checksum", "sha256", "dedup", "on", "encryptionroot", "tank/a")) != nil {
		t.Fatal("fixed release still gated")
	}
	older := Safety{Kmod: zfs.Version{Major: 2, Minor: 4, Patch: 6}}
	if !older.NoPhysical(enc) || older.NoEffect("tank/a", props("dedup", "on")) == nil {
		t.Fatal("release before the fix not gated")
	}
}

// MakePlan refuses a member where rewrite has no effect, and the whole
// dataset if it is the root; an encrypted member is planned without -P
// (and refused with physical: on).
func TestPlanSafety(t *testing.T) {
	rootDir, dedupDir := t.TempDir(), t.TempDir()
	encDir, err := os.MkdirTemp("/dev/shm", "tierd-test-")
	if err != nil {
		t.Skipf("no /dev/shm: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(encDir) })
	const ds = "tiertest/s"
	inh := "inherited from " + ds
	t.Cleanup(func() { treeProps = map[string]map[string]string{} })
	treeProps = map[string]map[string]string{ds + "/enc": {"encryptionroot": ds + "/enc"}, ds + "/dd": {"dedup": "on"}}
	resp := func() map[string]string {
		return map[string]string{
			planPropsCmd + ds: planPropsOut(ds, rootDir),
			"zfs get -j -p -r -t filesystem,volume " + strings.Join(zfs.TreePropNames, ",") + " " + ds: treeOut(
				nodeSpec{ds, "filesystem", "1048576", "local", "yes", "-", rootDir, "on"},
				nodeSpec{ds + "/enc", "filesystem", "1048576", inh, "yes", "available", encDir, "on"},
				nodeSpec{ds + "/dd", "filesystem", "1048576", inh, "yes", "-", dedupDir, "on"},
			),
			"zpool status -j --json-int tiertest": readFixture(t, "zpool-status-j.json"),
			"zdb -C tiertest":                     readFixture(t, "zdb-C.txt"),
		}
	}
	registerFS(t, ds, rootDir)
	registerFS(t, ds+"/enc", encDir)
	env := NewEnv(&zfs.Client{R: zfstest.Plain(&treeRunner{resp: resp()})}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d := config.Dataset{Name: ds, SSDValue: 1 << 20}
	p, err := env.MakePlan(context.Background(), d, []string{ds})
	if err != nil {
		t.Fatal(err)
	}
	if p.Members[0].Tree.Dev == p.Members[len(p.Members)-1].Tree.Dev {
		t.Skip("/dev/shm is on the same filesystem as the temp dir")
	}
	var got []string
	for _, m := range p.Members {
		got = append(got, fmt.Sprintf("%s noP=%v", m.Name, m.NoPhysical))
	}
	for _, s := range p.SkippedMembers {
		got = append(got, s.Name+" "+s.Status+": "+s.Reason)
	}
	want := []string{ds + " noP=false", ds + "/enc noP=true", ds + "/dd refused: dedup=on: zfs rewrite has no effect"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q", got)
	}
	// A refused member is an error, like in check.
	var logs bytes.Buffer
	env.Log = slog.New(slog.NewTextHandler(&logs, nil))
	env.LogPlan(context.Background(), p)
	if w := `level=ERROR msg="tree member skipped" dataset=tiertest/s member=tiertest/s/dd reason="dedup=on: zfs rewrite has no effect"`; !strings.Contains(logs.String(), w) {
		t.Errorf("log lacks %q:\n%s", w, logs.String())
	}
	env.Log = slog.New(slog.NewTextHandler(io.Discard, nil))

	env.Safety.Physical = "on"
	p, err = env.MakePlan(context.Background(), d, []string{ds})
	if err != nil || len(p.Members) != 1 || len(p.SkippedMembers) != 2 || p.SkippedMembers[0].Reason != "encrypted, and rewrite_flags.physical is on" {
		t.Fatalf("physical on: %v %+v", err, p)
	}

	treeProps[ds] = map[string]string{"checksum": "sha256"}
	env.ZFS = &zfs.Client{R: zfstest.Plain(&treeRunner{resp: resp()})}
	if _, err := env.MakePlan(context.Background(), d, []string{ds}); err == nil || IsSkip(err) ||
		!strings.Contains(err.Error(), "tiertest/s: checksum=sha256 with compression=lz4, zfs rewrite has no effect") {
		t.Fatalf("refused root: %v", err)
	}
}

// scriptRunner answers the window commands like okRunner, runs rewrite
// through fn and answers zdb object queries with zdb.
type scriptRunner struct {
	mu      sync.Mutex
	calls   []string
	rewrite func(args []string) error
	zdb     func() string          // the inventory's zdb output
	fail    func(cmd string) error // fails any command (nil: none)
	// hook runs before every command with its context (nil: none); an
	// error fails the command, ok false lets it go on as usual.
	hook func(ctx context.Context, cmd string) error
	// answer gives the output of a command (ok false: as usual).
	answer func(cmd string) (out string, ok bool)
}

func (r *scriptRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := strings.Join(append([]string{name}, args...), " ")
	r.mu.Lock()
	r.calls = append(r.calls, cmd)
	r.mu.Unlock()
	if r.fail != nil {
		if err := r.fail(cmd); err != nil {
			return nil, err
		}
	}
	if r.hook != nil {
		if err := r.hook(ctx, cmd); err != nil {
			return nil, err
		}
	}
	if r.answer != nil {
		if out, ok := r.answer(cmd); ok {
			return []byte(out), nil
		}
	}
	if strings.HasPrefix(cmd, "zfs rewrite") && r.rewrite != nil {
		if err := r.rewrite(args); err != nil {
			return nil, err
		}
		return nil, nil
	}
	return okRunner{}.Run(ctx, name, args...)
}

func (r *scriptRunner) Stream(_ context.Context, fn func(io.Reader) error, name string, args ...string) error {
	r.mu.Lock()
	r.calls = append(r.calls, strings.Join(append([]string{name}, args...), " "))
	r.mu.Unlock()
	if name != "zdb" || r.zdb == nil {
		return errors.New("unexpected stream")
	}
	return fn(strings.NewReader(r.zdb()))
}

func (r *scriptRunner) cmds(prefix string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, c := range r.calls {
		if strings.HasPrefix(c, prefix) {
			out = append(out, c)
		}
	}
	return out
}

// files writes n files of size bytes per directory and returns a plan
// with one member per directory (whole-file moves, all on the SSD).
func scriptPlan(t *testing.T, size int, n int, dirs ...string) *Plan {
	t.Helper()
	p := &Plan{Dataset: config.Dataset{Name: "tank/d"}, Pool: "tank", Mountpoint: dirs[0], Special: map[uint64]bool{1: true}}
	for mi, dir := range dirs {
		for i := 0; i < n; i++ {
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%d.bin", i)), make([]byte, size), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		tree, err := scan.Walk(dir)
		if err != nil {
			t.Fatal(err)
		}
		p.Members = append(p.Members, &Member{Name: fmt.Sprintf("tank/d/m%d", mi), Mountpoint: dir, Below: true, Tree: tree})
		if mi == 0 {
			p.Members[0].Name = "tank/d"
		}
		registerFS(t, p.Members[mi].Name, dir)
		for i := 0; i < n; i++ {
			for _, f := range tree.Files() {
				if f.Paths[0] != fmt.Sprintf("f%d.bin", i) {
					continue
				}
				c := candidate(f, nil)
				c.Member, c.Bytes, c.OnSSD = mi, uint64(size), uint64(size)
				p.Selection.Move = append(p.Selection.Move, c)
			}
		}
	}
	return p
}

func scriptEnv(r zfs.Runner) (*Env, *bytes.Buffer) {
	var logs bytes.Buffer
	env := NewEnv(&zfs.Client{R: zfstest.Plain(r)}, slog.New(slog.NewTextHandler(&logs, nil)))
	env.RecordFiles = true
	env.Now = func() time.Time { return time.Now().Add(time.Hour) } // windows do not see the test files
	env.Sleep = func(context.Context, time.Duration) error { return nil }
	return env, &logs
}

func scriptOpt(maxBytes config.Size) Options {
	ratio := 0.5
	return Options{Batch: config.Batch{MaxBytes: maxBytes, MaxSeconds: 60, MaxOpenRatio: &ratio},
		Flags: rewrite.Flags{Physical: true}, Deadline: time.Now().Add(2 * time.Hour)}
}

// zdbAll answers the inventory with one 1M block on vdev, born at txg
// 1000, for every file of the registered filesystems (scriptPlan).
func zdbAll(vdev int) func() string {
	return func() string { return walkOut(vdev, 1<<20, 1000) }
}

// Encrypted members get no -P, also when their files share a batch with
// files of other members.
func TestMovePhysicalPerMember(t *testing.T) {
	r := &scriptRunner{zdb: zdbAll(0)}
	p := scriptPlan(t, 4096, 2, t.TempDir(), t.TempDir())
	p.Members[1].NoPhysical = true
	env, _ := scriptEnv(r)
	if _, err := env.Move(context.Background(), p, scriptOpt(64<<20)); err != nil {
		t.Fatal(err)
	}
	rw := r.cmds("zfs rewrite")
	m0, m1 := p.Members[0].Mountpoint, p.Members[1].Mountpoint
	// Every member's first file first (headsFirst), then the rest.
	want := []string{
		"zfs rewrite -P " + m0 + "/f0.bin", "zfs rewrite " + m1 + "/f0.bin",
		"zfs rewrite -P " + m0 + "/f1.bin", "zfs rewrite " + m1 + "/f1.bin",
	}
	if !slices.Equal(rw, want) {
		t.Fatalf("rewrites:\n%s", strings.Join(rw, "\n"))
	}
	// One inventory run checks both members.
	if z := r.cmds("zdb"); len(z) != 1 || z[0] != "zdb -bbbbb -L tank" {
		t.Fatalf("no-effect check: %q", z)
	}
}

// Every member's smallest unit comes first, smallest first, so the first
// batch (and its no-effect check, one zdb run of the whole pool) covers
// as many members as fit; the rest keeps its order.
func TestHeadsFirst(t *testing.T) {
	c := []*Candidate{{Member: 0}, {Member: 1}, {Member: 2}}
	u := func(m int, n uint64) unit { return unit{c: c[m], r: &zfs.Range{Length: n}} }
	in := []unit{u(0, 5), u(0, 3), u(0, 4), u(1, 9), u(2, 2), u(1, 7), u(2, 2)}
	var got []string
	for _, x := range headsFirst(in) {
		got = append(got, fmt.Sprintf("%d:%d", x.c.Member, x.bytes()))
	}
	if want := []string{"2:2", "0:3", "1:7", "0:5", "0:4", "1:9", "2:2"}; !slices.Equal(got, want) {
		t.Errorf("got %q", got)
	}
	one := []unit{u(0, 5), u(0, 3)}
	if got := headsFirst(one); got[0].bytes() != 5 {
		t.Error("one member: reordered")
	}
}

// Two members whose files would fill separate batches: with their first
// files in the first batch, one zdb run checks both (before: one per
// batch with a new member).
func TestMoveNoEffectOneRun(t *testing.T) {
	r := &scriptRunner{zdb: zdbAll(0)}
	p := scriptPlan(t, 1<<20, 3, t.TempDir(), t.TempDir())
	env, _ := scriptEnv(r)
	res, err := env.Move(context.Background(), p, scriptOpt(3<<20)) // 3 files per batch
	if err != nil || res.FailedFiles() != 0 || len(res.Windows) != 2 {
		t.Fatalf("err %v failed %d windows %d", err, res.FailedFiles(), len(res.Windows))
	}
	if z := r.cmds("zdb"); len(z) != 1 {
		t.Errorf("zdb runs %q", z)
	}
}

// The no-effect check of the last batch shares the zdb run of the
// correction run (one whole-pool run instead of two); a member it finds
// dead gets no correction.
func TestMoveNoEffectSharesCorrection(t *testing.T) {
	setup := func(vdev int) (*scriptRunner, *Plan, *Env, *bytes.Buffer) {
		r := &scriptRunner{zdb: zdbAll(vdev)}
		p := scriptPlan(t, 1<<20, 2, t.TempDir())
		// f1 is pinned, changed since the plan: read again by the
		// correction run.
		c := p.Selection.Move[1]
		c.Why, c.Recheck = SkipPinned, true
		p.Selection.Move = p.Selection.Move[:1]
		p.Selection.Correct = []Candidate{c}
		env, logs := scriptEnv(r)
		return r, p, env, logs
	}
	// Moved: one zdb run checks f0 and finds f1 on the HDDs.
	r, p, env, logs := setup(0)
	res, err := env.Move(context.Background(), p, scriptOpt(64<<20))
	if err != nil || res.FailedFiles() != 0 || res.Moved.Files != 1 || res.Corrected.Files != 1 {
		t.Fatalf("err %v failed %d moved %d corrected %d\n%s", err, res.FailedFiles(), res.Moved.Files, res.Corrected.Files, logs)
	}
	if z := r.cmds("zdb"); len(z) != 1 {
		t.Errorf("zdb runs %q", z)
	}
	want := []string{"zfs rewrite -P " + p.Mountpoint + "/f0.bin", "zfs rewrite -o 0 -l 1048576 " + p.Mountpoint + "/f1.bin"}
	if rw := r.cmds("zfs rewrite"); !slices.Equal(rw, want) {
		t.Errorf("rewrites %q", rw)
	}

	// No effect: f0 failed, the member dead, f1 not corrected; still
	// one zdb run.
	r, p, env, logs = setup(1)
	res, err = env.Move(context.Background(), p, scriptOpt(64<<20))
	if err != nil || res.MoveFailed.Files != 1 || res.Corrected.Files != 0 {
		t.Fatalf("err %v failed %+v corrected %d", err, res.MoveFailed, res.Corrected.Files)
	}
	if z, rw := r.cmds("zdb"), r.cmds("zfs rewrite"); len(z) != 1 || len(rw) != 1 {
		t.Errorf("zdb %q rewrites %q", z, rw)
	}
	for _, msg := range []string{`level=ERROR msg="zfs rewrite has no effect on tank/d`, `msg="` + noEffectSkipMsg + `"`} {
		if !strings.Contains(logs.String(), msg) {
			t.Errorf("no %s in\n%s", msg, logs)
		}
	}
}

// Between batches the health hook can stop the pool: no further batch,
// no correction run.
func TestMoveHealthStop(t *testing.T) {
	r := &scriptRunner{zdb: zdbAll(0)}
	p := scriptPlan(t, 1<<20, 3, t.TempDir())
	p.Selection.Correct = []Candidate{p.Selection.Move[2]}
	env, _ := scriptEnv(r)
	opt := scriptOpt(1 << 20) // one file per batch
	calls := 0
	opt.Health = func(context.Context) error {
		calls++
		if calls == 2 {
			return &PoolStopError{Pool: "tank", Reason: "pool DEGRADED"}
		}
		return nil
	}
	slept := false
	env.Sleep = func(context.Context, time.Duration) error { slept = true; return nil }
	res, err := env.Move(context.Background(), p, opt)
	if slept {
		t.Error("paused before stopping")
	}
	var ps *PoolStopError
	if !errors.As(err, &ps) || ps.Reason != "pool DEGRADED" || res.Stopped != "pool DEGRADED" || ps.Failed {
		t.Fatalf("err %v stopped %q", err, res.Stopped)
	}
	if rw := r.cmds("zfs rewrite"); len(rw) != 1 || len(res.Windows) != 1 || res.Corrected.Files != 0 {
		t.Fatalf("rewrites %q windows %d corrected %d", rw, len(res.Windows), res.Corrected.Files)
	}
	if res.Files[1].Reason != WhyStopped {
		t.Errorf("files %+v", res.Files)
	}
}

// An I/O error from zfs rewrite stops the batch and the pool; the window
// is closed and the file failed.
func TestMoveIOError(t *testing.T) {
	r := &scriptRunner{rewrite: func(args []string) error {
		return &zfs.CmdError{Cmd: "zfs rewrite", Err: errors.New("exit status 5"), Stderr: "failed to rewrite " + args[len(args)-1] + ": Input/output error"}
	}}
	p := scriptPlan(t, 1<<20, 3, t.TempDir())
	env, _ := scriptEnv(r)
	res, err := env.Move(context.Background(), p, scriptOpt(1<<20))
	var ps *PoolStopError
	if !errors.As(err, &ps) || !ps.Failed || ps.Reason != "I/O error" {
		t.Fatalf("err %v", err)
	}
	if len(r.cmds("zfs rewrite")) != 1 || res.MoveFailed.Files != 1 || res.FailedFiles() != 1 || res.Files[0].Action != ActFailed {
		t.Fatalf("rewrites %q failed %+v files %+v", r.cmds("zfs rewrite"), res.MoveFailed, res.Files)
	}
	if last := r.calls[len(r.calls)-1]; last != "zfs inherit zfs-tierd:window tank/d" {
		t.Fatalf("window not closed last: %q", r.calls)
	}
}

// A file whose blocks stay on the SSD after a rewrite fails with "rewrite
// had no effect"; if no checked file of a member moved, its other files
// are not tried tonight. Only the first batch of a member is checked.
func TestMoveNoEffect(t *testing.T) {
	r := &scriptRunner{zdb: zdbAll(1)} // still on the special vdev
	p := scriptPlan(t, 1<<20, 3, t.TempDir())
	env, logs := scriptEnv(r)
	res, err := env.Move(context.Background(), p, scriptOpt(1<<20))
	if err != nil {
		t.Fatal(err)
	}
	if rw := r.cmds("zfs rewrite"); len(rw) != 1 || len(res.Windows) != 1 {
		t.Fatalf("rewrites %q", rw)
	}
	if res.MoveFailed.Files != 1 || res.NoEffect != 2 || res.FailedFiles() != 3 {
		t.Fatalf("failed %+v noeffect %d", res.MoveFailed, res.NoEffect)
	}
	// Nothing moved.
	if res.Moved != (Tally{}) {
		t.Errorf("moved %+v", res.Moved)
	}
	for _, o := range res.Files {
		if o.Action != ActFailed || o.Reason != WhyNoEffect {
			t.Errorf("outcome %+v", o)
		}
	}
	if !strings.Contains(logs.String(), `level=ERROR msg="zfs rewrite has no effect on tank/d (0 of 1 left the SSD): skipped tonight" fix="zfs-tierd check"`) {
		t.Errorf("log:\n%s", logs.String())
	}

	// Moved: checked once, all files moved.
	r = &scriptRunner{zdb: zdbAll(0)}
	p = scriptPlan(t, 1<<20, 3, t.TempDir())
	env, _ = scriptEnv(r)
	res, err = env.Move(context.Background(), p, scriptOpt(1<<20))
	if err != nil || len(r.cmds("zfs rewrite")) != 3 || len(r.cmds("zdb")) != 1 || res.FailedFiles() != 0 {
		t.Fatalf("err %v rewrites %d zdb %d failed %d", err, len(r.cmds("zfs rewrite")), len(r.cmds("zdb")), res.FailedFiles())
	}
}

// A file with a block-cloned block (clone_shared skip) is rewritten by its
// other ranges, without -C (SKIP_BRT skips whole 16 MiB ranges of the
// vdev), and the no-effect check runs: the cloned block left on the SSD
// is no failure, a range that stayed is.
func TestMoveClonedNoEffect(t *testing.T) {
	const M = 1 << 20
	for _, tc := range []struct {
		name  string
		vdev1 int // vdev of the planned range after the rewrite
		fail  bool
	}{{"moved", 0, false}, {"stuck", 1, true}} {
		t.Run(tc.name, func(t *testing.T) {
			var ino uint64
			r := &scriptRunner{zdb: func() string {
				// Block 0 is cloned and stays on the SSD.
				return bbbbbOut(fakeBlock{"tank/d", ino, 0, 1, M, 1000}, fakeBlock{"tank/d", ino, M, tc.vdev1, M, 1000})
			}}
			p := scriptPlan(t, 2*M, 1, t.TempDir())
			c := &p.Selection.Move[0]
			ino = c.Ino
			c.Ranges, c.Bytes, c.OnSSD = []zfs.Range{{Offset: M, Length: M}}, M, 2*M
			env, _ := scriptEnv(r)
			res, err := env.Move(context.Background(), p, scriptOpt(64*M))
			if err != nil {
				t.Fatal(err)
			}
			want := "zfs rewrite -P -o 1048576 -l 1048576 " + p.Mountpoint + "/f0.bin"
			if rw := r.cmds("zfs rewrite"); !slices.Equal(rw, []string{want}) {
				t.Fatalf("rewrites %q", rw)
			}
			if z := r.cmds("zdb"); len(z) != 1 {
				t.Fatalf("no-effect check: %q", z)
			}
			if failed := res.FailedFiles() == 1 && res.Files[0].Reason == WhyNoEffect; failed != tc.fail || res.FailedFiles() > 1 {
				t.Errorf("failed %d, outcome %+v", res.FailedFiles(), res.Files)
			}
		})
	}
}
