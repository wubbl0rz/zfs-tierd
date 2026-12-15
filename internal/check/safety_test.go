package check

import (
	"encoding/json"
	"log/slog"
	"os"
	"strings"
	"testing"

	"zfs-tierd/internal/health"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/zfs"
	"zfs-tierd/internal/zfs/zfstest"
)

// status returns the recorded zpool status -j of tiertest after edit
// changed the pool object.
func status(t *testing.T, edit func(pool map[string]any)) string {
	t.Helper()
	var js map[string]any
	dec := json.NewDecoder(strings.NewReader(fixture(t, "zpool-status-j.json")))
	dec.UseNumber() // GUIDs do not fit a float64
	if err := dec.Decode(&js); err != nil {
		t.Fatal(err)
	}
	edit(js["pools"].(map[string]any)["tiertest"].(map[string]any))
	b, err := json.Marshal(js)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// hddLeaf is the HDD file vdev of the recorded tiertest pool.
func hddLeaf(pool map[string]any) map[string]any {
	root := pool["vdevs"].(map[string]any)["tiertest"].(map[string]any)
	return root["vdevs"].(map[string]any)["/var/tmp/tiertest/hdd1.img"].(map[string]any)
}

func TestPoolHealthFindings(t *testing.T) {
	for name, tc := range map[string]struct {
		edit    func(map[string]any)
		want    string
		fix     string
		noIssue bool
	}{
		"degraded": {edit: func(p map[string]any) { p["state"] = "DEGRADED" },
			want: "pool is DEGRADED: the mover leaves it alone until it is ONLINE again", fix: "zpool status -v tiertest"},
		// zfs get leaves a suspended pool out; check says so.
		"suspended": {edit: func(p map[string]any) { p["state"] = "SUSPENDED" },
			want: "pool is SUSPENDED: the mover leaves it alone until it is ONLINE again; open tiering windows on it can't be seen, recover closes them once the pool is back",
			fix:  "zpool status -v tiertest"},
		"scrub": {edit: func(p map[string]any) {
			p["scan_stats"] = map[string]any{"function": "SCRUB", "state": "SCANNING", "scrub_pause": 0}
		}, want: "a scrub is running: the mover leaves the pool alone until it is done", fix: "zpool status tiertest"},
		"resilver": {edit: func(p map[string]any) {
			p["scan_stats"] = map[string]any{"function": "RESILVER", "state": "SCANNING", "scrub_pause": 0}
		}, want: "a resilver is running"},
		"paused scrub": {edit: func(p map[string]any) {
			p["scan_stats"] = map[string]any{"function": "SCRUB", "state": "SCANNING", "scrub_pause": 1796410121}
		}, noIssue: true},
		"errors": {edit: func(p map[string]any) { hddLeaf(p)["checksum_errors"] = 3 },
			want: "pool has errors (hdd1.img checksum 3)", fix: "zpool status -v tiertest"},
	} {
		f := healthy(t)
		f.On("zpool status -j --json-int tiertest", status(t, tc.edit))
		r := run(t, f, cfg(t, "datasets:\n  - name: tiertest/data\n"))
		if tc.noIssue {
			if r.Warnings() != 0 || find(r, "pool health ok") == nil {
				t.Errorf("%s: expected no warning:\n%s", name, dump(r))
			}
			continue
		}
		g := find(r, tc.want)
		if g == nil || g.Level != slog.LevelWarn || r.Errors() != 0 {
			t.Errorf("%s: want warning %q:\n%s", name, tc.want, dump(r))
			continue
		}
		if tc.fix != "" && (len(g.Fix) == 0 || !strings.HasPrefix(g.Fix[0], tc.fix)) {
			t.Errorf("%s: fix %v", name, g.Fix)
		}
	}
}

func TestPoolErrorsAboveBaseline(t *testing.T) {
	dir := t.TempDir()
	c := cfg(t, "datasets:\n  - name: tiertest/data\n")
	c.StateDir = dir
	clean, err := zfs.ParsePoolHealth([]byte(fixture(t, "zpool-status-j.json")), "tiertest")
	if err != nil {
		t.Fatal(err)
	}
	st := &health.State{Pools: map[string]zfs.HealthCounters{"tiertest": clean.Counters()}}
	if err := st.Save(health.Path(c.StateDir)); err != nil {
		t.Fatal(err)
	}
	f := healthy(t)
	f.On("zpool status -j --json-int tiertest", status(t, func(p map[string]any) { hddLeaf(p)["read_errors"] = 2 }))
	r := run(t, f, c)
	g := find(r, "went up since the last run (hdd1.img read 0→2), the mover leaves the pool alone")
	if g == nil || g.Level != slog.LevelWarn {
		t.Fatalf("got:\n%s", dump(r))
	}
	if len(g.Fix) != 2 || !strings.HasPrefix(g.Fix[1], "zpool clear tiertest") {
		t.Fatalf("fix %v", g.Fix)
	}
	if b, _ := os.ReadFile(health.Path(c.StateDir)); !strings.Contains(string(b), `"read": 0`) {
		t.Fatalf("check must not change the state file:\n%s", b)
	}
}

// safetyFake is healthy with the tree of tiertest/data (root and child)
// carrying props.
func safetyFake(t *testing.T, version string, props map[string]map[string]string) *zfstest.Fake {
	t.Cleanup(func() { nodeProps = map[string]map[string]string{} })
	nodeProps = props
	f := healthy(t)
	if version != "" {
		f.On("zfs version", "zfs-"+version+"-1\nzfs-kmod-"+version+"-1\n")
	}
	onTree(f, "tiertest/data",
		treeNode{"tiertest/data", "filesystem", "1048576", "local", "yes", "available"},
		treeNode{"tiertest/data/child", "filesystem", "1048576", "inherited from tiertest/data", "yes", "available"})
	return f
}

func TestRewriteNoEffect(t *testing.T) {
	// Root with a nopwrite checksum: error, no zdb probe.
	f := safetyFake(t, "", map[string]map[string]string{"tiertest/data": {"checksum": "sha256"}})
	r := run(t, f, cfg(t, "datasets:\n  - name: tiertest/data\n"))
	g := find(r, "zfs rewrite has no effect on tiertest/data: checksum=sha256 with compression=lz4")
	if g == nil || g.Level != slog.LevelError || !strings.HasPrefix(g.Fix[0], "zfs set checksum=on tiertest/data") {
		t.Fatalf("got:\n%s", dump(r))
	}
	if find(r, "zdb inventory probe ok") != nil {
		t.Error("refused dataset probed")
	}
	if row := r.Rows[1]; row.Status != "error" {
		t.Errorf("row %+v", row)
	}
	// A dedup child: error naming the member, the root is probed.
	f = safetyFake(t, "", map[string]map[string]string{"tiertest/data/child": {"dedup": "on"}})
	r = run(t, f, cfg(t, "datasets:\n  - name: tiertest/data\n"))
	g = find(r, "zfs rewrite has no effect on tiertest/data/child: with dedup=on")
	if g == nil || g.Level != slog.LevelError || g.Short != "tiertest/data/child: dedup=on: zfs rewrite has no effect" ||
		!strings.HasPrefix(g.Fix[0], "zfs set dedup=off tiertest/data/child") {
		t.Fatalf("got %+v:\n%s", g, dump(r))
	}
	if find(r, "zdb inventory probe ok") == nil {
		t.Error("root not probed")
	}
	// No compression, or fletcher4: fine.
	f = safetyFake(t, "", map[string]map[string]string{"tiertest/data": {"checksum": "blake3", "compression": "off"}})
	if r = run(t, f, cfg(t, "datasets:\n  - name: tiertest/data\n")); r.Errors() != 0 {
		t.Fatalf("got:\n%s", dump(r))
	}
}

func TestEncryptedPhysical(t *testing.T) {
	enc := map[string]map[string]string{"tiertest/data/child": {"encryptionroot": "tiertest/data/child"}}
	// auto: a note naming the encrypted member, no error.
	r := run(t, safetyFake(t, "", enc), cfg(t, "datasets:\n  - name: tiertest/data\n"))
	g := find(r, "encrypted, moved without -P: tiertest/data/child")
	if g == nil || g.Level != slog.LevelInfo || !g.Note || r.Errors() != 0 {
		t.Fatalf("auto:\n%s", dump(r))
	}
	// off: nothing to say.
	r = run(t, safetyFake(t, "", enc), cfg(t, "rewrite_flags:\n  physical: off\ndatasets:\n  - name: tiertest/data\n"))
	if find(r, "encrypted") != nil {
		t.Fatalf("off:\n%s", dump(r))
	}
	// on: error for the member; the root is unencrypted and probed.
	r = run(t, safetyFake(t, "", enc), cfg(t, "rewrite_flags:\n  physical: on\ndatasets:\n  - name: tiertest/data\n"))
	g = find(r, "tiertest/data/child is encrypted and rewrite_flags.physical is on")
	if g == nil || g.Level != slog.LevelError || !strings.Contains(g.Fix[0], "physical: auto") || find(r, "zdb inventory probe ok") == nil {
		t.Fatalf("on:\n%s", dump(r))
	}
}

func TestSkipFlags(t *testing.T) {
	// 2.4.4: -C unknown; skip_cloned: on is an error.
	f := healthy(t)
	r := run(t, f, cfg(t, "rewrite_flags:\n  skip_cloned: on\ndatasets:\n  - name: tiertest/data\n"))
	if find(r, "rewrite_flags.skip_cloned is on, but zfs rewrite -C needs ZFS 2.4.5") == nil || r.RewriteC == nil || *r.RewriteC {
		t.Fatalf("got:\n%s", dump(r))
	}
	// 2.4.5 userland with a 2.4.4 module (not rebooted yet): still no
	// -C, only the module counts.
	f = healthy(t)
	f.On("zfs version", "zfs-2.4.5-1\nzfs-kmod-2.4.4-1\n")
	r = run(t, f, cfg(t, "datasets:\n  - name: tiertest/data\n"))
	if r.RewriteC == nil || *r.RewriteC {
		t.Fatalf("module 2.4.4 must not get -C:\n%s", dump(r))
	}
	// 2.4.5: -C used by default.
	f = healthy(t)
	f.On("zfs version", "zfs-2.4.4-1\nzfs-kmod-2.4.5-1\n")
	r = run(t, f, cfg(t, "datasets:\n  - name: tiertest/data\n"))
	if r.Errors() != 0 || r.RewriteC == nil || !*r.RewriteC {
		t.Fatalf("2.4.5:\n%s", dump(r))
	}
}

// Clones and snapshots of tree members are reported as notes, the same
// text the nightly log has.
func TestSharedNotes(t *testing.T) {
	f := healthy(t)
	t.Cleanup(func() { nodeProps = map[string]map[string]string{} })
	nodeProps = map[string]map[string]string{
		"tiertest/data/c1": {"origin": "tiertest/data@base"},
		"tiertest/data":    {"usedbysnapshots": "2097152"},
	}
	onTree(f, "tiertest/data",
		treeNode{"tiertest/data", "filesystem", "1048576", "local", "yes", "-"},
		treeNode{"tiertest/data/c1", "filesystem", "1048576", "inherited from tiertest/data", "yes", "-"})
	f.On(snapCmd+"tiertest/data", "tiertest/data@base\t10\t1796400000\ttiertest/data/c1\n")
	r := run(t, f, cfg(t, "datasets:\n  - name: tiertest/data\n    rules:\n      snapshot_shared: skip\n"))
	for _, msg := range []string{mover.CloneOriginMsg, mover.CloneSnapsMsg, mover.SnapshotsMsg, mover.SnapSkipMsg} {
		g := find(r, msg)
		if g == nil || g.Level != slog.LevelInfo || !g.Note {
			t.Errorf("%q missing:\n%s", msg, dump(r))
		}
	}
	if g := find(r, mover.CloneSnapsMsg); g != nil && !strings.Contains(g.Msg, "clones: tiertest/data/c1") {
		t.Errorf("clones not named: %s", g.Msg)
	}
	if g := find(r, mover.SnapshotsMsg); g != nil && !strings.Contains(g.Msg, "used_by_snapshots: 2.0 MiB") {
		t.Errorf("space: %s", g.Msg)
	}
}

func TestRewriteSafetySetup(t *testing.T) {
	// The evaluation config uses: errors with a short reason per member.
	nodes := []zfs.TreeNode{
		{Name: "tank/a", Props: map[string]zfs.Prop{"checksum": {Value: "skein"}, "compression": {Value: "zstd"}, "dedup": {Value: "off"}, "encryptionroot": {Value: "-"}}},
		{Name: "tank/a/b", Props: map[string]zfs.Prop{"checksum": {Value: "on"}, "compression": {Value: "lz4"}, "dedup": {Value: "verify"}, "encryptionroot": {Value: "tank/a/b"}}},
	}
	fs := RewriteSafety(cfg(t, "datasets:\n  - name: tank/a\n").Datasets[0], nodes, mover.Safety{Physical: "auto"}, false)
	if len(fs) != 2 || fs[0].Short != "checksum=skein with compression: zfs rewrite has no effect (nopwrite)" ||
		fs[1].Short != "tank/a/b: dedup=verify: zfs rewrite has no effect" {
		for _, f := range fs {
			t.Logf("%v %s / %s", f.Level, f.Msg, f.Short)
		}
		t.Fatal("unexpected findings")
	}
}

// The oldest supported ZFS is 2.4.1 (userland and module).
func TestMinVersion(t *testing.T) {
	for v, ok := range map[string]bool{"zfs-2.4.0-1\nzfs-kmod-2.4.0-1\n": false, "zfs-2.4.1-1\nzfs-kmod-2.4.0-1\n": false, "zfs-2.4.1-1\nzfs-kmod-2.4.1-1\n": true} {
		f := zfstest.New(t)
		f.On("zfs version", v)
		if ok {
			f = healthy(t)
			f.On("zfs version", v)
		}
		r := run(t, f, cfg(t, "datasets:\n  - name: tiertest/data\n"))
		bad := find(r, "unsupported ZFS version, need >= 2.4.1")
		if (bad == nil) != ok {
			t.Errorf("%q:\n%s", v, dump(r))
		}
	}
}
