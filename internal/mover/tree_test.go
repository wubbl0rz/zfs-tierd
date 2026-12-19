package mover

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/night"
	"zfs-tierd/internal/zfs"
	"zfs-tierd/internal/zfs/zfstest"
)

// treeRunner answers MakePlan's commands from a table and the window
// commands like okRunner; onRewrite runs on every zfs rewrite.
type treeRunner struct {
	mu        sync.Mutex
	resp      map[string]string
	calls     []string
	onRewrite func(args []string)
	inv       int // inventory runs so far
}

func (r *treeRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := strings.Join(append([]string{name}, args...), " ")
	r.mu.Lock()
	r.calls = append(r.calls, cmd)
	out, ok := r.resp[cmd]
	r.mu.Unlock()
	if ok {
		return []byte(out), nil
	}
	if strings.HasPrefix(cmd, "zfs rewrite") && r.onRewrite != nil {
		r.onRewrite(args)
	}
	return okRunner{}.Run(ctx, name, args...)
}

func (r *treeRunner) Stream(ctx context.Context, fn func(io.Reader) error, name string, args ...string) error {
	cmd := strings.Join(append([]string{name}, args...), " ")
	r.mu.Lock()
	_, known := r.resp[cmd]
	if !known && isInventory(cmd) {
		// The first inventory (the plan): every file of the registered
		// filesystems has one 4K block on the SSD (vdev 1, the special
		// mirror of the recorded pool), born at txg 1. Later ones (no-
		// effect check, correction run): on the HDD (vdev 0), written
		// after the inventory (txg 1000).
		r.inv++
		first := r.inv == 1
		r.calls = append(r.calls, cmd)
		r.mu.Unlock()
		if first {
			return fn(strings.NewReader(walkOut(1, 4096, 1)))
		}
		return fn(strings.NewReader(walkOut(0, 4096, 1000)))
	}
	r.mu.Unlock()
	out, err := r.Run(ctx, name, args...)
	if err != nil {
		return err
	}
	return fn(bytes.NewReader(out))
}

func readFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../zfs/testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

type nodeSpec struct {
	name, typ, ssb, src, mounted, keystatus, mountpoint, canmount string
}

// treeProps overrides properties of treeOut per dataset (checksum,
// compression, dedup, encryptionroot).
var treeProps = map[string]map[string]string{}

func treeProp(name, prop, def string) string {
	if v, ok := treeProps[name][prop]; ok {
		return v
	}
	return def
}

// planPropsCmd is the DatasetProps query of MakePlan.
const planPropsCmd = "zfs get -j -p type,special_small_blocks,mountpoint,zfs-tierd:window "

// planPropsOut answers planPropsCmd for a filesystem mounted at mp.
func planPropsOut(ds, mp string) string {
	return zfstest.DatasetJSON(ds, "type\tfilesystem\t-\nspecial_small_blocks\t1048576\tlocal\nmountpoint\t"+mp+"\tlocal\nzfs-tierd:window\t-\t-\n")
}

func treeOut(nodes ...nodeSpec) string {
	var b strings.Builder
	for _, n := range nodes {
		for _, p := range [][3]string{{"type", n.typ, "-"}, {"guid", treeProp(n.name, "guid", zfstest.GUIDOf(n.name)), "-"}, {"special_small_blocks", n.ssb, n.src}, {"mounted", n.mounted, "-"},
			{"keystatus", n.keystatus, "-"}, {"keyformat", "none", "-"}, {"encryptionroot", treeProp(n.name, "encryptionroot", "-"), "-"},
			{"mountpoint", n.mountpoint, "local"}, {"canmount", n.canmount, "default"}, {"recordsize", "1048576", "default"},
			{"checksum", treeProp(n.name, "checksum", "on"), "default"}, {"compression", treeProp(n.name, "compression", "lz4"), "default"},
			{"dedup", treeProp(n.name, "dedup", "off"), "default"}, {"readonly", treeProp(n.name, "readonly", "off"), "default"},
			{"origin", treeProp(n.name, "origin", "-"), "-"}, {"usedbysnapshots", treeProp(n.name, "usedbysnapshots", "0"), "-"},
			{"receive_resume_token", treeProp(n.name, "receive_resume_token", "-"), "-"}, {"written", treeProp(n.name, "written", "4096"), "-"},
			{"createtxg", treeProp(n.name, "createtxg", "1"), "-"}, {"creation", treeProp(n.name, "creation", "1"), "-"},
			{"acltype", "off", treeProp(n.name, "acltype.source", "default")}, {"xattr", "sa", "default"}, {"atime", "on", "default"},
			{"refquota", treeProp(n.name, "refquota", "0"), "default"}, {"casesensitivity", treeProp(n.name, "casesensitivity", "sensitive"), "-"},
			{"available", treeProp(n.name, "available", "1000000000000"), "-"}, {"used", treeProp(n.name, "used", "4096"), "-"},
			{"quota", treeProp(n.name, "quota", "0"), "default"}, {"referenced", treeProp(n.name, "referenced", "4096"), "-"}} {
			fmt.Fprintf(&b, "%s\t%s\t%s\t%s\n", n.name, p[0], p[1], p[2])
		}
	}
	return zfstest.GetJSON(b.String())
}

func write(t *testing.T, path string, n int) uint64 {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, n), 0o644); err != nil {
		t.Fatal(err)
	}
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		t.Fatal(err)
	}
	return st.Ino
}

// A dataset tree: the root and a member mounted elsewhere (another
// filesystem) are planned and moved together; a member mounted on the
// root's filesystem, a locked one, a canmount=off one and a legacy one are
// skipped with a reason, as is one whose directory scan fails; a member
// with a local special_small_blocks is not part of the tree; zvols with
// special_small_blocks > 0 are reported. Patterns apply relative to the
// root's mountpoint for the root, relative to its own mountpoint for the
// member mounted elsewhere. A file written into the member during a window
// is corrected.
func TestTreePlanAndMove(t *testing.T) {
	rootDir := t.TempDir()
	awayDir, err := os.MkdirTemp("/dev/shm", "tierd-test-")
	if err != nil {
		t.Skipf("no /dev/shm: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(awayDir) })
	var a, b syscall.Stat_t
	syscall.Stat(rootDir, &a)
	syscall.Stat(awayDir, &b)
	if a.Dev == b.Dev {
		t.Skip("/dev/shm is on the same filesystem as the temp dir")
	}

	write(t, filepath.Join(rootDir, "a.bin"), 4096)
	write(t, filepath.Join(rootDir, "x.tmp"), 4096)
	write(t, filepath.Join(rootDir, "keep/q.bin"), 4096)
	write(t, filepath.Join(awayDir, "b.bin"), 4096)
	write(t, filepath.Join(awayDir, "keep/p.bin"), 4096)
	// Below the root on its own filesystem in real life; here the same
	// filesystem: its files are the root's, the member is skipped.
	os.MkdirAll(filepath.Join(rootDir, "shadow"), 0o755)

	const ds = "tiertest/d"
	inh := "inherited from " + ds
	r := &treeRunner{resp: map[string]string{
		planPropsCmd + ds: planPropsOut(ds, rootDir),
		"zfs get -j -p -r -t filesystem,volume " + strings.Join(zfs.TreePropNames, ",") + " " + ds: treeOut(
			nodeSpec{ds, "filesystem", "1048576", "local", "yes", "-", rootDir, "on"},
			nodeSpec{ds + "/away", "filesystem", "1048576", inh, "yes", "-", awayDir, "on"},
			nodeSpec{ds + "/shadow", "filesystem", "1048576", inh, "yes", "-", filepath.Join(rootDir, "shadow"), "on"},
			nodeSpec{ds + "/locked", "filesystem", "1048576", inh, "no", "unavailable", "/x/locked", "on"},
			nodeSpec{ds + "/org", "filesystem", "1048576", inh, "no", "-", "/x/org", "off"},
			nodeSpec{ds + "/legacy", "filesystem", "1048576", inh, "yes", "-", "legacy", "on"},
			nodeSpec{ds + "/gone", "filesystem", "1048576", inh, "yes", "-", filepath.Join(rootDir, "gone"), "on"},
			nodeSpec{ds + "/own", "filesystem", "0", "local", "yes", "-", "/x/own", "on"},
			nodeSpec{ds + "/vm-100-disk-0", "volume", "1048576", inh, "-", "-", "-", "-"},
			nodeSpec{ds + "/vm-101-disk-0", "volume", "0", "local", "-", "-", "-", "-"},
		),
		"zpool status -j --json-int tiertest": readFixture(t, "zpool-status-j.json"),
		"zdb -C tiertest":                     readFixture(t, "zdb-C.txt"),
	}}
	registerFS(t, ds, rootDir)
	registerFS(t, ds+"/away", awayDir)
	var logs bytes.Buffer
	env := NewEnv(&zfs.Client{R: zfstest.Plain(r)}, slog.New(slog.NewTextHandler(&logs, nil)))
	env.RecordFiles = true
	env.Sleep = func(context.Context, time.Duration) error { return nil }
	// Proxmox: a container storage on the root, a VM disk storage too
	// (zvols, warned about as zvols).
	env.PVERoot = t.TempDir()
	if err := os.MkdirAll(filepath.Join(env.PVERoot, "etc/pve"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(env.PVERoot, "etc/pve/storage.cfg"),
		[]byte("zfspool: ct\n\tpool "+ds+"\n\tcontent rootdir\nzfspool: vmz\n\tpool "+ds+"\n\tcontent images\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	offset := time.Hour // the plan runs "later": the files are older than the inventory
	env.Now = func() time.Time { return time.Now().Add(offset) }
	d := config.Dataset{Name: ds, SSDValue: 1 << 20, Rules: config.Rules{Pinned: []string{"keep/**", "*.tmp"}}}

	// Overlap: a configured child inside the tree is refused.
	if _, err := env.MakePlan(context.Background(), d, []string{ds, ds + "/away"}); err == nil ||
		!strings.Contains(err.Error(), "overlapping datasets: tiertest/d/away in the tree of tiertest/d") {
		t.Fatalf("overlap: %v", err)
	}
	// A child with its own special_small_blocks is not part of the tree.
	p, err := env.MakePlan(context.Background(), d, []string{ds, ds + "/own"})
	if err != nil {
		t.Fatal(err)
	}
	var members []string
	for _, m := range p.Members {
		members = append(members, fmt.Sprintf("%s base=%q below=%v", m.Name, m.Base, m.Below))
	}
	if want := []string{ds + ` base="" below=true`, ds + `/away base="" below=false`}; !slices.Equal(members, want) {
		t.Errorf("members %q", members)
	}
	var skipped []string
	for _, s := range p.SkippedMembers {
		skipped = append(skipped, s.Name+": "+s.Reason)
	}
	sort.Strings(skipped)
	want := []string{
		// The scan of one member failed: only it is left out.
		ds + "/gone: directory scan failed: stat " + filepath.Join(rootDir, "gone") + ": no such file or directory",
		ds + "/legacy: " + LegacyReason, // mounted nowhere (no mount table in unit tests)
		ds + "/locked: locked",
		ds + "/org: not mounted (canmount=off)",
		ds + "/shadow: mountpoint " + filepath.Join(rootDir, "shadow") + " shows the files of " + ds,
	}
	if !slices.Equal(skipped, want) {
		t.Errorf("skipped members:\n%s", strings.Join(skipped, "\n"))
	}
	if !slices.Equal(p.Volumes, []string{ds + "/vm-100-disk-0"}) {
		t.Errorf("volumes %v", p.Volumes)
	}
	var moves []string
	for _, c := range p.Selection.Move {
		moves = append(moves, c.shown()+" -> "+p.Abs(&c))
	}
	sort.Strings(moves)
	wantMoves := []string{
		"a.bin -> " + filepath.Join(rootDir, "a.bin"),
		ds + "/away:b.bin -> " + filepath.Join(awayDir, "b.bin"),
	}
	if !slices.Equal(moves, wantMoves) {
		t.Errorf("moves %q", moves)
	}
	if p.Selection.SkippedTally(SkipPinned).Files != 3 {
		t.Errorf("skipped %+v", p.Selection.Skipped)
	}

	env.LogPlan(context.Background(), p)
	for _, w := range []string{`msg=plan dataset=tiertest/d members=2`, `level=WARN msg="tree member skipped" dataset=tiertest/d member=tiertest/d/locked`,
		`level=WARN msg="zvols stay on the SSD" dataset=tiertest/d count=1 zvols=tiertest/d/vm-100-disk-0 fix=`,
		`level=WARN msg="` + GuestStorageMsg + `" dataset=tiertest/d storage=ct type=zfspool pool=tiertest/d` + "\n"} {
		if !strings.Contains(logs.String(), w) {
			t.Errorf("log lacks %q:\n%s", w, logs.String())
		}
	}
	if strings.Contains(logs.String(), "storage=vmz") {
		t.Errorf("VM disk storage warned:\n%s", logs.String())
	}
	if strings.Contains(logs.String(), "level=WARN msg=\"tree member skipped\" dataset=tiertest/d member=tiertest/d/org") {
		t.Errorf("canmount=off member warned:\n%s", logs.String())
	}

	// Move: one window for both members; a foreign write into the member
	// during the window is corrected.
	offset = 0
	// The test files were written just now: without the tolerance only
	// late.bin lies in the window.
	// (Coarse file timestamps may lag the clock a little.)
	ctimeTolerance = 100 * time.Millisecond
	time.Sleep(300 * time.Millisecond)
	defer func() { ctimeTolerance = 10 * time.Second }()
	late := filepath.Join(awayDir, "sub/late.bin")
	var once sync.Once
	r.onRewrite = func([]string) { once.Do(func() { write(t, late, 100) }) }
	ratio := 0.5
	res, err := env.Move(context.Background(), p, Options{Batch: config.Batch{MaxBytes: 64 << 20, MaxSeconds: 60, MaxOpenRatio: &ratio},
		Deadline: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Windows) != 1 || res.Moved.Files != 2 || res.Corrected.Files != 1 {
		t.Errorf("windows %d moved %d corrected %d", len(res.Windows), res.Moved.Files, res.Corrected.Files)
	}
	var rewrites []string
	for _, c := range r.calls {
		if strings.HasPrefix(c, "zfs rewrite") {
			rewrites = append(rewrites, c)
		}
	}
	rwA, rwB := "zfs rewrite "+filepath.Join(rootDir, "a.bin"), "zfs rewrite "+filepath.Join(awayDir, "b.bin")
	if len(rewrites) != 3 || !(rewrites[0] == rwA && rewrites[1] == rwB || rewrites[0] == rwB && rewrites[1] == rwA) ||
		rewrites[2] != "zfs rewrite -o 0 -l 100 "+late {
		t.Errorf("rewrites:\n%s", strings.Join(rewrites, "\n"))
	}
	found := false
	for _, o := range res.Files {
		if o.Rel == ds+"/away:sub/late.bin" && o.Action == ActCorrected && o.Reason == WhyWindow {
			found = true
		}
	}
	if !found {
		t.Errorf("late.bin not corrected: %+v", res.Files)
	}
	// Window on the root only: the members follow by inheritance.
	for _, c := range r.calls {
		if strings.HasPrefix(c, "zfs set") && !strings.HasPrefix(c, "zfs set "+zfs.PropPending) && !strings.HasSuffix(c, " "+ds) {
			t.Errorf("window set on a member: %s", c)
		}
	}
}

// Patterns of a member mounted below the root see its path below the
// root's mountpoint.
func TestSelectMemberBase(t *testing.T) {
	in := input(config.Rules{Pinned: []string{"ct/keep/**", "ct/*.log"}}, nil, map[uint64]fileSpec{
		1: {paths: []string{"keep/a.bin"}, size: M, ext: []zfs.Extent{ssd(0, M)}},
		2: {paths: []string{"x.log"}, size: M, ext: []zfs.Extent{ssd(0, M)}},
		3: {paths: []string{"y.bin"}, size: M, ext: []zfs.Extent{ssd(0, M)}},
	})
	m := &Member{Name: "tank/d/ct", Base: "ct", Below: true}
	in.Member, in.Base, in.Show, in.Record = 1, "ct", m.Show, true
	s := Select(in)
	if len(s.Move) != 1 || s.Move[0].shown() != "ct/y.bin" || s.Move[0].Member != 1 || s.Move[0].rel() != "y.bin" {
		t.Fatalf("move %+v", s.Move)
	}
	if s.SkippedTally(SkipPinned).Files != 2 {
		t.Errorf("skipped %+v", s.Skipped)
	}
	if s.SkippedFiles[0].Rel != "ct/keep/a.bin" {
		t.Errorf("skipped files %+v", s.SkippedFiles)
	}
}

func TestBelow(t *testing.T) {
	for _, tc := range []struct {
		root, mp, base string
		below          bool
	}{
		{"/tank/d", "/tank/d", "", true},
		{"/tank/d", "/tank/d/a/b", "a/b", true},
		{"/tank/d", "/tank/data", "", false},
		{"/tank/d", "/srv/x", "", false},
		{"/", "/srv/x", "srv/x", true},
		{"none", "/srv/x", "", false},
	} {
		if base, below := below(tc.root, tc.mp); base != tc.base || below != tc.below {
			t.Errorf("%s %s: %q %v", tc.root, tc.mp, base, below)
		}
	}
}

// One inventory per pool: MakePlan for the first dataset of a
// pool scans and inventories the other datasets of the pool too (one zdb
// run); their plans wait, the selection is made when they are asked
// for. A dataset of another pool gets its own run.
func TestMakePlanOneInventoryPerPool(t *testing.T) {
	dirs := map[string]string{}
	resp := map[string]string{
		"zpool status -j --json-int tiertest": readFixture(t, "zpool-status-j.json"),
		"zdb -C tiertest":                     readFixture(t, "zdb-C.txt"),
	}
	var ds []config.Dataset
	for _, name := range []string{"tiertest/a", "tiertest/b", "tiertest/off"} {
		dir := t.TempDir()
		dirs[name] = dir
		write(t, filepath.Join(dir, "f.bin"), 4096)
		registerFS(t, name, dir)
		resp[planPropsCmd+name] = planPropsOut(name, dir)
		resp["zfs get -j -p -r -t filesystem,volume "+strings.Join(zfs.TreePropNames, ",")+" "+name] = treeOut(
			nodeSpec{name, "filesystem", "1048576", "local", "yes", "-", dir, "on"})
		d := config.Dataset{Name: name, SSDValue: 1 << 20}
		if name == "tiertest/off" {
			d.Enabled = new(bool)
		}
		ds = append(ds, d)
	}
	r := &treeRunner{resp: resp}
	env := NewEnv(&zfs.Client{R: zfstest.Plain(r)}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	env.Now = func() time.Time { return time.Now().Add(time.Hour) }
	env.Datasets = ds
	names := []string{"tiertest/a", "tiertest/b", "tiertest/off"}
	scans := func() (n int) {
		for _, c := range r.calls {
			if strings.HasPrefix(c, "zfs get -j -p -r -t filesystem,volume") {
				n++
			}
		}
		return n
	}
	pa, err := env.MakePlan(context.Background(), ds[0], names)
	if err != nil {
		t.Fatal(err)
	}
	if r.inv != 1 || scans() != 2 || len(pa.Selection.Move) != 1 {
		t.Fatalf("a: %d inventories, %d trees, moves %+v", r.inv, scans(), pa.Selection.Move)
	}
	pb, err := env.MakePlan(context.Background(), ds[1], names)
	if err != nil {
		t.Fatal(err)
	}
	if r.inv != 1 || scans() != 2 || len(pb.Selection.Move) != 1 || pb.Mountpoint != dirs["tiertest/b"] {
		t.Fatalf("b: %d inventories, %d trees, moves %+v", r.inv, scans(), pb.Selection.Move)
	}
	// Asked again (another run with the same Env): planned anew.
	if _, err := env.MakePlan(context.Background(), ds[1], names); err != nil || r.inv != 2 {
		t.Fatalf("again: %v, %d inventories", err, r.inv)
	}
}

// rules.clone_shared per dataset in one pool (one inventory, one block
// reference table): tiertest/a (move) rewrites its block-cloned file and
// counts it as copied apart, tiertest/b (skip) keeps it on the SSD
// (block_cloned). Each plan logs the note of its own setting.
func TestMakePlanCloneSharedPerDataset(t *testing.T) {
	resp := map[string]string{
		"zpool status -j --json-int tiertest":                    readFixture(t, "zpool-status-j.json"),
		"zdb -C tiertest":                                        readFixture(t, "zdb-C.txt"),
		"zpool get -Hp -o value bcloneused,bclonesaved tiertest": "4096\n4096\n",
		// Every fake block is at <1:1000>: all of them are cloned.
		"zdb -TTTT tiertest":                     "BRT: used 4K\nDVA REFCNT\n1:1000 2\n",
		"zpool status -D -j --json-int tiertest": `{"pools":{"tiertest":{"name":"tiertest"}}}`,
	}
	modes := map[string]string{"tiertest/a": config.CloneMove, "tiertest/b": config.CloneSkip}
	var ds []config.Dataset
	for _, name := range []string{"tiertest/a", "tiertest/b"} {
		dir := t.TempDir()
		write(t, filepath.Join(dir, "f.bin"), 4096)
		registerFS(t, name, dir)
		resp[planPropsCmd+name] = planPropsOut(name, dir)
		resp["zfs get -j -p -r -t filesystem,volume "+strings.Join(zfs.TreePropNames, ",")+" "+name] = treeOut(
			nodeSpec{name, "filesystem", "1048576", "local", "yes", "-", dir, "on"})
		ds = append(ds, config.Dataset{Name: name, SSDValue: 1 << 20, Rules: config.Rules{CloneShared: modes[name]}})
	}
	r := &treeRunner{resp: resp}
	var buf bytes.Buffer
	env := NewEnv(&zfs.Client{R: zfstest.Plain(r)}, slog.New(slog.NewTextHandler(&buf, nil)))
	env.Now = func() time.Time { return time.Now().Add(time.Hour) }
	env.Datasets = ds
	names := []string{"tiertest/a", "tiertest/b"}
	pa, err := env.MakePlan(context.Background(), ds[0], names)
	if err != nil {
		t.Fatal(err)
	}
	if s := pa.Selection; len(s.Move) != 1 || s.Move[0].Cloned != 4096 || s.SkippedTally(SkipBlockCloned).Files != 0 {
		t.Errorf("a (move): moves %+v skipped %+v", s.Move, s.Skipped)
	}
	pb, err := env.MakePlan(context.Background(), ds[1], names)
	if err != nil {
		t.Fatal(err)
	}
	if s := pb.Selection; len(s.Move) != 0 || s.SkippedTally(SkipBlockCloned).Files != 1 {
		t.Errorf("b (skip): moves %+v skipped %+v", s.Move, s.Skipped)
	}
	if r.inv != 1 || !slices.ContainsFunc(r.calls, func(c string) bool { return strings.HasPrefix(c, "zdb -TTTT") }) {
		t.Errorf("%d inventories, calls %q", r.inv, r.calls)
	}
	env.LogPlan(context.Background(), pa)
	env.LogPlan(context.Background(), pb)
	log := buf.String()
	for _, w := range []string{
		`msg="` + BcloneMsg + `" pool=tiertest dataset=tiertest/a`,
		`msg="` + BcloneKeptMsg + `" pool=tiertest dataset=tiertest/b`,
		`msg="` + ClonedPlanMsg + `" dataset=tiertest/a`,
	} {
		if !strings.Contains(log, w) {
			t.Errorf("log lacks %s:\n%s", w, log)
		}
	}
	if strings.Contains(log, `msg="`+ClonedPlanMsg+`" dataset=tiertest/b`) {
		t.Errorf("b copies clones apart:\n%s", log)
	}
}

// A member recorded for a pending marker correction is left out of the
// plans that move (the correction would pull back what they move) until
// its record is gone.
func TestPlanHoldsMarkedMember(t *testing.T) {
	const name = "tiertest/a"
	dir := t.TempDir()
	write(t, filepath.Join(dir, "f.bin"), 4096)
	registerFS(t, name, dir)
	r := &treeRunner{resp: map[string]string{
		"zpool status -j --json-int tiertest": readFixture(t, "zpool-status-j.json"),
		"zdb -C tiertest":                     readFixture(t, "zdb-C.txt"),
		planPropsCmd + name:                   planPropsOut(name, dir),
		"zfs get -j -p -r -t filesystem,volume " + strings.Join(zfs.TreePropNames, ",") + " " + name: treeOut(
			nodeSpec{name, "filesystem", "1048576", "local", "yes", "-", dir, "on"}),
	}}
	env := NewEnv(&zfs.Client{R: zfstest.Plain(r)}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	env.Now = func() time.Time { return time.Now().Add(time.Hour) }
	env.StateDir = t.TempDir()
	d := config.Dataset{Name: name, SSDValue: 1 << 20}
	guid, _ := strconv.ParseUint(zfstest.GUIDOf(name), 10, 64)
	away := night.AwayStore{Dir: env.StateDir}
	if _, err := away.Mark([]night.Away{{Pool: "tiertest", PoolGUID: 1, Dataset: name, GUID: guid, Txg: 5, Started: time.Unix(1, 0)}}); err != nil {
		t.Fatal(err)
	}
	_, err := env.MakePlan(context.Background(), d, []string{name})
	if !IsSkip(err) || SkipStatus(err) != "pending" {
		t.Fatalf("recorded: %v", err)
	}
	if err := away.Drop([]uint64{guid}); err != nil {
		t.Fatal(err)
	}
	p, err := env.MakePlan(context.Background(), d, []string{name})
	if err != nil || len(p.Selection.Move) != 1 {
		t.Fatalf("record gone: %v", err)
	}
}
