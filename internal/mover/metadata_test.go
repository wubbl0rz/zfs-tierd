package mover

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/zfs"
	"zfs-tierd/internal/zfs/zfstest"
)

// Files whose data lies in block pointers are skipped as in_metadata,
// whatever the rules say, without SSD bytes; empty files and files of
// holes only are not counted. A move to the HDDs counts them for the
// overview, a move to the SSD finds them there already.
func TestSelectInMetadata(t *testing.T) {
	rules := config.Rules{MinAge: config.Duration(24 * time.Hour), MinSize: 4096, Pinned: []string{"t/keep/**"}}
	files := map[uint64]fileSpec{
		1: {paths: []string{"t/a.txt"}, size: 4, embedded: true},
		2: {paths: []string{"t/keep/b.txt"}, size: 19, embedded: true},
		3: {paths: []string{"t/young.txt"}, size: 19, ctime: now.Add(-time.Hour), embedded: true},
		4: {paths: []string{"t/empty"}, size: 0, noInv: true},
		5: {paths: []string{"t/holes.bin"}, size: M, noInv: true},
		6: {paths: []string{"t/big.bin"}, size: M, ext: []zfs.Extent{ssd(0, M)}},
		7: {paths: []string{"t/done.bin"}, size: M, ext: []zfs.Extent{hdd(0, M)}},
	}
	in := input(rules, nil, files)
	in.Record = true
	s := Select(in)
	if got := s.SkippedTally(SkipInMetadata); got != (Tally{Files: 3}) || s.SkippedCount() != 3 {
		t.Errorf("night: in_metadata %+v, skipped %d", got, s.SkippedCount())
	}
	if len(s.Move) != 1 || s.Move[0].Ino != 6 || Bytes(s.Move) != M || len(s.Correct) != 0 || s.OnHDD.Files != 1 {
		t.Errorf("night: move %d (%d bytes) correct %d on hdd %d", len(s.Move), Bytes(s.Move), len(s.Correct), s.OnHDD.Files)
	}
	var got []string
	for _, o := range s.SkippedFiles {
		got = append(got, fmt.Sprintf("%s %s %d %d %s", o.Action, o.Rel, o.Size, o.SSD, o.Reason))
	}
	if want := "[skip t/a.txt 4 0 in metadata skip t/keep/b.txt 19 0 in metadata skip t/young.txt 19 0 in metadata]"; fmt.Sprint(got) != want {
		t.Errorf("night: files %s\nwant %s", got, want)
	}

	target := func(toSSD bool) (Selection, *TargetTally) {
		in := input(rules, nil, files)
		for d := 0; d < in.Tree.Dirs(); d++ {
			in.Tree.SetDirIdent(int32(d), uint64(100+d), time.Time{})
		}
		ms := marks{}
		tIno, _ := dirIdent(t, in.Tree, "t")
		ms.add(tIno, 0, false, true, 0)
		in.Target, in.ToSSD = cover(in.Tree, ms, -1), toSSD
		s := Select(in)
		return s, s.Targets[0]
	}
	s, tt := target(false)
	if tt.Files != 7 || tt.Metadata != 3 || tt.OtherCount() != 0 || tt.Already != 1 || tt.Move.Files != 1 || tt.SSD != M ||
		s.SkippedTally(SkipInMetadata).Files != 3 {
		t.Errorf("to the HDDs: %+v, skipped %+v", tt, s.Skipped)
	}
	s, tt = target(true)
	if tt.Files != 7 || tt.Metadata != 0 || tt.Already != 4 || tt.Move.Files != 1 || s.SkippedCount() != 0 {
		t.Errorf("to the SSD: %+v, skipped %+v", tt, s.Skipped)
	}
}

// The plan of a dataset counts a file whose only block is embedded
// (from the zdb inventory) and logs it with the other skip reasons.
func TestPlanInMetadata(t *testing.T) {
	dir := t.TempDir()
	tinyIno := write(t, filepath.Join(dir, "tiny.txt"), 4)
	write(t, filepath.Join(dir, "empty"), 0)
	bigIno := write(t, filepath.Join(dir, "big.bin"), 4096)
	const ds = "tiertest/d"
	zdb := strings.Replace(bbbbbOut(fakeBlock{ds, bigIno, 0, 1, 4096, 150}), "\n\n\tbp count:",
		fmt.Sprintf("\nobjset %d object %d level 0 offset 0x0 EMBEDDED [L0 ZFS plain file] et=0 lz4 size=200L/14P birth=150L\n\n\tbp count:",
			objsetID(ds), tinyIno), 1)
	r := &treeRunner{resp: map[string]string{
		planPropsCmd + ds: planPropsOut(ds, dir),
		"zfs get -j -p -r -t filesystem,volume " + strings.Join(zfs.TreePropNames, ",") + " " + ds: treeOut(
			nodeSpec{ds, "filesystem", "1048576", "local", "yes", "-", dir, "on"}),
		"zpool status -j --json-int tiertest": readFixture(t, "zpool-status-j.json"),
		"zdb -C tiertest":                     readFixture(t, "zdb-C.txt"),
		"zdb -bbbbb -L tiertest":              zdb,
	}}
	registerFS(t, ds, dir)
	var logs bytes.Buffer
	env := NewEnv(&zfs.Client{R: zfstest.Plain(r)}, slog.New(slog.NewTextHandler(&logs, nil)))
	env.RecordFiles = true
	p, err := env.MakePlan(context.Background(), config.Dataset{Name: ds}, []string{ds})
	if err != nil {
		t.Fatal(err)
	}
	env.LogPlan(context.Background(), p)
	s := &p.Selection
	if got := s.SkippedTally(SkipInMetadata); got.Files != 1 || s.SkippedCount() != 1 || len(s.SkippedFiles) != 1 ||
		s.SkippedFiles[0].Rel != "tiny.txt" || s.SkippedFiles[0].Reason != "in metadata" {
		t.Errorf("skipped %+v, files %+v", s.Skipped, s.SkippedFiles)
	}
	if !strings.Contains(logs.String(), " skipped.in_metadata=1 ") {
		t.Errorf("plan line without in_metadata:\n%s", logs.String())
	}
}
