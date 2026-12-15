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

func poolFake(t *testing.T) *zfstest.Fake {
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

func TestShortSize(t *testing.T) {
	for n, want := range map[uint64]string{
		0: "0B", 512: "512B", 1024: "1K", 1536: "1.5K", 12 << 30: "12G", 10<<40 + 1<<39: "10.5T", 200 << 20: "200M",
	} {
		if got := shortSize(n); got != want {
			t.Errorf("%d: %q, want %q", n, got, want)
		}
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

func writeConfigFile(t *testing.T, text string, perm os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(text), perm); err != nil {
		t.Fatal(err)
	}
	return path
}

// noTerminal makes stdin no terminal for the test; terminal(answer)
// makes it one that answers the question with answer.
func noTerminal(t *testing.T) {
	stdinTerminal = func() bool { return false }
	t.Cleanup(func() { stdinTerminal = func() bool { return isTerminal(os.Stdin) } })
}

func terminal(t *testing.T, answer string) {
	stdinTerminal = func() bool { return true }
	confirmInput = strings.NewReader(answer)
	t.Cleanup(func() {
		stdinTerminal = func() bool { return isTerminal(os.Stdin) }
		confirmInput = os.Stdin
	})
}

// runConfig runs a config command with the human output.
func runConfig(t *testing.T, f zfs.Runner, path string, sub string, args ...string) (rc int, stdout, stderr string) {
	t.Helper()
	var o, e bytes.Buffer
	out := ui.New(&o, &e, false, false, false)
	log := slog.New(logx.NewPretty(&e, slog.LevelWarn, false))
	c := &zfs.Client{R: f}
	yes := slices.Contains(args, "--yes")
	args = slices.DeleteFunc(slices.Clone(args), func(a string) bool { return a == "--yes" })
	switch sub {
	case "":
		rc = cmdConfig(context.Background(), log, out, c, path)
	case "add":
		rc = cmdConfigAdd(context.Background(), log, out, c, path, yes, args)
	case "remove":
		rc = cmdConfigRemove(context.Background(), log, out, c, path, args)
	default:
		t.Fatalf("unknown subcommand %s", sub)
	}
	return rc, o.String(), e.String()
}

func noZFSChange(t *testing.T, f *zfstest.Fake) {
	t.Helper()
	for _, c := range f.Calls {
		if strings.HasPrefix(c, "zfs set") || strings.HasPrefix(c, "zfs inherit") {
			t.Errorf("changed ZFS: %s", c)
		}
	}
}

func TestScanCandidates(t *testing.T) {
	sc, err := scanCandidates(context.Background(), slog.New(slog.DiscardHandler), &zfs.Client{R: poolFake(t)}, testEnv)
	if err != nil {
		t.Fatal(err)
	}
	if len(sc.pool) != 1 || !strings.HasPrefix(sc.pool[0].Msg, "ashift 9 on ") {
		t.Errorf("pool findings %+v", sc.pool)
	}
	var got []string
	for _, d := range sc.cands {
		got = append(got, fmt.Sprintf("%s %d %d", d.name, d.state, len(d.members)))
	}
	want := []string{"tiertest/data 0 3", "tiertest/media 0 1", "tiertest/big 1 2", "tiertest/enc 2 1", "tiertest/nossb 1 2"}
	if !slices.Equal(got, want) {
		t.Errorf("candidates (name state members)\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// The overview: global options with their defaults, the datasets, the
// pool findings and what can be added. Nothing is written or changed.
func TestConfigOverview(t *testing.T) {
	path := writeConfigFile(t, existing, 0o600)
	f := poolFake(t)
	rc, stdout, stderr := runConfig(t, f, path, "")
	want := "config: " + path + `
  schedule       01:00-05:00
  batch          512 MiB / 3s, open 50%
  emergency      on: 90% → 75%, min_age 1h, cooldown 2h
  rewrite_flags  physical auto, skip_cloned auto

DATASET         ENABLED  SSD_VALUE  MIN_AGE  SIZE  PINNED  SNAPSHOTS  TREE
tiertest/media  yes      16M        7d       any   -       move       1 filesystem
tiertest/gone   yes      16M        24h      any   -       move       missing

tiertest: ashift 9 on /var/tmp/tiertest/hdd1.img, mirror-1: slow on 4K disks
`
	if rc != 0 || !strings.HasPrefix(stdout, want[:strings.Index(want, "tiertest: ashift")]) {
		t.Errorf("rc %d stderr %s\ngot\n%s\nwant prefix\n%s", rc, stderr, stdout, want)
	}
	tail := `CAN BE ADDED
  tiertest/data   ready, 3 filesystems
  tiertest/big    recordsize 4M of tiertest/big/c is above special_small_blocks 1M (config add asks to set it)
  tiertest/nossb  special_small_blocks not set (config add asks to set it)
  tiertest/enc    locked, load the key first
                  zfs mount -l tiertest/enc

change: zfs-tierd config add|remove DATASET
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
  - name: tiertest/media
    rules:
      min_size: 64K
  - name: tiertest/data/own
    rules:
      max_size: 1G
`, 0o644)
	_, stdout, _ = runConfig(t, poolFake(t), path, "")
	for _, w := range []string{
		"  batch          1 GiB / 5s, open 100%\n  emergency      off\n  rewrite_flags  physical off, skip_cloned auto\n" +
			"  hooks.after    /usr/local/sbin/ntfy, timeout 2m\n\n",
		"DATASET            ENABLED  SSD_VALUE  MIN_AGE  SIZE   PINNED        SNAPSHOTS  TREE\n" +
			"tiertest/data      no       1M         0        1M–4G  *.tmp cache/  skip       3 filesystems\n" +
			"tiertest/media     yes      16M        24h      ≥ 64K  -             move       1 filesystem\n" +
			"tiertest/data/own  yes      16M        24h      ≤ 1G   -             move       no longer a tree root (special_small_blocks=0)\n",
	} {
		if !strings.Contains(stdout, w) {
			t.Errorf("missing\n%s\nin\n%s", w, stdout)
		}
	}
	if strings.Contains(stdout, "  tiertest/data ") || strings.Contains(stdout, "  tiertest/media ") {
		t.Errorf("configured datasets listed as addable:\n%s", stdout)
	}

	// An empty datasets list: tiering is off.
	path = writeConfigFile(t, config.Template(nil), 0o644)
	_, stdout, _ = runConfig(t, poolFake(t), path, "")
	if !strings.Contains(stdout, "\nno datasets: tiering is off\n") || !strings.Contains(stdout, "  tiertest/media  ready\n") {
		t.Errorf("off config:\n%s", stdout)
	}
}

// Without a config: the datasets that can be added and how.
func TestConfigOverviewNoConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	rc, stdout, stderr := runConfig(t, poolFake(t), path, "")
	if rc != 0 || !strings.HasPrefix(stdout, "no config yet ("+path+")\n\ntiertest: ashift 9") ||
		!strings.Contains(stdout, "CAN BE ADDED\n  tiertest/data   ready, 3 filesystems\n  tiertest/media  ready\n") ||
		!strings.HasSuffix(stdout, "\nadd one with: zfs-tierd config add DATASET\n") {
		t.Errorf("rc %d stderr %s\n%s", rc, stderr, stdout)
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("config written")
	}
	// No pool with a special vdev.
	f := poolFake(t)
	f.On("zpool list -H -o name", "plain\n")
	_, stdout, _ = runConfig(t, f, path, "")
	if want := "no config yet (" + path + ")\n\nCAN BE ADDED: none\n\nadd one with: zfs-tierd config add DATASET\n"; stdout != want {
		t.Errorf("got\n%s\nwant\n%s", stdout, want)
	}
}

// The overview in log mode: the same facts as records.
func TestConfigOverviewLog(t *testing.T) {
	path := writeConfigFile(t, existing, 0o600)
	var e bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&e, nil))
	if rc := cmdConfig(context.Background(), log, nil, &zfs.Client{R: poolFake(t)}, path); rc != 0 {
		t.Fatalf("rc %d\n%s", rc, e.String())
	}
	for _, w := range []string{
		`"msg":"config","path":"` + path + `","schedule":"01:00-05:00","batch_max_bytes":536870912,"batch_max_seconds":3,` +
			`"batch_max_open_ratio":0.5,"emergency_enabled":true,"emergency_start_at":"90%","emergency_stop_at":"75%",` +
			`"emergency_min_age":"1h","emergency_cooldown":"2h","rewrite_physical":"auto","rewrite_skip_cloned":"auto","datasets":2}`,
		`"msg":"configured dataset","dataset":"tiertest/media","enabled":true,"ssd_value":"16M","min_age":"7d","min_size":"0",` +
			`"max_size":"0","pinned":"","snapshot_shared":"move","filesystems":1}`,
		`"msg":"configured dataset","dataset":"tiertest/gone",`,
		`"tree":"missing"}`,
		`"level":"WARN","msg":"ashift 9 on `,
		`"msg":"dataset can be added","dataset":"tiertest/data","filesystems":3}`,
		`"msg":"dataset not ready for tiering","dataset":"tiertest/nossb","reason":"special_small_blocks not set","fix":"zfs-tierd config add tiertest/nossb"}`,
		`"msg":"dataset not ready for tiering","dataset":"tiertest/enc","reason":"locked, load the key first","fix":"zfs mount -l tiertest/enc"}`,
	} {
		if !strings.Contains(e.String(), w) {
			t.Errorf("missing %s in\n%s", w, e.String())
		}
	}
	if strings.Contains(e.String(), "configured hook") {
		t.Errorf("hooks without hooks:\n%s", e.String())
	}
	// The hooks that are set, one record each.
	e.Reset()
	path = writeConfigFile(t, existing+"hooks:\n  before: /usr/local/sbin/pre\n  after: /usr/local/sbin/ntfy\n", 0o600)
	cmdConfig(context.Background(), log, nil, &zfs.Client{R: poolFake(t)}, path)
	for _, w := range []string{
		`"msg":"configured hook","hook":"before","path":"/usr/local/sbin/pre","timeout":"1m"}`,
		`"msg":"configured hook","hook":"after","path":"/usr/local/sbin/ntfy","timeout":"1m"}`,
	} {
		if !strings.Contains(e.String(), w) {
			t.Errorf("missing %s in\n%s", w, e.String())
		}
	}
	var n bytes.Buffer
	log = slog.New(slog.NewJSONHandler(&n, nil))
	cmdConfig(context.Background(), log, nil, &zfs.Client{R: poolFake(t)}, filepath.Join(t.TempDir(), "c.yaml"))
	if !strings.Contains(n.String(), `"msg":"no config yet",`) || !strings.Contains(n.String(), `"fix":"zfs-tierd config add DATASET"`) {
		t.Errorf("no config:\n%s", n.String())
	}
}

// add: ready datasets go into the existing config (everything else in
// the file stays, also its mode) or into a new one from the template.
func TestConfigAdd(t *testing.T) {
	noTerminal(t)
	path := writeConfigFile(t, existing, 0o600)
	f := poolFake(t)
	rc, stdout, stderr := runConfig(t, f, path, "add", "tiertest/data", "tiertest/media", "tiertest/data")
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
		"next: zfs-tierd check, zfs-tierd run-once --dry-run, then systemctl reload zfs-tierd\n"; stdout != want {
		t.Errorf("got\n%s\nwant\n%s", stdout, want)
	}
	noZFSChange(t, f)

	// Only configured ones: nothing to do.
	rc, stdout, _ = runConfig(t, poolFake(t), path, "add", "tiertest/media")
	if after, _ := os.ReadFile(path); rc != 0 || string(after) != want || !strings.Contains(stdout, "nothing to add") {
		t.Errorf("rc %d\n%s", rc, stdout)
	}

	// New config from the template.
	path2 := filepath.Join(t.TempDir(), "config.yaml")
	rc, stdout, _ = runConfig(t, poolFake(t), path2, "add", "tiertest/media")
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
func TestConfigAddToEmptyList(t *testing.T) {
	noTerminal(t)
	example, err := os.ReadFile("../../deploy/config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	path := writeConfigFile(t, string(example), 0o644)
	rc, stdout, stderr := runConfig(t, poolFake(t), path, "add", "tiertest/media")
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
func TestConfigAddRefuses(t *testing.T) {
	noTerminal(t)
	path := writeConfigFile(t, existing, 0o600)
	f := poolFake(t)
	rc, _, stderr := runConfig(t, f, path, "add", "--yes", "tiertest/data", "tiertest/nossb",
		"tiertest/data/subvol-101-disk-0", "tiertest/enc", "plain/x")
	if b, _ := os.ReadFile(path); rc != 1 || string(b) != existing {
		t.Errorf("rc %d\n%s", rc, b)
	}
	for _, w := range []string{
		"tiertest/data/subvol-101-disk-0: not ready for tiering, not added  reason=\"no longer a tree root (in the tree of tiertest/data)\"",
		"tiertest/enc: not ready for tiering, not added  reason=\"locked, load the key first\"\n  zfs mount -l tiertest/enc\n",
		"plain/x: not ready for tiering, not added  reason=\"pool has no special vdev\"",
		"nothing written",
	} {
		if !strings.Contains(stderr, w) {
			t.Errorf("missing %q in\n%s", w, stderr)
		}
	}
	if strings.Contains(stderr, "tiertest/nossb") {
		t.Errorf("settable dataset refused:\n%s", stderr)
	}
	noZFSChange(t, f)
}

// A dataset that only lacks special_small_blocks: without a terminal
// and without --yes the error names --yes (exit 2, nothing changed).
func TestConfigAddSSBNoTerminal(t *testing.T) {
	noTerminal(t)
	path := writeConfigFile(t, existing, 0o600)
	f := poolFake(t)
	rc, stdout, stderr := runConfig(t, f, path, "add", "tiertest/data", "tiertest/nossb", "tiertest/big")
	if b, _ := os.ReadFile(path); rc != 2 || string(b) != existing {
		t.Errorf("rc %d\n%s", rc, b)
	}
	if w := "tiertest/nossb, tiertest/big need special_small_blocks=16M; confirm with --yes"; !strings.Contains(stderr, w) {
		t.Errorf("missing %q in\n%s\n%s", w, stderr, stdout)
	}
	noZFSChange(t, f)
}

// The plan of setting special_small_blocks: the commands, the children
// that join, zvols below; --yes runs it without asking, a terminal asks
// (only y and yes run it).
func TestConfigAddSSB(t *testing.T) {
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
		rc, stdout, stderr := runConfig(t, f, path, "add", args...)
		plan := "config add will run:\n  zfs set special_small_blocks=16M tiertest/nossb\n" +
			"tiertest/nossb: 1 child filesystem joins its tree:\n" +
			"    tiertest/nossb/child\n" +
			"warning: 1 zvol below tiertest/nossb would inherit special_small_blocks=16M " +
			"and stay on the SSD. To exclude them first:\n" +
			"    zfs set special_small_blocks=0 tiertest/nossb/vm-1-disk-0\n"
		if tc.flag == "" {
			plan += "Continue? [y/N] "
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
func TestConfigRemove(t *testing.T) {
	path := writeConfigFile(t, existing, 0o600)
	f := zfstest.New(t)
	f.On("zfs get -H -p -o value,source special_small_blocks tiertest/media", "16777216\tlocal\n")
	f.Fail("zfs get -H -p -o value,source special_small_blocks tiertest/gone", "cannot open 'tiertest/gone': dataset does not exist")
	rc, stdout, stderr := runConfig(t, f, path, "remove", "tiertest/media", "tiertest/gone")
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
		"tiertest/media still writes to the SSD; undo: zfs inherit special_small_blocks tiertest/media\n" +
		"next: zfs-tierd check, zfs-tierd run-once --dry-run, then systemctl reload zfs-tierd\n"; stdout != want {
		t.Errorf("got\n%s\nwant\n%s", stdout, want)
	}
	noZFSChange(t, f)

	// An inherited value needs no undo.
	path = writeConfigFile(t, existing, 0o600)
	f = zfstest.New(t)
	f.On("zfs get -H -p -o value,source special_small_blocks tiertest/media", "16777216\tinherited from tiertest\n")
	if _, stdout, _ := runConfig(t, f, path, "remove", "tiertest/media"); strings.Contains(stdout, "undo") {
		t.Errorf("undo hint for an inherited value:\n%s", stdout)
	}
}

// remove refuses a dataset that is not in the config, and a missing
// config; nothing is written.
func TestConfigRemoveUnknown(t *testing.T) {
	path := writeConfigFile(t, existing, 0o600)
	f := zfstest.New(t)
	rc, _, stderr := runConfig(t, f, path, "remove", "tiertest/media", "tiertest/nope")
	if b, _ := os.ReadFile(path); rc != 1 || string(b) != existing ||
		!strings.Contains(stderr, "tiertest/nope: not in the config  path="+path) || len(f.Calls) != 0 {
		t.Errorf("rc %d calls %v\n%s\n%s", rc, f.Calls, stderr, b)
	}
	missing := filepath.Join(t.TempDir(), "config.yaml")
	rc, _, stderr = runConfig(t, f, missing, "remove", "tiertest/media")
	if _, err := os.Stat(missing); rc != 1 || err == nil || !strings.Contains(stderr, "no config yet, nothing to remove") {
		t.Errorf("rc %d\n%s", rc, stderr)
	}
}

// A tree where zfs rewrite has no effect (nopwrite on the root, dedup on
// a member) cannot be added; the overview shows the reason and the fix.
func TestConfigHidesNoEffect(t *testing.T) {
	t.Cleanup(func() { fsOverride = map[string]map[string]string{} })
	fsOverride = map[string]map[string]string{
		"tiertest/media":                  {"checksum": "sha256"},
		"tiertest/data/subvol-102-disk-0": {"dedup": "on"},
	}
	_, stdout, _ := runConfig(t, poolFake(t), filepath.Join(t.TempDir(), "c.yaml"), "")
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
	if rc, _, stderr := runConfig(t, poolFake(t), filepath.Join(t.TempDir(), "c.yaml"), "add", "tiertest/media"); rc != 1 ||
		!strings.Contains(stderr, "tiertest/media: not ready for tiering, not added") {
		t.Errorf("rc %d\n%s", rc, stderr)
	}
}

// A pool exported or destroyed between zpool list and reading it is
// skipped (INFO); only a named dataset in it is an error.
func TestConfigPoolVanishes(t *testing.T) {
	noTerminal(t)
	run := func(r zfs.Runner, args ...string) (int, string) {
		var o, e bytes.Buffer
		log := slog.New(logx.NewPretty(&e, slog.LevelInfo, false))
		path := filepath.Join(t.TempDir(), "config.yaml")
		rc := cmdConfigAdd(context.Background(), log, ui.New(&o, &e, false, false, false), &zfs.Client{R: r}, path, false, args)
		return rc, e.String()
	}

	// Gone before zpool status: another pool's dataset is still added.
	f := poolFake(t)
	f.On("zpool list -H -o name", "tiertest\nplain\ngone\n")
	r := &vanishRunner{Fake: f, pool: "gone", trigger: "zpool status -j --json-int gone"}
	rc, log := run(r, "tiertest/media")
	if rc != 0 || !strings.Contains(log, poolGoneMsg) || !strings.Contains(log, "pool=gone") {
		t.Errorf("rc %d, log:\n%s", rc, log)
	}

	// Gone after its pool checks: a named dataset in it is refused, the
	// checks' findings on it are dropped.
	r = &vanishRunner{Fake: poolFake(t), pool: "tiertest", trigger: propsCmd + "tiertest"}
	rc, log = run(r, "tiertest/media")
	for _, w := range []string{poolGoneMsg, `tiertest/media: not ready for tiering, not added  reason="pool tiertest gone while it was read"`} {
		if rc != 1 || !strings.Contains(log, w) {
			t.Errorf("rc %d, missing %q in\n%s", rc, w, log)
		}
	}
	r = &vanishRunner{Fake: poolFake(t), pool: "tiertest", trigger: propsCmd + "tiertest"}
	sc, err := scanCandidates(context.Background(), slog.New(slog.DiscardHandler), &zfs.Client{R: r}, testEnv)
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
