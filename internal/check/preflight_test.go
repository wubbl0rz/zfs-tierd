package check

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"syscall"
	"testing"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/zfs"
	"zfs-tierd/internal/zfs/zfstest"
)

// runLogs are the warnings and errors of check the runs log themselves,
// in their own words, so Preflight leaves them out. Every test that runs
// check (run) fails on a warning or error that is neither here nor
// logged by the runs' preflight (Preflight, SpecialAdvice): whatever
// check reports, the runs log (STYLE.md). The first entry whose msg is
// part of the finding counts; a level, if set, must be the finding's
// (the runs log it at that level too).
type runLog struct {
	msg, where string
	level      string
}

var runLogs = []runLog{
	// ZFS version and self-tests: logUnusable, selfTest.
	{"cannot determine the ZFS version", "logUnusable", ""},
	{"too old", "logUnusable", ""},
	{scan.CapsMsg, "selfTest", ""},
	{scan.FownerMsg, "selfTest", ""},
	{scan.BlindMsg, "selfTest", ""},
	{scan.Openat2Msg, "selfTest", ""},
	{scan.SendBlindMsg, "selfTest", ""},
	{config.OffMsg, "tieringOff", ""},
	// The pool and its health: startRun (UnreachablePools) and
	// guard.enter ("pool skipped tonight" with the reason and fix).
	{"pool not imported", "UnreachablePools, guard.enter", ""},
	{"cannot query pool", "guard.enter", ""},
	{"cannot read pool health", "guard.enter", ""},
	{"pool health state unreadable", "newGuard", ""},
	{": skipped until ONLINE", "guard.enter", ""},
	{"running: pool skipped until done", "guard.enter", ""},
	{"pool has a checkpoint", "guard.enter", ""},
	{", up since the last run", "guard.enter", ""},
	// The plan: its errors and skips (logPlanError, "dataset skipped",
	// "tree member skipped") and LogPlan.
	{"no special vdev", "planMembers", ""},
	{"cannot read vdev layout", "planMembers", ""},
	{"dataset does not exist", "planMembers", ""},
	{"cannot read dataset properties", "planMembers", ""},
	{"not a filesystem", "planMembers", ""},
	{"cannot read the dataset tree", "planMembers", ""},
	{"cannot read the tree's snapshots", "planMembers", ""},
	{"locked, skipped", "planMembers", ""},
	{"not mounted, skipped", "planMembers", ""},
	{TemporaryReadonlyMsg, "planMembers", ""},
	{mover.ReadonlyReason + ", skipped", "planMembers", ""},
	{"zfs receive", "planMembers (replication target)", ""},
	{", skipped", "planMembers: tree member skipped", ""},
	{"overlap", "planMembers (OverlapError)", ""},
	{mover.ZvolMsg, "LogPlan", ""},
	{mover.GuestStorageMsg, "LogPlan", ""},
	{"zfs rewrite has no effect", "planMembers (Safety.Refuse), LogPlan", "ERROR"},
	{"rewrite_flags.physical is on", "planMembers (Safety.Refuse), LogPlan", "ERROR"},
	{"zdb ", "planInventory", ""},
	{"cannot read the size of the dedup table", "noteZdbExtra", ""},
	{"bcloneused", "planInventory (block reference table unreadable)", ""},
	{"block reference table", "planInventory", ""},
	{mover.OpenLongMsg, "trackOpen", ""},
	{"open files state unreadable", "trackOpen", ""},
	// Windows, received journals, correction markers, unfinished
	// nights: recovery at the start, reportUnclosed, reportReceived,
	// reportMarkers, correctMarked, correctPending.
	// Unclosed.Level: an error only for a window zfs-tierd knows as its
	// own; anyone allowed to set user properties can write the others.
	{zfs.OtherPoolWindowMsg, "RecoverWindows, reportUnclosed (LogUnclosed)", "ERROR"},
	{zfs.OutsideWindowMsg, "RecoverWindows, reportUnclosed (LogUnclosed)", "ERROR"},
	{zfs.InvalidJournalMsg, "RecoverWindows (LogUnclosed)", "ERROR"},
	{zfs.ForeignWindowMsg, "RecoverWindows, reportUnclosed (LogUnclosed)", "WARN"},
	{"window", "RecoverWindows, reportUnclosed", ""},
	{zfs.ReceivedMsg, "reportReceived", ""},
	{"correction", "reportMarkers, correctMarked", ""},
	{mover.MarkerReguidMsg, "reportMarkers, correctMarked", ""},
	{"night", "correctPending, dryRunWith", ""},
}

// The RAIDZ and ashift findings are for the setup only: nothing fixes
// them once the special vdev is in, and ashift needs zdb -C.
var setupOnly = []string{"pool has a RAIDZ vdev", "ashift "}

// answered runs only the commands f answers and fails the others: the
// preflight must not stop a test on a command check did not run.
type answered struct{ f *zfstest.Fake }

func (a answered) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if name != "zdb" && !a.f.Responses()[strings.Join(append([]string{name}, args...), " ")] {
		return nil, errors.New("not answered")
	}
	return a.f.Run(ctx, name, args...)
}

func (a answered) Stream(ctx context.Context, fn func(io.Reader) error, name string, args ...string) error {
	return errors.New("not answered")
}

// runLogged reports whether the runs log finding fd themselves
// (runLogs), and fails t if at another level than the table says.
func runLogged(t *testing.T, fd Finding) bool {
	t.Helper()
	i := slices.IndexFunc(runLogs, func(l runLog) bool { return strings.Contains(fd.Msg, l.msg) })
	if i < 0 {
		return false
	}
	if l := runLogs[i]; l.level != "" && l.level != fd.Level.String() {
		t.Errorf("check reports %v %q, the runs log it at %s (%s)", fd.Level, fd.Msg, l.level, l.where)
	}
	return true
}

// checkRunLogged fails t for every warning and error of r (check with f, c
// and e) that the runs do not log.
func checkRunLogged(t *testing.T, f *zfstest.Fake, c *config.Config, e Env, r *Report) {
	t.Helper()
	calls := len(f.Calls)
	defer func() { f.Calls = f.Calls[:calls] }()
	client := &zfs.Client{R: answered{f}}
	pf := Preflight(context.Background(), client, c, e)
	var advice []Finding
	for pool := range c.Pools() {
		if vs, err := client.PoolVdevs(context.Background(), pool); err == nil && zfs.HasSpecial(vs) {
			advice = append(advice, SpecialAdvice(context.Background(), client, pool, vs, e, c)...)
		}
	}
	disabled := func(scope string) bool {
		for _, d := range c.Datasets {
			if !d.IsEnabled() && (scope == d.Name || strings.HasPrefix(scope, d.Name+"/")) {
				return true
			}
		}
		return false
	}
	for _, fd := range r.Findings {
		if fd.Level < slog.LevelWarn || disabled(fd.Scope) {
			continue
		}
		if slices.ContainsFunc(pf, func(p Finding) bool {
			return p.Level == fd.Level && p.Scope == fd.Scope && p.Msg == fd.Msg && slices.Equal(p.Fix, fd.Fix)
		}) || slices.ContainsFunc(advice, func(a Finding) bool { return a.Msg == fd.Msg }) ||
			runLogged(t, fd) ||
			slices.ContainsFunc(setupOnly, func(s string) bool { return strings.Contains(fd.Msg, s) }) {
			continue
		}
		t.Errorf("check reports %v %q (%s), the runs do not log it: add it to Preflight", fd.Level, fd.Msg, fd.Scope)
	}
	for _, p := range pf {
		if slices.ContainsFunc(runLogs, func(l runLog) bool { return strings.Contains(p.Msg, l.msg) }) {
			t.Errorf("Preflight logs %q, the run logs it too", p.Msg)
		}
	}
}

// TestPreflight: special_small_blocks 1M against ssd_value 16M, the
// feature, the fill and errors that do not stop the run; nothing of a
// disabled dataset and no zdb.
func TestPreflight(t *testing.T) {
	f := healthy(t)
	onProps(f, "tiertest/data", props("1048576", "1048576", "-", "-"))
	f.On("zpool get -H -o value feature@physical_rewrite tiertest", "disabled\n")
	f.On("zpool status -j --json-int tiertest", status(t, func(p map[string]any) { hddLeaf(p)["checksum_errors"] = 3 }))
	c := cfg(t, "datasets:\n  - name: tiertest/data\n    ssd_value: 16M\n  - name: tiertest/off\n    enabled: false\n")
	e := env
	e.ModuleParam = func(string) (string, error) { return "99", nil } // data limit 1%: full
	got := map[string]string{}
	for _, fd := range Preflight(context.Background(), &zfs.Client{R: f}, c, e) {
		got[fd.Msg] = fd.Level.String() + " " + fd.Scope + " " + strings.Join(fd.Fix, "; ")
	}
	for msg, want := range map[string]string{
		"special_small_blocks is 1M, config says 16M": "WARN tiertest/data zfs set special_small_blocks=16M tiertest/data",
		"feature physical_rewrite disabled: moves enlarge incremental sends": "WARN tiertest " +
			"zpool set feature@physical_rewrite=enabled tiertest   # irreversible: older ZFS cannot import",
		"pool has errors (hdd1.img checksum 3)": "WARN tiertest zpool status -v tiertest; zpool clear tiertest   # after fixing the cause",
	} {
		if got[msg] != want {
			t.Errorf("%q: %q, want %q", msg, got[msg], want)
		}
	}
	fill := 0
	for m := range got {
		if strings.HasPrefix(m, "SSD at ") && strings.HasSuffix(m, "% of its data limit: new writes go to the HDDs") {
			fill++
		}
	}
	if fill != 1 {
		t.Errorf("no fill warning: %v", got)
	}
	if len(got) != 4 {
		t.Errorf("findings: %v", got)
	}
	// Nothing of the disabled dataset, no zdb.
	for _, call := range f.Calls {
		if strings.Contains(call, "tiertest/off") || strings.HasPrefix(call, "zdb") {
			t.Errorf("unexpected call %s", call)
		}
	}
}

// A recordsize above ssd_value, on the root and a tree member: check and
// the runs (run checks that) report both.
func TestRecordsizeAboveSSDValue(t *testing.T) {
	f := healthy(t)
	onTree(f, "tiertest/data", treeNode{"tiertest/data", "filesystem", "1048576", "local", "yes", "-"},
		treeNode{"tiertest/data/a", "filesystem", "1048576", "inherited from tiertest/data", "yes", "-"})
	r := run(t, f, cfg(t, "datasets:\n  - name: tiertest/data\n    ssd_value: 512K\n"))
	for _, msg := range []string{
		"special_small_blocks is 1M, config says 512K",
		"recordsize 1M of tiertest/data above ssd_value 512K: its blocks go to the HDDs",
		"recordsize 1M of tiertest/data/a above ssd_value 512K: its blocks go to the HDDs",
	} {
		if fd := find(r, msg); fd == nil || fd.Level != slog.LevelWarn {
			t.Errorf("%q missing:\n%s", msg, dump(r))
		}
	}
}

// A state directory the runs cannot write: check reports an error with
// the fix of the run's "cannot save the night state", and the runs log
// it at their start (Preflight), the dry run too.
func TestStateDirNotWritable(t *testing.T) {
	f := healthy(t)
	c := cfg(t, "datasets:\n  - name: tiertest/data\n")
	c.StateDir = "/var/lib/zfs-tierd"
	e := env
	e.StateWrite = func(dir string) (string, error) { return "/var/lib", syscall.EROFS }
	const fix = "df -h /var/lib; lsattr -d /var/lib   # full or immutable?"
	r := runEnv(t, f, c, e)
	if fd := find(r, mover.StateDirMsg); fd == nil || fd.Level != slog.LevelError || !slices.Equal(fd.Fix, []string{fix}) {
		t.Errorf("check:\n%s", dump(r))
	}
	pf := Preflight(context.Background(), &zfs.Client{R: f}, c, e)
	if !slices.ContainsFunc(pf, func(fd Finding) bool {
		return fd.Msg == mover.StateDirMsg && fd.Level == slog.LevelError && slices.Equal(fd.Fix, []string{fix})
	}) {
		t.Errorf("preflight: %v", pf)
	}
	// Writable: nothing.
	e.StateWrite = func(dir string) (string, error) { return dir, nil }
	if fd := find(runEnv(t, f, c, e), mover.StateDirMsg); fd != nil {
		t.Errorf("writable: %v", fd)
	}
}
