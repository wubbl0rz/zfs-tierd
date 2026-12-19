package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/lock"
	"zfs-tierd/internal/logx"
	"zfs-tierd/internal/ui"
	"zfs-tierd/internal/zfs"
	"zfs-tierd/internal/zfs/zfstest"
)

// dataset: the configured datasets with their rules, the pool findings
// and what can be added. Nothing is written or changed.
func TestDatasetOverview(t *testing.T) {
	path := writeConfigFile(t, existing, 0o600)
	f := poolFake(t)
	rc, stdout, stderr := runCmd(t, f, path, "dataset")
	want := `DATASET         ENABLED  SSD_VALUE  MIN_AGE  FILE SIZE  PINNED  SNAPSHOT_SHARED  CLONE_SHARED  TREE
tiertest/media  yes      16M        7d       any        -       move             move          1 filesystem
tiertest/gone   yes      16M        24h      any        -       move             move          no such dataset

tiertest: ashift 9 on /var/tmp/tiertest/hdd1.img, mirror-1: slow on 4K disks
`
	if rc != 0 || !strings.HasPrefix(stdout, want[:strings.Index(want, "tiertest: ashift")]) {
		t.Errorf("rc %d stderr %s\ngot\n%s\nwant prefix\n%s", rc, stderr, stdout, want)
	}
	tail := `CAN BE ADDED
  tiertest/data   ready, 3 filesystems
  tiertest/big    ready, sets special_small_blocks
  tiertest/nossb  ready, sets special_small_blocks
  tiertest/enc    locked
                  zfs mount -l tiertest/enc

change: zfs-tierd dataset add|remove DATASET
`
	if !strings.HasSuffix(stdout, tail) || !strings.Contains(stdout, "\ntiertest: ashift 9 on ") {
		t.Errorf("got\n%s\nwant suffix\n%s", stdout, tail)
	}
	if b, _ := os.ReadFile(path); string(b) != existing {
		t.Errorf("config changed:\n%s", b)
	}
	noZFSChange(t, f)

	// Options and rules of every kind.
	path = writeConfigFile(t, `schedule: "02:00-06:00"
emergency:
  enabled: false
batch:
  max_bytes: 1G
  max_open_ratio: 1
rewrite_flags:
  physical: off
hooks:
  after: /usr/local/sbin/ntfy
  timeout: 2m
datasets:
  - name: tiertest/data
    enabled: false
    ssd_value: 1M
    rules:
      min_age: 0
      min_size: 1M
      max_size: 4G
      pinned: ["*.tmp", "cache/"]
      snapshot_shared: skip
      clone_shared: skip
  - name: tiertest/media
    rules:
      min_size: 64K
  - name: tiertest/data/own
    rules:
      max_size: 1G
  - name: tiertest/big/c
`, 0o644)
	_, stdout, _ = runCmd(t, poolFake(t), path, "dataset")
	for _, w := range []string{
		"DATASET            ENABLED  SSD_VALUE  MIN_AGE  FILE SIZE  PINNED        SNAPSHOT_SHARED  CLONE_SHARED  TREE\n" +
			"tiertest/data      no       1M         0        1M–4G      *.tmp cache/  skip             skip          3 filesystems\n" +
			"tiertest/media     yes      16M        24h      ≥ 64K      -             move             move          1 filesystem\n" +
			"tiertest/data/own  yes      16M        24h      ≤ 1G       -             move             move          special_small_blocks=0: opted out\n" +
			"tiertest/big/c     yes      16M        24h      any        -             move             move          part of the tree of tiertest/big\n" +
			"\n" +
			"tiertest/big/c: part of the tree of tiertest/big\n" +
			"  zfs-tierd dataset remove tiertest/big/c\n" +
			"  zfs-tierd dataset add tiertest/big\n\n",
	} {
		if !strings.Contains(stdout, w) {
			t.Errorf("missing\n%s\nin\n%s", w, stdout)
		}
	}
	if strings.Contains(stdout, "  tiertest/data ") || strings.Contains(stdout, "  tiertest/media ") || strings.Contains(stdout, "schedule") {
		t.Errorf("configured datasets listed as addable:\n%s", stdout)
	}

	// An empty datasets list: tiering is off.
	path = writeConfigFile(t, config.Template(nil), 0o644)
	_, stdout, _ = runCmd(t, poolFake(t), path, "dataset")
	if !strings.HasPrefix(stdout, config.OffMsg+"\n  zfs-tierd dataset add DATASET\n\n") || !strings.Contains(stdout, "  tiertest/media  ready\n") {
		t.Errorf("off config:\n%s", stdout)
	}
}

// Without a config: the datasets that can be added and how.
func TestDatasetOverviewNoConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	rc, stdout, stderr := runCmd(t, poolFake(t), path, "dataset")
	if rc != 0 || !strings.HasPrefix(stdout, "no config yet: "+path+"\n  zfs-tierd dataset add DATASET\n\ntiertest: ashift 9") ||
		!strings.Contains(stdout, "CAN BE ADDED\n  tiertest/data   ready, 3 filesystems\n  tiertest/media  ready\n") ||
		!strings.HasSuffix(stdout, "  zfs mount -l tiertest/enc\n") {
		t.Errorf("rc %d stderr %s\n%s", rc, stderr, stdout)
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("config written")
	}
	// No pool with a special vdev.
	f := poolFake(t)
	f.On("zpool list -H -o name", "plain\n")
	_, stdout, _ = runCmd(t, f, path, "dataset")
	if want := "no config yet: " + path + "\n  zfs-tierd dataset add DATASET\n\nCAN BE ADDED: none\n"; stdout != want {
		t.Errorf("got\n%s\nwant\n%s", stdout, want)
	}
}

// dataset in log mode: the same facts as records.
func TestDatasetOverviewLog(t *testing.T) {
	path := writeConfigFile(t, existing, 0o600)
	var e bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&e, nil))
	if rc := cmdDataset(context.Background(), log, nil, &zfs.Client{R: poolFake(t)}, path, nil); rc != 0 {
		t.Fatalf("rc %d\n%s", rc, e.String())
	}
	for _, w := range []string{
		`"msg":"configured dataset","dataset":"tiertest/media","enabled":true,"ssd_value":"16M","min_age":"7d","min_size":"0",` +
			`"max_size":"0","pinned":"","snapshot_shared":"move","clone_shared":"move","filesystems":1}`,
		`"msg":"configured dataset","dataset":"tiertest/gone",`,
		`"tree":"no such dataset"}`,
		`"level":"WARN","msg":"ashift 9 on `,
		`"msg":"dataset can be added","dataset":"tiertest/data","filesystems":3}`,
		`"msg":"dataset not ready for tiering","dataset":"tiertest/nossb","reason":"special_small_blocks not set","fix":"zfs-tierd dataset add tiertest/nossb"}`,
		`"msg":"dataset not ready for tiering","dataset":"tiertest/enc","reason":"locked","fix":"zfs mount -l tiertest/enc"}`,
	} {
		if !strings.Contains(e.String(), w) {
			t.Errorf("missing %s in\n%s", w, e.String())
		}
	}
	if strings.Contains(e.String(), `"msg":"config"`) {
		t.Errorf("global options in the dataset overview:\n%s", e.String())
	}
	var n bytes.Buffer
	log = slog.New(slog.NewJSONHandler(&n, nil))
	c := filepath.Join(t.TempDir(), "c.yaml")
	cmdDataset(context.Background(), log, nil, &zfs.Client{R: poolFake(t)}, c, nil)
	if !strings.Contains(n.String(), `"msg":"no config yet: `+c+`","fix":"zfs-tierd dataset add DATASET"`) {
		t.Errorf("no config:\n%s", n.String())
	}
}

// add: ready datasets go into the existing config (everything else in
// the file stays, also its mode) or into a new one from the template.
func TestDatasetAdd(t *testing.T) {
	noTerminal(t)
	path := writeConfigFile(t, existing, 0o600)
	f := poolFake(t)
	rc, stdout, stderr := runCmd(t, f, path, "dataset add", "tiertest/data", "tiertest/media", "tiertest/data")
	if rc != 0 {
		t.Fatalf("rc %d\n%s\n%s", rc, stdout, stderr)
	}
	want := existing[:strings.Index(existing, "batch:")] +
		config.DatasetEntry(config.TemplateDataset{Name: "tiertest/data", SSDValue: 1 << 20,
			Members: []string{"tiertest/data", "tiertest/data/subvol-101-disk-0", "tiertest/data/subvol-102-disk-0"}}) +
		"batch:\n  max_seconds: 3\n"
	if b, _ := os.ReadFile(path); string(b) != want {
		t.Errorf("got\n%s\nwant\n%s", b, want)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode())
	}
	if want := "tiertest/media: already configured\nadded tiertest/data to " + path + " (3 datasets)\n" +
		"next: zfs-tierd check, zfs-tierd run-once --dry-run\n"; stdout != want {
		t.Errorf("got\n%s\nwant\n%s", stdout, want)
	}
	noZFSChange(t, f)

	// Only configured ones: nothing to do.
	rc, stdout, _ = runCmd(t, poolFake(t), path, "dataset add", "tiertest/media")
	if after, _ := os.ReadFile(path); rc != 0 || string(after) != want || !strings.Contains(stdout, "nothing to add") {
		t.Errorf("rc %d\n%s", rc, stdout)
	}

	// New config from the template.
	path2 := filepath.Join(t.TempDir(), "config.yaml")
	rc, stdout, _ = runCmd(t, poolFake(t), path2, "dataset add", "tiertest/media")
	b, _ := os.ReadFile(path2)
	if got := configNames(t, path2); rc != 0 || !slices.Equal(got, []string{"tiertest/media"}) ||
		!strings.HasPrefix(stdout, "wrote "+path2+" (1 dataset)\n") || !strings.HasPrefix(string(b), "# zfs-tierd configuration. ") {
		t.Errorf("rc %d %v\n%s", rc, got, stdout)
	}
	if !strings.Contains(string(b), "  # tree when added: 1 filesystem (tiertest/media); "+
		"new inheriting children join\n  - name: tiertest/media\n") {
		t.Errorf("tree comment missing:\n%s", b)
	}
}

// The default config of the package: the template with an empty list;
// add fills the list and keeps every comment.
func TestDatasetAddToEmptyList(t *testing.T) {
	noTerminal(t)
	example, err := os.ReadFile("../../deploy/config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	path := writeConfigFile(t, string(example), 0o644)
	rc, stdout, stderr := runCmd(t, poolFake(t), path, "dataset add", "tiertest/media")
	if rc != 0 {
		t.Fatalf("rc %d\n%s\n%s", rc, stdout, stderr)
	}
	b, _ := os.ReadFile(path)
	want := strings.TrimSuffix(string(example), "datasets: []\n") + "datasets:\n" +
		config.DatasetEntry(config.TemplateDataset{Name: "tiertest/media", SSDValue: 16 << 20, Members: []string{"tiertest/media"}})
	if string(b) != want {
		t.Errorf("got\n%s\nwant\n%s", b, want)
	}
}

// add refuses datasets that are not ready with reason and fix, and
// writes nothing; ZFS stays unchanged.
func TestDatasetAddRefuses(t *testing.T) {
	noTerminal(t)
	path := writeConfigFile(t, existing, 0o600)
	f := poolFake(t)
	rc, _, stderr := runCmd(t, f, path, "dataset add", "--yes", "tiertest/data", "tiertest/nossb",
		"tiertest/data/subvol-101-disk-0", "tiertest/enc", "plain/x", "tiertest/", "tiertest/nope", "nopool/x",
		"tiertest/nossb/child", "tiertest/data/own", "tiertest/data/own/x")
	if b, _ := os.ReadFile(path); rc != 1 || string(b) != existing {
		t.Errorf("rc %d\n%s", rc, b)
	}
	for _, w := range []string{
		"error: tiertest/data/subvol-101-disk-0: part of the tree of tiertest/data\n  zfs-tierd dataset add tiertest/data\n",
		"error: tiertest/enc: locked\n  zfs mount -l tiertest/enc\n",
		"error: plain/x: pool has no special vdev\n",
		"error: tiertest: pool root without special_small_blocks: add a dataset below it\n",
		"error: tiertest/nope: no such dataset\n",
		"error: nopool/x: no such dataset\n",
		"error: tiertest/nossb/child: part of the tree of tiertest/nossb\n  zfs-tierd dataset add tiertest/nossb\n",
		"error: tiertest/data/own: special_small_blocks=0: opted out\n",
		"error: tiertest/data/own/x: special_small_blocks=0 inherited from tiertest/data/own\n",
		"error: nothing written",
	} {
		if !strings.Contains(stderr, w) {
			t.Errorf("missing %q in\n%s", w, stderr)
		}
	}
	if strings.Contains(stderr, "tiertest/nossb:") || strings.Contains(stderr, "tiertest/data:") {
		t.Errorf("ready or settable dataset refused:\n%s", stderr)
	}
	noZFSChange(t, f)

	// A member of a configured tree is tiered already.
	path = writeConfigFile(t, "datasets:\n  - name: tiertest/data\n", 0o600)
	rc, _, stderr = runCmd(t, poolFake(t), path, "dataset add", "tiertest/data/subvol-101-disk-0/")
	if rc != 1 || !strings.Contains(stderr, "error: tiertest/data/subvol-101-disk-0: part of the tree of tiertest/data: already tiered\n") ||
		strings.Contains(stderr, "zfs-tierd dataset add") {
		t.Errorf("rc %d\n%s", rc, stderr)
	}

	// A configured member of the tree would overlap with it: removed first.
	path = writeConfigFile(t, "datasets:\n  - name: tiertest/data/subvol-102-disk-0\n", 0o600)
	rc, _, stderr = runCmd(t, poolFake(t), path, "dataset add", "tiertest/data/subvol-101-disk-0")
	if rc != 1 || !strings.Contains(stderr, "error: tiertest/data/subvol-101-disk-0: part of the tree of tiertest/data\n"+
		"  zfs-tierd dataset remove tiertest/data/subvol-102-disk-0\n  zfs-tierd dataset add tiertest/data\n") {
		t.Errorf("rc %d\n%s", rc, stderr)
	}

	// The root itself is refused too: adding it would overlap.
	cfg := "datasets:\n  - name: tiertest/data/subvol-102-disk-0\n"
	path = writeConfigFile(t, cfg, 0o600)
	f = poolFake(t)
	rc, _, stderr = runCmd(t, f, path, "dataset add", "--yes", "tiertest/data")
	if b, _ := os.ReadFile(path); rc != 1 || string(b) != cfg || !strings.Contains(stderr, "error: tiertest/data: tiertest/data/subvol-102-disk-0 is in its tree\n"+
		"  zfs-tierd dataset remove tiertest/data/subvol-102-disk-0\n  zfs-tierd dataset add tiertest/data\n") {
		t.Errorf("rc %d\n%s\n%s", rc, stderr, b)
	}
	noZFSChange(t, f)
}

// A dataset that only lacks special_small_blocks: without a terminal
// and without --yes the error names --yes (exit 2, nothing changed).
func TestDatasetAddSSBNoTerminal(t *testing.T) {
	noTerminal(t)
	path := writeConfigFile(t, existing, 0o600)
	f := poolFake(t)
	rc, stdout, stderr := runCmd(t, f, path, "dataset add", "tiertest/data", "tiertest/nossb", "tiertest/big")
	if b, _ := os.ReadFile(path); rc != 2 || string(b) != existing {
		t.Errorf("rc %d\n%s", rc, b)
	}
	if w := "error: tiertest/nossb, tiertest/big need special_small_blocks=16M, no terminal to ask\n" +
		"  zfs-tierd dataset add --yes tiertest/data tiertest/nossb tiertest/big\n"; !strings.Contains(stderr, w) {
		t.Errorf("missing %q in\n%s\n%s", w, stderr, stdout)
	}
	noZFSChange(t, f)
}

// The plan of setting special_small_blocks: the commands, the children
// that join, zvols below; --yes runs it without asking, a terminal asks
// (only y and yes run it).
func TestDatasetAddSSB(t *testing.T) {
	for _, tc := range []struct{ answer, flag string }{{"", "--yes"}, {"y\n", ""}, {"N\n", ""}, {"\n", ""}, {"", ""}} {
		path := writeConfigFile(t, existing, 0o600)
		if tc.flag == "" {
			terminal(t, tc.answer)
		} else {
			noTerminal(t)
		}
		f := poolFake(t)
		f.On(treeCmd+"tiertest/nossb", zfstest.GetJSON(treeProps("tiertest/nossb", "filesystem", "default")+
			treeProps("tiertest/nossb/child", "filesystem", "default")+
			treeProps("tiertest/nossb/vm-1-disk-0", "volume", "default")+
			treeProps("tiertest/nossb/vm-2-disk-0", "volume", "local")))
		f.On("zfs set special_small_blocks=16M tiertest/nossb", "")
		args := []string{"tiertest/nossb"}
		if tc.flag != "" {
			args = append(args, tc.flag)
		}
		rc, stdout, stderr := runCmd(t, f, path, "dataset add", args...)
		plan := "dataset add will run:\n  zfs set special_small_blocks=16M tiertest/nossb\n" +
			"tiertest/nossb: 1 child filesystem joins its tree:\n" +
			"    tiertest/nossb/child\n" +
			"warning: 1 zvol below tiertest/nossb would stay on the SSD:\n" +
			"    zfs set special_small_blocks=0 tiertest/nossb/vm-1-disk-0\n"
		if tc.flag == "" {
			plan += "Set special_small_blocks and add 1 dataset? [y/N] "
		}
		if !strings.HasPrefix(stdout, plan) {
			t.Errorf("%q %s: got\n%s\nwant prefix\n%s", tc.answer, tc.flag, stdout, plan)
		}
		set := slices.Contains(f.Calls, "zfs set special_small_blocks=16M tiertest/nossb")
		b, _ := os.ReadFile(path)
		if tc.answer != "y\n" && tc.flag == "" {
			if rc != 1 || set || string(b) != existing || !strings.HasSuffix(stdout, "aborted\n") {
				t.Errorf("%q: rc %d set %v\n%s\n%s", tc.answer, rc, set, stdout, stderr)
			}
			continue
		}
		if rc != 0 || !set || !strings.Contains(stdout, "set special_small_blocks=16M on tiertest/nossb\nadded tiertest/nossb to ") {
			t.Errorf("%q %s: rc %d set %v\n%s\n%s", tc.answer, tc.flag, rc, set, stdout, stderr)
		}
		cfg, err := config.Parse(b)
		if err != nil || !slices.Equal(cfg.Names(), []string{"tiertest/media", "tiertest/gone", "tiertest/nossb"}) ||
			cfg.Datasets[2].SSDValue != 16<<20 {
			t.Errorf("config %v %+v\n%s", err, cfg, b)
		}
	}
}

// remove: the entries go with the comment lines above them, the rest of
// the file stays; the undo hint for a local special_small_blocks; ZFS is
// never changed.
func TestDatasetRemove(t *testing.T) {
	path := writeConfigFile(t, existing, 0o600)
	f := zfstest.New(t)
	f.On("zfs get -H -p -o value,source zfs-tierd:window tiertest/media", "-\t-\n")
	f.On("zfs get -H -p -o value,source special_small_blocks tiertest/media", "16777216\tlocal\n")
	f.Fail("zfs get -H -p -o value,source zfs-tierd:window tiertest/gone", "cannot open 'tiertest/gone': dataset does not exist")
	f.Fail("zfs get -H -p -o value,source special_small_blocks tiertest/gone", "cannot open 'tiertest/gone': dataset does not exist")
	rc, stdout, stderr := runCmd(t, f, path, "dataset remove", "tiertest/media", "tiertest/gone")
	if rc != 0 {
		t.Fatalf("rc %d\n%s\n%s", rc, stdout, stderr)
	}
	want := "# hand-made\nschedule: \"01:00-05:00\"   # short nights\n\ndatasets:\nbatch:\n  max_seconds: 3\n"
	if b, _ := os.ReadFile(path); string(b) != want {
		t.Errorf("got\n%s\nwant\n%s", b, want)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode())
	}
	if want := "removed tiertest/media, tiertest/gone from " + path + " (0 datasets)\n" +
		"tiertest/media still writes to the SSD\n  zfs inherit special_small_blocks tiertest/media\n" +
		"next: zfs-tierd check, zfs-tierd run-once --dry-run\n"; stdout != want {
		t.Errorf("got\n%s\nwant\n%s", stdout, want)
	}
	noZFSChange(t, f)

	// A window left open by a crash: warned, with the command that closes it.
	path = writeConfigFile(t, existing, 0o600)
	f = zfstest.New(t)
	f.On("zfs get -H -p -o value,source zfs-tierd:window tiertest/media", "16777216,local\tlocal\n")
	f.On("zfs get -H -p -o value,source special_small_blocks tiertest/media", "0\tlocal\n")
	if rc, stdout, stderr := runCmd(t, f, path, "dataset remove", "tiertest/media"); rc != 0 ||
		!strings.Contains(stdout, "warning: tiertest/media still has an open window\n  zfs-tierd recover --all\n") {
		t.Errorf("rc %d\n%s\n%s", rc, stdout, stderr)
	}
	noZFSChange(t, f)

	// The window of a run in progress (it holds the mover lock): that
	// run closes it, no recover fix (chaos 2026-12-19).
	defer func(l string) { writerLock = l }(writerLock)
	writerLock = filepath.Join(t.TempDir(), "lock")
	l, err := lock.TryLock(writerLock)
	if err != nil {
		t.Fatal(err)
	}
	path = writeConfigFile(t, existing, 0o600)
	f = zfstest.New(t)
	f.On("zfs get -H -p -o value,source zfs-tierd:window tiertest/media", "16777216,local\tlocal\n")
	if rc, stdout, stderr := runCmd(t, f, path, "dataset remove", "tiertest/media"); rc != 0 || strings.Contains(stdout+stderr, "recover") ||
		!strings.Contains(stdout, "tiertest/media: window of the run in progress\n"+
			"  zfs inherit special_small_blocks tiertest/media   # after the run\n") {
		t.Errorf("run in progress: rc %d\n%s\n%s", rc, stdout, stderr)
	}
	l.Unlock()
	writerLock = ""

	// An inherited value needs no undo.
	path = writeConfigFile(t, existing, 0o600)
	f = zfstest.New(t)
	f.On("zfs get -H -p -o value,source zfs-tierd:window tiertest/media", "-\t-\n")
	f.On("zfs get -H -p -o value,source special_small_blocks tiertest/media", "16777216\tinherited from tiertest\n")
	if _, stdout, _ := runCmd(t, f, path, "dataset remove", "tiertest/media"); strings.Contains(stdout, "undo") {
		t.Errorf("undo hint for an inherited value:\n%s", stdout)
	}
}

// remove refuses a dataset that is not in the config, and a missing
// config; nothing is written.
func TestDatasetRemoveUnknown(t *testing.T) {
	path := writeConfigFile(t, existing, 0o600)
	f := zfstest.New(t)
	rc, _, stderr := runCmd(t, f, path, "dataset remove", "tiertest/media", "tiertest/nope")
	if b, _ := os.ReadFile(path); rc != 1 || string(b) != existing ||
		!strings.Contains(stderr, "tiertest/nope: not in the config  path="+path) || len(f.Calls) != 0 {
		t.Errorf("rc %d calls %v\n%s\n%s", rc, f.Calls, stderr, b)
	}
	missing := filepath.Join(t.TempDir(), "config.yaml")
	rc, _, stderr = runCmd(t, f, missing, "dataset remove", "tiertest/media")
	if _, err := os.Stat(missing); rc != 1 || err == nil || !strings.Contains(stderr, "error: no config yet: "+missing+"\n  zfs-tierd dataset\n") {
		t.Errorf("rc %d\n%s", rc, stderr)
	}
}

// A tree where zfs rewrite has no effect (nopwrite on the root, dedup on
// a member) cannot be added; the overview shows the reason and the fix.
func TestDatasetHidesNoEffect(t *testing.T) {
	t.Cleanup(func() { fsOverride = map[string]map[string]string{} })
	fsOverride = map[string]map[string]string{
		"tiertest/media":                  {"checksum": "sha256"},
		"tiertest/data/subvol-102-disk-0": {"dedup": "on"},
	}
	_, stdout, _ := runCmd(t, poolFake(t), filepath.Join(t.TempDir(), "c.yaml"), "dataset")
	for _, w := range []string{
		"  tiertest/data   tiertest/data/subvol-102-disk-0: dedup=on: zfs rewrite has no effect\n",
		"                  zfs set dedup=off tiertest/data/subvol-102-disk-0   # moved files lose dedup",
		"  tiertest/media  checksum=sha256 with compression: zfs rewrite has no effect (nopwrite)\n",
		"                  zfs set checksum=on tiertest/media\n",
	} {
		if !strings.Contains(stdout, w) {
			t.Errorf("lacks %q:\n%s", w, stdout)
		}
	}
	noTerminal(t)
	if rc, _, stderr := runCmd(t, poolFake(t), filepath.Join(t.TempDir(), "c.yaml"), "dataset add", "tiertest/media"); rc != 1 ||
		!strings.Contains(stderr, "tiertest/media: checksum=sha256 with compression: zfs rewrite has no effect (nopwrite)\n  zfs set checksum=on tiertest/media\n") {
		t.Errorf("rc %d\n%s", rc, stderr)
	}
}

// dataset add and explain read only the pool of their datasets: the
// pool checks (zdb reads every disk of a pool) and the other pools are
// left alone; the dataset list still checks every pool.
func TestDatasetAddReadsOnlyItsPool(t *testing.T) {
	noTerminal(t)
	f := poolFake(t)
	var o, e bytes.Buffer
	log := slog.New(logx.NewPretty(&e, slog.LevelInfo, false))
	path := filepath.Join(t.TempDir(), "config.yaml")
	if rc := cmdDatasetAdd(context.Background(), log, ui.New(&o, &e, false, false, false), &zfs.Client{R: f}, path, false,
		[]string{"tiertest/media"}); rc != 0 {
		t.Fatalf("rc %d\n%s", rc, e.String())
	}
	for _, c := range f.Calls {
		if strings.HasPrefix(c, "zdb") || strings.HasSuffix(c, " plain") {
			t.Errorf("dataset add ran %q", c)
		}
	}
	f.Calls = nil
	if _, err := scanCandidates(context.Background(), slog.New(slog.DiscardHandler), &zfs.Client{R: f}, testEnv, nil); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(f.Calls, func(c string) bool { return strings.HasPrefix(c, "zdb") }) ||
		!slices.Contains(f.Calls, "zpool status -j --json-int plain") {
		t.Errorf("the list did not check every pool: %q", f.Calls)
	}
}

// A pool exported or destroyed between zpool list and reading it is
// skipped (INFO); only a named dataset in it is an error.
func TestDatasetPoolVanishes(t *testing.T) {
	noTerminal(t)
	run := func(r zfs.Runner, args ...string) (int, string) {
		var o, e bytes.Buffer
		log := slog.New(logx.NewPretty(&e, slog.LevelInfo, false))
		path := filepath.Join(t.TempDir(), "config.yaml")
		rc := cmdDatasetAdd(context.Background(), log, ui.New(&o, &e, false, false, false), &zfs.Client{R: r}, path, false, args)
		return rc, e.String()
	}

	// Gone before zpool status: the list skips it, the others are read.
	f := poolFake(t)
	f.On("zpool list -H -o name", "tiertest\nplain\ngone\n")
	r := &vanishRunner{Fake: f, pool: "gone", trigger: "zpool status -j --json-int gone"}
	var logs bytes.Buffer
	sc0, err := scanCandidates(context.Background(), slog.New(logx.NewPretty(&logs, slog.LevelInfo, false)), &zfs.Client{R: r}, testEnv, nil)
	if err != nil || sc0.find("tiertest/media") == nil || !strings.Contains(logs.String(), poolGoneMsg) ||
		!strings.Contains(logs.String(), "pool=gone") {
		t.Errorf("err %v, log:\n%s", err, logs.String())
	}
	// dataset add reads only the pool of its dataset: the other one
	// vanishing does not matter.
	f = poolFake(t)
	f.On("zpool list -H -o name", "tiertest\nplain\ngone\n")
	r = &vanishRunner{Fake: f, pool: "gone", trigger: "zpool status -j --json-int gone"}
	rc, log := run(r, "tiertest/media")
	if rc != 0 || strings.Contains(log, poolGoneMsg) {
		t.Errorf("rc %d, log:\n%s", rc, log)
	}

	// Gone after its pool checks: a named dataset in it is refused, the
	// checks' findings on it are dropped.
	r = &vanishRunner{Fake: poolFake(t), pool: "tiertest", trigger: propsCmd + "tiertest"}
	rc, log = run(r, "tiertest/media")
	for _, w := range []string{poolGoneMsg, "tiertest/media: pool tiertest gone while it was read\n"} {
		if rc != 1 || !strings.Contains(log, w) {
			t.Errorf("rc %d, missing %q in\n%s", rc, w, log)
		}
	}
	r = &vanishRunner{Fake: poolFake(t), pool: "tiertest", trigger: propsCmd + "tiertest"}
	sc, err := scanCandidates(context.Background(), slog.New(slog.DiscardHandler), &zfs.Client{R: r}, testEnv, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(sc.pool) != 0 || len(sc.cands) != 0 || sc.pools["tiertest"] {
		t.Errorf("pool findings %+v, %d candidates", sc.pool, len(sc.cands))
	}

	// Any other error still aborts.
	f = poolFake(t)
	f.Fail(propsCmd+"tiertest", "cannot get properties: I/O error")
	if rc, log := run(f, "tiertest/media"); rc != 1 || !strings.Contains(log, "cannot list datasets") {
		t.Errorf("rc %d, log:\n%s", rc, log)
	}
}

// mountTable makes the mount table of dataset arguments one with
// tiertest/media at dir/media (an existing directory) and tmpfs at dir.
func mountTable(t *testing.T) (dir string) {
	dir = t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "media", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	mi := filepath.Join(t.TempDir(), "mountinfo")
	text := "1 0 0:1 / / rw - ext4 /dev/root rw\n" +
		"2 1 0:2 / " + dir + " rw - tmpfs tmpfs rw\n" +
		"3 2 0:3 / " + dir + "/media rw - zfs tiertest/media rw\n"
	if err := os.WriteFile(mi, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	old := datasetMountInfo
	datasetMountInfo = mi
	t.Cleanup(func() { datasetMountInfo = old })
	return dir
}

// A trailing "/" goes; a path is the dataset mounted there.
func TestDatasetArg(t *testing.T) {
	dir := mountTable(t)
	for _, tc := range []struct{ arg, want, err string }{
		{"tiertest/media", "tiertest/media", ""},
		{"tiertest/media/", "tiertest/media", ""},
		{"tiertest//", "tiertest", ""},
		{dir + "/media", "tiertest/media", ""},
		{dir + "/media/", "tiertest/media", ""},
		{dir + "/media/sub", "", "not a dataset mountpoint, inside tiertest/media"},
		{dir, "", "not a dataset mountpoint"},
		{dir + "/nope", "", "no such file or directory"},
	} {
		got, err := datasetArg(tc.arg)
		if got != tc.want || (err == nil) != (tc.err == "") || err != nil && err.Error() != tc.err {
			t.Errorf("%s: %q, %v; want %q, %q", tc.arg, got, err, tc.want, tc.err)
		}
	}
}

// add, remove and config set take a mountpoint or a trailing "/".
func TestDatasetPathArgs(t *testing.T) {
	noTerminal(t)
	dir := mountTable(t)
	path := filepath.Join(t.TempDir(), "config.yaml")
	rc, stdout, stderr := runCmd(t, poolFake(t), path, "dataset add", dir+"/media")
	if got := configNames(t, path); rc != 0 || !slices.Equal(got, []string{"tiertest/media"}) {
		t.Errorf("add: rc %d %v\n%s%s", rc, got, stdout, stderr)
	}
	rc, _, stderr = runCmd(t, poolFake(t), path, "dataset add", dir+"/media/sub", "tiertest/data/")
	if got := configNames(t, path); rc != 1 || !slices.Equal(got, []string{"tiertest/media"}) ||
		!strings.Contains(stderr, "error: "+dir+"/media/sub: not a dataset mountpoint, inside tiertest/media\n") {
		t.Errorf("add of a directory: rc %d %v\n%s", rc, got, stderr)
	}

	var o, e bytes.Buffer
	log := slog.New(logx.NewPretty(&e, slog.LevelWarn, false))
	if rc := cmdConfigSet(log, ui.New(&o, &e, false, false, false), path,
		[]string{dir + "/media/", "rules.min_age", "7d"}); rc != 0 || !strings.Contains(o.String(), "tiertest/media rules.min_age: 24h → 7d\n") {
		t.Errorf("config set: rc %d\n%s%s", rc, o.String(), e.String())
	}
	f := zfstest.New(t)
	f.On("zfs get -H -p -o value,source zfs-tierd:window tiertest/media", "-\t-\n")
	f.On("zfs get -H -p -o value,source special_small_blocks tiertest/media", "16777216\tlocal\n")
	rc, stdout, stderr = runCmd(t, f, path, "dataset remove", dir+"/media")
	if got := configNames(t, path); rc != 0 || len(got) != 0 {
		t.Errorf("remove: rc %d %v\n%s%s", rc, got, stdout, stderr)
	}
}

// config set names the argument it cannot resolve.
func TestConfigSetPathError(t *testing.T) {
	dir := mountTable(t)
	var o, e bytes.Buffer
	log := slog.New(logx.NewPretty(&e, slog.LevelWarn, false))
	path := writeConfigFile(t, existing, 0o600)
	if rc := cmdConfigSet(log, ui.New(&o, &e, false, false, false), path, []string{dir + "/media/sub", "enabled", "false"}); rc != 1 ||
		!strings.Contains(e.String(), "error: "+dir+"/media/sub: not a dataset mountpoint, inside tiertest/media\n") {
		t.Errorf("rc %d\n%s", rc, e.String())
	}
	if b, _ := os.ReadFile(path); string(b) != existing {
		t.Errorf("config changed:\n%s", b)
	}
}
