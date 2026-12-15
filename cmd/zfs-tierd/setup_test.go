package main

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
	"testing"

	"zfs-tierd/internal/check"
	"zfs-tierd/internal/config"
	"zfs-tierd/internal/logx"
	"zfs-tierd/internal/ui"
	"zfs-tierd/internal/zfs"
	"zfs-tierd/internal/zfs/zfstest"
)

const propsCmd = "zfs get -j -p -r -t filesystem " +
	"type,mounted,keystatus,keyformat,encryptionroot,recordsize,special_small_blocks,zfs-tierd:window,checksum,compression,dedup,readonly,used "

func testdata(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../../internal/zfs/testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// fsProps is the zfs get -r output of one filesystem; ssbSource is the
// source of special_small_blocks.
func fsProps(name, used, ssb, ssbSource, rs, keystatus string) string {
	var b strings.Builder
	for _, p := range [][3]string{{"type", "filesystem", "-"}, {"mounted", "yes", "-"}, {"keystatus", keystatus, "-"},
		{"keyformat", "none", "-"}, {"encryptionroot", "-", "-"}, {"recordsize", rs, "local"},
		{"special_small_blocks", ssb, ssbSource}, {"zfs-tierd:window", "-", "-"},
		{"checksum", fsProp(name, "checksum", "on"), "default"}, {"compression", "lz4", "default"}, {"dedup", fsProp(name, "dedup", "off"), "default"},
		{"readonly", fsProp(name, "readonly", "off"), "default"}, {"used", used, "-"}} {
		b.WriteString(name + "\t" + p[0] + "\t" + p[1] + "\t" + p[2] + "\n")
	}
	return b.String()
}

// fsOverride overrides checksum or dedup per filesystem in fsProps.
var fsOverride = map[string]map[string]string{}

func fsProp(name, prop, def string) string {
	if v, ok := fsOverride[name][prop]; ok {
		return v
	}
	return def
}

var testEnv = check.Env{ModuleParam: func(string) (string, error) { return "25", nil }}

func setupFake(t *testing.T) *zfstest.Fake {
	t.Helper()
	f := zfstest.New(t)
	f.On("zfs version", testdata(t, "zfs-version.txt"))
	f.On("zpool list -H -o name", "tiertest\nplain\n")
	f.On("zpool status -j --json-int tiertest", testdata(t, "zpool-status-j.json"))
	// A pool without special vdev: never looked at further.
	f.On("zpool status -j --json-int plain", `{"pools":{"plain":{"vdevs":{"plain":{"vdevs":{"d":{"name":"d","vdev_type":"disk","guid":1,"class":"normal","state":"ONLINE"}}}}}}}`)
	// Pool checks: the recorded pool has ashift 9.
	f.On("zpool list -H -o name tiertest", "tiertest\n")
	f.On("zdb -C tiertest", testdata(t, "zdb-C.txt"))
	f.On("zpool get -H -o value feature@physical_rewrite tiertest", "active\n")
	const inhData = "inherited from tiertest/data"
	f.On(propsCmd+"tiertest", zfstest.GetJSON(fsProps("tiertest", "11544872550", "0", "default", "131072", "-")+
		fsProps("tiertest/data", "2308974418739", "1048576", "local", "1048576", "-")+
		fsProps("tiertest/data/subvol-101-disk-0", "12884901888", "1048576", inhData, "131072", "-")+
		fsProps("tiertest/data/subvol-102-disk-0", "12884901888", "1048576", inhData, "131072", "-")+
		fsProps("tiertest/data/own", "12884901888", "0", "local", "131072", "-")+
		fsProps("tiertest/data/own/x", "12884901888", "0", "inherited from tiertest/data/own", "131072", "-")+
		fsProps("tiertest/media", "9235897674956", "16777216", "local", "131072", "-")+
		fsProps("tiertest/big", "98304", "1048576", "local", "1048576", "-")+
		fsProps("tiertest/big/c", "98304", "1048576", "inherited from tiertest/big", "4194304", "-")+
		fsProps("tiertest/enc", "98304", "1048576", "local", "1048576", "unavailable")+
		fsProps("tiertest/nossb", "12884901888", "0", "default", "131072", "-")+
		fsProps("tiertest/nossb/child", "12884901888", "0", "default", "131072", "-")))
	return f
}

func render(p *ui.Picker) string { return strings.Join(p.Render(0, 0, false), "\n") }

func TestSetupPicker(t *testing.T) {
	sc, err := scanSetup(context.Background(), slog.New(slog.DiscardHandler), &zfs.Client{R: setupFake(t)}, testEnv)
	if err != nil {
		t.Fatal(err)
	}
	if len(sc.pool) != 1 || !strings.HasPrefix(sc.pool[0].Msg, "ashift 9 is below 12") {
		t.Errorf("pool findings %+v", sc.pool)
	}
	p, rows := newSetupPicker(sc, nil, false)
	if got := p.Selected(); !slices.Equal(got, []int{0, 3}) || rows[0] != "tiertest/data" || rows[3] != "tiertest/media" {
		t.Errorf("preselected %v, rows %v", got, rows)
	}
	want := strings.Join([]string{
		"Select datasets to tier  (space: toggle, a: all, enter: done, q: quit)",
		"",
		"      DATASET         USED  SSB  RECORDSIZE  FILESYSTEMS  NOTE",
		"> [x] tiertest/data   2.1T  1M   1M          3",
		"          tiertest/data/subvol-101-disk-0",
		"          tiertest/data/subvol-102-disk-0",
		"  [x] tiertest/media  8.4T  16M  128K        1",
		"",
		"not ready, select to set up:",
		"  [ ] tiertest/big    96K   1M   1M          2            will set special_small_blocks=16M",
		"          tiertest/big/c",
		"  [ ] tiertest/nossb  12G   0    128K        2            will set special_small_blocks=16M",
		"          tiertest/nossb/child",
		"",
		"1 dataset not shown, not ready for tiering:",
		"  tiertest/enc  locked, load the key first",
		"                zfs mount -l tiertest/enc",
	}, "\n")
	if got := render(p); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	// The cursor skips headings and member lines.
	for range 3 {
		p.Handle(ui.KeyDown)
	}
	if p.Cursor != 8 {
		t.Errorf("cursor %d", p.Cursor)
	}
}

// With a config: exactly the configured datasets are selected; missing,
// no longer a tree root and not ready ones carry a note.
func TestSetupPickerEdit(t *testing.T) {
	sc, err := scanSetup(context.Background(), slog.New(slog.DiscardHandler), &zfs.Client{R: setupFake(t)}, testEnv)
	if err != nil {
		t.Fatal(err)
	}
	p, rows := newSetupPicker(sc, []string{"tiertest/media", "tiertest/gone", "tiertest/data/subvol-101-disk-0",
		"tiertest/enc", "plain/x", "tiertest/data/own"}, true)
	want := strings.Join([]string{
		"Select datasets to tier  (space: toggle, a: all, enter: done, q: quit)",
		"",
		"      DATASET                          USED  SSB  RECORDSIZE  FILESYSTEMS  NOTE",
		"> [ ] tiertest/data                    2.1T  1M   1M          3",
		"          tiertest/data/subvol-101-disk-0",
		"          tiertest/data/subvol-102-disk-0",
		"  [x] tiertest/media                   8.4T  16M  128K        1",
		"  [x] tiertest/enc                     96K   1M   1M          1            not ready: locked, load the key first",
		"  [x] tiertest/gone                    -     -    -           -            missing",
		"  [x] tiertest/data/subvol-101-disk-0  12G   1M   128K        -            no longer a tree root (in the tree of tiertest/data)",
		"  [x] plain/x                          -     -    -           -            pool has no special vdev",
		"  [x] tiertest/data/own                12G   0    128K        -            no longer a tree root (special_small_blocks=0)",
		"",
		"not ready, select to set up:",
		"  [ ] tiertest/big                     96K   1M   1M          2            will set special_small_blocks=16M",
		"          tiertest/big/c",
		"  [ ] tiertest/nossb                   12G   0    128K        2            will set special_small_blocks=16M",
		"          tiertest/nossb/child",
	}, "\n")
	if got := render(p); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	var sel []string
	for _, i := range p.Selected() {
		sel = append(sel, rows[i])
	}
	if !slices.Equal(sel, []string{"tiertest/media", "tiertest/enc", "tiertest/gone", "tiertest/data/subvol-101-disk-0", "plain/x", "tiertest/data/own"}) {
		t.Errorf("selected %v", sel)
	}
}

// A pool root that is a tree root is offered, but not preselected.
func TestSetupPickerPoolRoot(t *testing.T) {
	sc := &setupScan{cands: []*setupDataset{
		{name: "tank", ssb: "1M", rs: "1M", members: []string{"tank", "tank/x"}},
		{name: "tank2/data", ssb: "1M", rs: "1M", members: []string{"tank2/data"}},
	}}
	p, rows := newSetupPicker(sc, nil, false)
	if got := p.Selected(); !slices.Equal(got, []int{2}) || rows[2] != "tank2/data" {
		t.Errorf("preselected %v rows %v", got, rows)
	}
}

func TestShortSize(t *testing.T) {
	for n, want := range map[uint64]string{
		0: "0B", 512: "512B", 1024: "1K", 1536: "1.5K", 12 << 30: "12G", 10<<40 + 1<<39: "10.5T", 200 << 20: "200M",
	} {
		if got := shortSize(n); got != want {
			t.Errorf("%d: %q, want %q", n, got, want)
		}
	}
}

// fakeTerminal makes setup interactive: pick is applied to the picker
// instead of a terminal, answer is the reply to Continue? [y/N].
func fakeTerminal(t *testing.T, pick func(p *ui.Picker), answer string) {
	isTerminal = func(*os.File) bool { return true }
	runPicker = func(_ context.Context, p *ui.Picker, _ bool) error {
		pick(p)
		p.Handle(ui.KeyEnter)
		return nil
	}
	confirmInput = strings.NewReader(answer)
	t.Cleanup(func() {
		isTerminal = logx.IsTerminal
		runPicker = func(ctx context.Context, p *ui.Picker, color bool) error {
			return ui.RunPicker(ctx, os.Stdin, os.Stdout, p, color)
		}
		confirmInput = os.Stdin
	})
}

// toggle flips the rows of the named datasets.
func toggle(names ...string) func(p *ui.Picker) {
	return func(p *ui.Picker) {
		for i, it := range p.Items {
			if !it.Info && !it.Heading && slices.Contains(names, it.Cells[0]) {
				p.Items[i].Selected = !p.Items[i].Selected
			}
		}
	}
}

func setupRun(t *testing.T, f *zfstest.Fake, path string, args ...string) (rc int, stdout, stderr string) {
	t.Helper()
	var o, e bytes.Buffer
	out := ui.New(&o, &e, false, false, false)
	log := slog.New(logx.NewPretty(&e, slog.LevelWarn, false))
	yes := slices.Contains(args, "--yes")
	args = slices.DeleteFunc(slices.Clone(args), func(a string) bool { return a == "--yes" })
	rc = cmdSetup(context.Background(), log, out, &zfs.Client{R: f}, path, yes, args)
	return rc, o.String(), e.String()
}

// Without a terminal setup takes the preselection; an existing config
// stays unchanged.
func TestSetupNonInteractive(t *testing.T) {
	isTerminal = func(*os.File) bool { return false }
	t.Cleanup(func() { isTerminal = logx.IsTerminal })
	path := filepath.Join(t.TempDir(), "config.yaml")
	rc, stdout, stderr := setupRun(t, setupFake(t), path, "--yes")
	if rc != 0 {
		t.Fatalf("rc %d, %s", rc, stderr)
	}
	for _, want := range []string{
		"tiertest: ashift 9 is below 12",
		"\n\n3 datasets not shown, not ready for tiering:\n  tiertest/big ",
		"\n\ntaking the datasets ready for tiering:\n  tiertest/data\n      tiertest/data/subvol-101-disk-0\n" +
			"      tiertest/data/subvol-102-disk-0\n  tiertest/media\n" +
			"wrote " + path + " (2 datasets)\nnext: zfs-tierd check, then zfs-tierd dry-run\n" +
			"a running daemon reads the change after: systemctl reload zfs-tierd\n",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("missing %q in stdout:\n%s", want, stdout)
		}
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse(b)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cfg.Names(), []string{"tiertest/data", "tiertest/media"}) ||
		cfg.Datasets[0].SSDValue != 1<<20 || cfg.Datasets[1].SSDValue != 16<<20 {
		t.Errorf("datasets %+v", cfg.Datasets)
	}
	if !strings.Contains(string(b), "  # tree at setup time: 3 filesystems (tiertest/data, tiertest/data/subvol-101-disk-0, "+
		"tiertest/data/subvol-102-disk-0); new inheriting children are included automatically\n  - name: tiertest/data\n") {
		t.Errorf("tree comment missing:\n%s", b)
	}
	// Exists: left unchanged, no ZFS command at all.
	f := zfstest.New(t)
	rc, stdout, _ = setupRun(t, f, path, "--yes")
	if after, _ := os.ReadFile(path); rc != 0 || !bytes.Equal(after, b) || len(f.Calls) != 0 ||
		!strings.Contains(stdout, path+" exists, left unchanged") {
		t.Errorf("rc %d calls %v stdout %s", rc, f.Calls, stdout)
	}
	// Without --yes and without datasets: an error naming --yes, nothing
	// read or written.
	os.Remove(path)
	f = zfstest.New(t)
	rc, _, stderr = setupRun(t, f, path)
	if _, err := os.Stat(path); rc != 2 || err == nil || len(f.Calls) != 0 || !strings.Contains(stderr, SetupNoTerminalMsg) {
		t.Errorf("no terminal, no --yes: rc %d calls %v stderr %s", rc, f.Calls, stderr)
	}
}

// existing is a hand-edited config with comments.
const existing = `# hand-made
schedule: "01:00-05:00"   # short nights

datasets:
  # the media share
  - name: tiertest/media
    ssd_value: 16M
    rules:
      min_age: 7d          # a week on the SSD
  - name: tiertest/gone    # dataset destroyed since
batch:
  max_seconds: 3
`

func writeExisting(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(existing), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// Edit: add a ready dataset, drop a missing and a configured one; only
// the datasets list changes, the file mode stays.
func TestSetupEdit(t *testing.T) {
	path := writeExisting(t)
	fakeTerminal(t, toggle("tiertest/data", "tiertest/gone", "tiertest/media"), "")
	f := setupFake(t)
	rc, stdout, stderr := setupRun(t, f, path)
	if rc != 0 {
		t.Fatalf("rc %d\n%s\n%s", rc, stdout, stderr)
	}
	b, _ := os.ReadFile(path)
	want := "# hand-made\nschedule: \"01:00-05:00\"   # short nights\n\ndatasets:\n" +
		config.DatasetEntry(config.TemplateDataset{Name: "tiertest/data", SSDValue: 1 << 20,
			Members: []string{"tiertest/data", "tiertest/data/subvol-101-disk-0", "tiertest/data/subvol-102-disk-0"}}) +
		"batch:\n  max_seconds: 3\n"
	if string(b) != want {
		t.Errorf("got\n%s\nwant\n%s", b, want)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode())
	}
	for _, w := range []string{
		"updated " + path + ": added tiertest/data; removed tiertest/media, tiertest/gone (1 dataset)\n",
		"tiertest/media: removed from the config, ZFS unchanged (its new writes still go to the SSD); to undo that: zfs inherit special_small_blocks tiertest/media\n",
		"a running daemon reads the change after: systemctl reload zfs-tierd\n",
	} {
		if !strings.Contains(stdout, w) {
			t.Errorf("missing %q in\n%s", w, stdout)
		}
	}
	if strings.Contains(stdout, "zfs inherit special_small_blocks tiertest/gone") {
		t.Errorf("undo hint for a missing dataset:\n%s", stdout)
	}
	for _, c := range f.Calls {
		if strings.HasPrefix(c, "zfs set") || strings.HasPrefix(c, "zfs inherit") {
			t.Errorf("changed ZFS: %s", c)
		}
	}

	// Nothing toggled: no changes.
	fakeTerminal(t, toggle(), "")
	rc, stdout, _ = setupRun(t, setupFake(t), path)
	if after, _ := os.ReadFile(path); rc != 0 || string(after) != want || !strings.Contains(stdout, "no changes") {
		t.Errorf("rc %d stdout %s", rc, stdout)
	}
}

const treeCmd = "zfs get -j -p -r -t filesystem,volume " +
	"type,guid,special_small_blocks,mounted,keystatus,keyformat,encryptionroot,mountpoint,canmount,recordsize,checksum,compression,dedup,readonly,origin,usedbysnapshots,receive_resume_token,written,createtxg,creation,acltype,xattr,atime,refquota,casesensitivity,available,used,quota,referenced "

func treeProps(name, typ, ssbSource string) string {
	var b strings.Builder
	for _, p := range [][2]string{{"type", typ}, {"guid", zfstest.GUIDOf(name)}, {"special_small_blocks", "0"}, {"mounted", "yes"}, {"keystatus", "-"},
		{"keyformat", "none"}, {"encryptionroot", "-"}, {"mountpoint", "/" + name}, {"canmount", "on"}, {"recordsize", "131072"},
		{"checksum", "on"}, {"compression", "lz4"}, {"dedup", "off"}, {"readonly", "off"}, {"origin", "-"}, {"usedbysnapshots", "0"},
		{"receive_resume_token", "-"}, {"written", "4096"}, {"createtxg", "1"}, {"creation", "1"}, {"acltype", "off"}, {"xattr", "sa"},
		{"atime", "on"}, {"refquota", "0"}, {"casesensitivity", "sensitive"},
		{"available", "1000000000"}, {"used", "4096"}, {"quota", "0"}, {"referenced", "4096"}} {
		src := "-"
		if p[0] == "special_small_blocks" {
			src = ssbSource
		}
		fmt.Fprintf(&b, "%s\t%s\t%s\t%s\n", name, p[0], p[1], src)
	}
	return b.String()
}

// Selecting a dataset that is not ready: the commands, joining children
// and zvols are shown; y sets special_small_blocks=16M and adds it, N
// changes nothing.
func TestSetupConfirm(t *testing.T) {
	for _, answer := range []string{"y\n", "N\n", "\n", ""} {
		path := writeExisting(t)
		fakeTerminal(t, toggle("tiertest/nossb"), answer)
		f := setupFake(t)
		f.On(treeCmd+"tiertest/nossb", zfstest.GetJSON(treeProps("tiertest/nossb", "filesystem", "default")+
			treeProps("tiertest/nossb/child", "filesystem", "default")+
			treeProps("tiertest/nossb/vm-1-disk-0", "volume", "default")+
			treeProps("tiertest/nossb/vm-2-disk-0", "volume", "local")))
		f.On("zfs set special_small_blocks=16M tiertest/nossb", "")
		rc, stdout, stderr := setupRun(t, f, path)
		prompt := "setup will run:\n  zfs set special_small_blocks=16M tiertest/nossb\n" +
			"tiertest/nossb: 1 child filesystem joins its tree (inheriting the new value, their new writes go to the SSD too):\n" +
			"    tiertest/nossb/child\n" +
			"WARNING: 1 zvol below tiertest/nossb would inherit special_small_blocks=16M: all their new writes land on the SSD " +
			"and can never be moved to the HDDs (zfs rewrite works only on files):\n" +
			"    tiertest/nossb/vm-1-disk-0\n" +
			"  to keep them on the HDDs, answer N and run first:\n" +
			"    zfs set special_small_blocks=0 tiertest/nossb/vm-1-disk-0\n" +
			"Continue? [y/N] "
		if !strings.Contains(stdout, prompt) {
			t.Errorf("%q: prompt missing:\n%s", answer, stdout)
		}
		set := slices.Contains(f.Calls, "zfs set special_small_blocks=16M tiertest/nossb")
		b, _ := os.ReadFile(path)
		if answer != "y\n" {
			if rc != 1 || set || string(b) != existing || !strings.HasSuffix(stdout, "aborted\n") {
				t.Errorf("%q: rc %d set %v\n%s\n%s", answer, rc, set, stdout, stderr)
			}
			continue
		}
		if rc != 0 || !set || !strings.Contains(stdout, "set special_small_blocks=16M on tiertest/nossb\n") {
			t.Errorf("y: rc %d set %v\n%s\n%s", rc, set, stdout, stderr)
		}
		cfg, err := config.Parse(b)
		if err != nil || !slices.Equal(cfg.Names(), []string{"tiertest/media", "tiertest/gone", "tiertest/nossb"}) ||
			cfg.Datasets[2].SSDValue != 16<<20 {
			t.Errorf("config %v %+v\n%s", err, cfg, b)
		}
		if !strings.HasPrefix(string(b), strings.TrimSuffix(existing, "batch:\n  max_seconds: 3\n")) {
			t.Errorf("existing part changed:\n%s", b)
		}
	}
}

// Datasets as arguments: ready ones are added, not ready ones refuse the
// whole call; ZFS is never changed.
func TestSetupArgs(t *testing.T) {
	path := writeExisting(t)
	isTerminal = func(*os.File) bool { return false }
	t.Cleanup(func() { isTerminal = logx.IsTerminal })
	f := setupFake(t)
	rc, _, stderr := setupRun(t, f, path, "tiertest/data", "tiertest/nossb", "tiertest/data/subvol-101-disk-0", "tiertest/enc")
	if b, _ := os.ReadFile(path); rc != 1 || string(b) != existing {
		t.Errorf("rc %d\n%s", rc, b)
	}
	for _, w := range []string{
		"tiertest/nossb: not ready for tiering, not added  reason=\"special_small_blocks not set\"",
		"zfs set special_small_blocks=16M tiertest/nossb   # or run zfs-tierd setup on a terminal to set it up",
		"tiertest/data/subvol-101-disk-0: not ready for tiering, not added  reason=\"no longer a tree root (in the tree of tiertest/data)\"",
		"tiertest/enc: not ready for tiering, not added  reason=\"locked, load the key first\"",
		"zfs mount -l tiertest/enc",
		"nothing written",
	} {
		if !strings.Contains(stderr, w) {
			t.Errorf("missing %q in\n%s", w, stderr)
		}
	}
	rc, stdout, stderr := setupRun(t, setupFake(t), path, "tiertest/data", "tiertest/media")
	b, _ := os.ReadFile(path)
	if rc != 0 || !strings.Contains(stdout, "tiertest/media: already configured\n") ||
		!strings.Contains(stdout, "updated "+path+": added tiertest/data (3 datasets)") {
		t.Errorf("rc %d\n%s\n%s", rc, stdout, stderr)
	}
	if !strings.HasPrefix(string(b), strings.TrimSuffix(existing, "batch:\n  max_seconds: 3\n")+"  # tree at setup time") {
		t.Errorf("config:\n%s", b)
	}
	for _, c := range f.Calls {
		if strings.HasPrefix(c, "zfs set") {
			t.Errorf("changed ZFS: %s", c)
		}
	}

	// New config from arguments.
	path2 := filepath.Join(t.TempDir(), "config.yaml")
	rc, stdout, _ = setupRun(t, setupFake(t), path2, "tiertest/media")
	if got := configNames(t, path2); rc != 0 || !slices.Equal(got, []string{"tiertest/media"}) || !strings.Contains(stdout, "wrote "+path2+" (1 dataset)") {
		t.Errorf("rc %d %v\n%s", rc, got, stdout)
	}
}

func configNames(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	n, err := config.DatasetNames(b)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// A reply to the prompt is read after the picker; Ctrl-C while waiting
// aborts.
func TestReadLine(t *testing.T) {
	s, err := readLine(context.Background(), strings.NewReader("yes\nmore"))
	if s != "yes\n" || err != nil {
		t.Errorf("%q %v", s, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r, w := io.Pipe()
	defer w.Close()
	if _, err := readLine(ctx, r); err == nil {
		t.Error("no error after cancel")
	}
}

// A tree where zfs rewrite has no effect (nopwrite on the root, dedup on
// a member) is hidden with the reason and the fix.
func TestSetupHidesNoEffect(t *testing.T) {
	t.Cleanup(func() { fsOverride = map[string]map[string]string{} })
	fsOverride = map[string]map[string]string{
		"tiertest/media":                  {"checksum": "sha256"},
		"tiertest/data/subvol-102-disk-0": {"dedup": "on"},
	}
	sc, err := scanSetup(context.Background(), slog.New(slog.DiscardHandler), &zfs.Client{R: setupFake(t)}, testEnv)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := newSetupPicker(sc, nil, false)
	if got := p.Selected(); len(got) != 0 {
		t.Errorf("preselected %v", got)
	}
	foot := strings.Join(p.Footer, "\n")
	for _, w := range []string{
		"tiertest/data   tiertest/data/subvol-102-disk-0: dedup=on: zfs rewrite has no effect",
		"zfs set dedup=off tiertest/data/subvol-102-disk-0   # affects only blocks written afterwards",
		"tiertest/media  checksum=sha256 with compression: zfs rewrite has no effect (nopwrite)",
		"zfs set checksum=on tiertest/media   # affects only blocks written afterwards; zfs rewrite counts",
	} {
		if !strings.Contains(foot, w) {
			t.Errorf("footer lacks %q:\n%s", w, foot)
		}
	}
}

// vanishRunner exports pool the moment trigger runs: that command and
// every later one naming the pool fail with "no such pool".
type vanishRunner struct {
	*zfstest.Fake
	pool, trigger string
	gone          bool
}

func (v *vanishRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := strings.Join(append([]string{name}, args...), " ")
	if cmd == v.trigger {
		v.gone = true
	}
	if v.gone && (slices.Contains(args, v.pool) || strings.HasSuffix(cmd, " "+v.pool)) {
		v.Calls = append(v.Calls, cmd)
		return nil, &zfs.CmdError{Cmd: cmd, Err: errors.New("exit status 1"),
			Stderr: fmt.Sprintf("cannot open '%s': no such pool", v.pool)}
	}
	return v.Fake.Run(ctx, name, args...)
}

// A pool exported or destroyed between zpool list and reading it is
// skipped (INFO); only a named dataset in it is an error.
func TestSetupPoolVanishes(t *testing.T) {
	isTerminal = func(*os.File) bool { return false }
	t.Cleanup(func() { isTerminal = logx.IsTerminal })
	run := func(r zfs.Runner, args ...string) (int, string) {
		var o, e bytes.Buffer
		log := slog.New(logx.NewPretty(&e, slog.LevelInfo, false))
		path := filepath.Join(t.TempDir(), "config.yaml")
		rc := cmdSetup(context.Background(), log, ui.New(&o, &e, false, false, false), &zfs.Client{R: r}, path, false, args)
		return rc, e.String()
	}
	const info = "pool gone while setup was reading it (exported or destroyed?), skipped"

	// Gone before zpool status: another pool's dataset is still added.
	f := setupFake(t)
	f.On("zpool list -H -o name", "tiertest\nplain\ngone\n")
	r := &vanishRunner{Fake: f, pool: "gone", trigger: "zpool status -j --json-int gone"}
	rc, log := run(r, "tiertest/media")
	if rc != 0 || !strings.Contains(log, info) || !strings.Contains(log, "pool=gone") {
		t.Errorf("rc %d, log:\n%s", rc, log)
	}

	// Gone after its pool checks: a named dataset in it is refused, the
	// checks' findings on it are dropped.
	f = setupFake(t)
	r = &vanishRunner{Fake: f, pool: "tiertest", trigger: propsCmd + "tiertest"}
	rc, log = run(r, "tiertest/media")
	for _, w := range []string{info, `tiertest/media: not ready for tiering, not added  reason="pool tiertest was exported or destroyed while setup was reading it"`} {
		if rc != 1 || !strings.Contains(log, w) {
			t.Errorf("rc %d, missing %q in\n%s", rc, w, log)
		}
	}
	r = &vanishRunner{Fake: setupFake(t), pool: "tiertest", trigger: propsCmd + "tiertest"}
	sc, err := scanSetup(context.Background(), slog.New(slog.DiscardHandler), &zfs.Client{R: r}, testEnv)
	if err != nil {
		t.Fatal(err)
	}
	if len(sc.pool) != 0 || len(sc.cands) != 0 || sc.pools["tiertest"] {
		t.Errorf("pool findings %+v, %d candidates", sc.pool, len(sc.cands))
	}

	// Any other error still aborts.
	f = setupFake(t)
	f.Fail(propsCmd+"tiertest", "cannot get properties: I/O error")
	if rc, log := run(f, "tiertest/media"); rc != 1 || !strings.Contains(log, "cannot list datasets") {
		t.Errorf("rc %d, log:\n%s", rc, log)
	}
}

// The package's default config (tiering off, nothing else set) is
// replaced like a missing one; with no ready dataset it stays, a
// placeholder would break it. A config with settings of its own and no
// datasets is still an existing one.
func TestSetupReplacesOffConfig(t *testing.T) {
	isTerminal = func(*os.File) bool { return false }
	t.Cleanup(func() { isTerminal = logx.IsTerminal })
	off, err := os.ReadFile("../../deploy/config.off.yaml")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	parsed := func() *config.Config {
		t.Helper()
		b, _ := os.ReadFile(path)
		c, err := config.Parse(b)
		if err != nil {
			t.Fatalf("%v\n%s", err, b)
		}
		if !strings.HasPrefix(string(b), "# zfs-tierd configuration\n") {
			t.Errorf("not the template:\n%s", b)
		}
		return c
	}
	for _, args := range [][]string{{"--yes"}, {"tiertest/media"}} {
		if err := os.WriteFile(path, off, 0o644); err != nil {
			t.Fatal(err)
		}
		rc, stdout, stderr := setupRun(t, setupFake(t), path, args...)
		if rc != 0 || !strings.Contains(stdout, "wrote "+path) {
			t.Fatalf("%v: rc %d\n%s\n%s", args, rc, stdout, stderr)
		}
		if c := parsed(); c.Off() || !slices.Contains(c.Names(), "tiertest/media") {
			t.Errorf("%v: datasets %v", args, c.Names())
		}
	}

	if err := os.WriteFile(path, off, 0o644); err != nil {
		t.Fatal(err)
	}
	f := setupFake(t)
	f.On("zpool list -H -o name", "plain\n") // no pool with a special vdev
	rc, stdout, _ := setupRun(t, f, path, "--yes")
	if b, _ := os.ReadFile(path); rc != 0 || !bytes.Equal(b, off) || !strings.Contains(stdout, "left unchanged (tiering stays off)") {
		t.Errorf("nothing ready: rc %d, stdout %s\nfile:\n%s", rc, stdout, b)
	}

	own := []byte("schedule: \"01:00-05:00\"\ndatasets: []\n")
	if err := os.WriteFile(path, own, 0o644); err != nil {
		t.Fatal(err)
	}
	rc, stdout, _ = setupRun(t, setupFake(t), path, "--yes")
	if b, _ := os.ReadFile(path); rc != 0 || !bytes.Equal(b, own) || !strings.Contains(stdout, "exists, left unchanged") {
		t.Errorf("own settings: rc %d, stdout %s\nfile:\n%s", rc, stdout, b)
	}
}
