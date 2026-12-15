package mover

import (
	"bytes"
	"context"
	"log/slog"
	"maps"
	"strings"
	"testing"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/zfs"
	"zfs-tierd/internal/zfs/zfstest"
)

// node is a tree member with the replication properties.
func replNode(name, token, written, receivedProp string) zfs.TreeNode {
	p := map[string]zfs.Prop{
		"receive_resume_token": {Value: token, Source: "-"},
		"written":              {Value: written, Source: "-"},
		"createtxg":            {Value: "100", Source: "-"},
		"creation":             {Value: "2000", Source: "-"},
		"compression":          {Value: "lz4", Source: "default"},
		"acltype":              {Value: "off", Source: "default"},
		"mounted":              {Value: "yes", Source: "-"},
		"mountpoint":           {Value: "/" + name, Source: "default"},
	}
	if receivedProp != "" {
		p[receivedProp] = zfs.Prop{Value: "x", Source: "received"}
	}
	return zfs.TreeNode{Name: name, Props: p}
}

// Tree members that look like zfs receive targets.
func TestReplicationTarget(t *testing.T) {
	snap := func(name string, txg uint64, creation int64) zfs.Snapshot {
		return zfs.Snapshot{Name: name, CreateTxg: txg, Creation: time.Unix(creation, 0)}
	}
	for _, tc := range []struct {
		name  string
		node  zfs.TreeNode
		snaps []zfs.Snapshot
		want  string // substring, "" = not a target
	}{
		{"plain", replNode("t/a", "-", "0", ""), nil, ""},
		{"resume token", replNode("t/a", "1-abc-def", "8192", ""), nil, "receive_resume_token is set"},
		{"received property, unchanged", replNode("t/a", "-", "0", "acltype"), nil, "property acltype was received"},
		{"received property, written since (migrated, in use)", replNode("t/a", "-", "4096", "compression"), nil, ""},
		// zfs send | zfs receive: the snapshot keeps the creation time of
		// the source, the filesystem is created at the receive.
		{"created by receive", replNode("t/a", "-", "0", ""), []zfs.Snapshot{snap("t/a@1", 101, 1990)},
			"created by zfs receive (snapshot t/a@1 is older than the filesystem)"},
		{"created by receive, written since", replNode("t/a", "-", "512", ""), []zfs.Snapshot{snap("t/a@1", 101, 1990)}, ""},
		// Local snapshots are never older than their filesystem.
		{"local snapshot", replNode("t/a", "-", "0", ""), []zfs.Snapshot{snap("t/a@1", 101, 2000), snap("t/a@2", 150, 2500)}, ""},
		// zfs promote moves older snapshots to the clone: lower createtxg.
		{"promoted clone", replNode("t/a", "-", "0", ""), []zfs.Snapshot{snap("t/a@old", 50, 1000)}, ""},
	} {
		tree := &zfs.Tree{Root: "t/a", Filesystems: []zfs.TreeNode{tc.node}}
		sh, err := SharedOf(tree, tc.snaps, config.Rules{SnapshotShared: config.SnapshotMove}, nil)
		if err != nil {
			t.Fatal(err)
		}
		got := ReplicationTarget(tc.node, sh["t/a"])
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
		sk := MemberSkip(tc.node, sh["t/a"])
		if tc.want != "" && (sk == nil || sk.Status != ReplicationStatus || sk.Fix != "move the replication target outside the tiered tree, or: zfs set special_small_blocks=0 t/a") {
			t.Errorf("%s: MemberSkip %+v", tc.name, sk)
		}
	}
}

// An unmounted or locked replication target (zfs receive -u, a raw
// encrypted backup) is skipped as one, not as away: it gets no pending
// marker. A canmount=noauto member away is INFO, the others warn.
func TestMemberSkipAway(t *testing.T) {
	with := func(n zfs.TreeNode, kv ...string) zfs.TreeNode {
		p := maps.Clone(n.Props)
		for i := 0; i < len(kv); i += 2 {
			p[kv[i]] = zfs.Prop{Value: kv[i+1], Source: "-"}
		}
		return zfs.TreeNode{Name: n.Name, Props: p}
	}
	target := replNode("t/a", "-", "0", "acltype")
	plain := replNode("t/a", "-", "4096", "")
	for _, tc := range []struct {
		name         string
		node         zfs.TreeNode
		status       string
		info, marked bool
	}{
		{"received, unmounted", with(target, "mounted", "no", "canmount", "noauto"), ReplicationStatus, true, false},
		{"received, canmount=on, unmounted", with(target, "mounted", "no", "canmount", "on"), ReplicationStatus, true, false},
		{"received, locked", with(target, "mounted", "no", "keystatus", "unavailable"), ReplicationStatus, true, false},
		{"resume token, unmounted", with(replNode("t/a", "1-abc", "8192", ""), "mounted", "no", "canmount", "noauto"), ReplicationStatus, true, false},
		{"noauto", with(plain, "mounted", "no", "canmount", "noauto"), "unmounted", true, true},
		{"not mounted", with(plain, "mounted", "no", "canmount", "on"), "unmounted", false, true},
		{"locked", with(plain, "mounted", "no", "keystatus", "unavailable"), "locked", false, true},
	} {
		sk := MemberSkip(tc.node, nil)
		if sk == nil || sk.Status != tc.status || sk.Info != tc.info {
			t.Errorf("%s: %+v", tc.name, sk)
			continue
		}
		p := &Plan{SkippedMembers: []SkippedMember{*sk}}
		if marked := len(p.away(&Result{}, nil)) == 1; marked != tc.marked {
			t.Errorf("%s: pending marker %v", tc.name, marked)
		}
	}
}

// The plan skips replication targets in the tree with a warning and the
// fix; a replication target as the root skips the dataset.
func TestPlanSkipsReplicationTarget(t *testing.T) {
	dir := t.TempDir()
	const ds = "tiertest/d"
	inh := "inherited from " + ds
	treeProps = map[string]map[string]string{
		ds + "/rep":    {"written": "0", "acltype.source": "received"},
		ds + "/resume": {"receive_resume_token": "1-abc"},
		ds + "/stream": {"written": "0", "createtxg": "100", "creation": "2000"},
	}
	t.Cleanup(func() { treeProps = map[string]map[string]string{} })
	tree := func() string {
		return treeOut(
			nodeSpec{ds, "filesystem", "1048576", "local", "yes", "-", dir, "on"},
			nodeSpec{ds + "/rep", "filesystem", "1048576", inh, "yes", "-", "/x/rep", "on"},
			nodeSpec{ds + "/resume", "filesystem", "1048576", inh, "yes", "-", "/x/resume", "on"},
			nodeSpec{ds + "/stream", "filesystem", "1048576", inh, "yes", "-", "/x/stream", "on"},
		)
	}
	r := &treeRunner{resp: map[string]string{
		planPropsCmd + ds: planPropsOut(ds, dir),
		"zfs get -j -p -r -t filesystem,volume " + strings.Join(zfs.TreePropNames, ",") + " " + ds: tree(),
		"zfs list -H -p -t snapshot -r -o name,createtxg,creation,clones " + ds:                    ds + "/stream@1\t101\t1990\t-\n",
		"zpool status -j --json-int tiertest":                                                      readFixture(t, "zpool-status-j.json"),
		"zdb -C tiertest":                                                                          readFixture(t, "zdb-C.txt"),
	}}
	registerFS(t, ds, dir)
	var logs bytes.Buffer
	env := NewEnv(&zfs.Client{R: zfstest.Plain(r)}, slog.New(slog.NewTextHandler(&logs, nil)))
	d := config.Dataset{Name: ds, SSDValue: 1 << 20}
	p, err := env.MakePlan(context.Background(), d, []string{ds})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Members) != 1 || len(p.SkippedMembers) != 3 {
		t.Fatalf("members %d skipped %+v", len(p.Members), p.SkippedMembers)
	}
	for _, sk := range p.SkippedMembers {
		if sk.Status != ReplicationStatus {
			t.Errorf("%s: status %s", sk.Name, sk.Status)
		}
	}
	env.LogPlan(context.Background(), p)
	for _, m := range []string{"rep", "resume", "stream"} {
		w := `level=INFO msg="tree member skipped" dataset=tiertest/d member=tiertest/d/` + m + ` reason="replication target: `
		if !strings.Contains(logs.String(), w) {
			t.Errorf("log lacks %q:\n%s", w, logs.String())
		}
	}
	if !strings.Contains(logs.String(), `fix="move the replication target outside the tiered tree, or: zfs set special_small_blocks=0 tiertest/d/rep"`) {
		t.Errorf("no fix:\n%s", logs.String())
	}

	// The root itself: the dataset is skipped.
	treeProps[ds] = map[string]string{"receive_resume_token": "1-abc"}
	r.resp["zfs get -j -p -r -t filesystem,volume "+strings.Join(zfs.TreePropNames, ",")+" "+ds] = tree()
	_, err = env.MakePlan(context.Background(), d, []string{ds})
	if !IsSkip(err) || SkipStatus(err) != ReplicationStatus {
		t.Errorf("root replication target: %v", err)
	}
}
