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

// runCmd runs dataset, dataset add, dataset remove or config with the
// human output.
func runCmd(t *testing.T, f zfs.Runner, path string, cmd string, args ...string) (rc int, stdout, stderr string) {
	t.Helper()
	var o, e bytes.Buffer
	out := ui.New(&o, &e, false, false, false)
	log := slog.New(logx.NewPretty(&e, slog.LevelWarn, false))
	c := &zfs.Client{R: f}
	yes := slices.Contains(args, "--yes")
	args = slices.DeleteFunc(slices.Clone(args), func(a string) bool { return a == "--yes" })
	switch cmd {
	case "config":
		rc = cmdConfig(log, out, path)
	case "dataset":
		rc = cmdDataset(context.Background(), log, out, c, path)
	case "dataset add":
		rc = cmdDatasetAdd(context.Background(), log, out, c, path, yes, args)
	case "dataset remove":
		rc = cmdDatasetRemove(context.Background(), log, out, c, path, args)
	default:
		t.Fatalf("unknown command %s", cmd)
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

// The datasets line names the datasets, cut to 80 columns.
func TestDatasetNames(t *testing.T) {
	var many []string
	for i := range 12 {
		many = append(many, fmt.Sprintf("tank/d%02d", i))
	}
	for _, tc := range []struct {
		names []string
		want  string
	}{
		{[]string{"handtest/projects", "handtest/archive"}, "2: handtest/projects, handtest/archive"},
		{many, "12: tank/d00, tank/d01, tank/d02, tank/d03, tank/d04, …"},
		{[]string{strings.Repeat("x", 70)}, "1: …"},
	} {
		got := datasetNames(tc.names, 63)
		if got != tc.want || len([]rune(got)) > 63 {
			t.Errorf("%q, want %q", got, tc.want)
		}
	}
}

// config: the path, the global options with their defaults, the hooks
// and a pointer to the datasets; it never looks at ZFS.
func TestConfigOverview(t *testing.T) {
	path := writeConfigFile(t, existing, 0o600)
	f := zfstest.New(t)
	rc, stdout, stderr := runCmd(t, f, path, "config")
	want := "config: " + path + `
  schedule       01:00-05:00
  batch          512 MiB / 3s, open 50%
  emergency      yes, 90% → 75%, min_age 1h, cooldown 2h
  rewrite_flags  physical auto, skip_cloned auto
  datasets       2: tiertest/media, tiertest/gone
`
	if rc != 0 || stdout != want || len(f.Calls) != 0 {
		t.Errorf("rc %d calls %v stderr %s\ngot\n%s\nwant\n%s", rc, f.Calls, stderr, stdout, want)
	}
	if b, _ := os.ReadFile(path); string(b) != existing {
		t.Errorf("config changed:\n%s", b)
	}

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
`, 0o644)
	_, stdout, _ = runCmd(t, f, path, "config")
	if w := "  batch          1 GiB / 5s, open 100%\n  emergency      no\n  rewrite_flags  physical off, skip_cloned auto\n" +
		"  hooks.after    /usr/local/sbin/ntfy, timeout 2m\n" +
		"  datasets       none, tiering is off: zfs-tierd dataset add DATASET\n"; !strings.HasSuffix(stdout, w) {
		t.Errorf("got\n%s\nwant suffix\n%s", stdout, w)
	}

	missing := filepath.Join(t.TempDir(), "config.yaml")
	if rc, stdout, _ = runCmd(t, f, missing, "config"); rc != 0 || stdout != "no config yet ("+missing+")\nstart with: zfs-tierd dataset\n" {
		t.Errorf("rc %d\n%s", rc, stdout)
	}
}

// config in log mode: the same facts as records.
func TestConfigOverviewLog(t *testing.T) {
	var e bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&e, nil))
	path := writeConfigFile(t, existing+"hooks:\n  before: /usr/local/sbin/pre\n  after: /usr/local/sbin/ntfy\n", 0o600)
	if rc := cmdConfig(log, nil, path); rc != 0 {
		t.Fatalf("rc %d\n%s", rc, e.String())
	}
	for _, w := range []string{
		`"msg":"config","path":"` + path + `","schedule":"01:00-05:00","batch_max_bytes":536870912,"batch_max_seconds":3,` +
			`"batch_max_open_ratio":0.5,"emergency_enabled":true,"emergency_start_at":"90%","emergency_stop_at":"75%",` +
			`"emergency_min_age":"1h","emergency_cooldown":"2h","rewrite_physical":"auto","rewrite_skip_cloned":"auto","datasets":2}`,
		`"msg":"configured hook","hook":"before","path":"/usr/local/sbin/pre","timeout":"1m"}`,
		`"msg":"configured hook","hook":"after","path":"/usr/local/sbin/ntfy","timeout":"1m"}`,
	} {
		if !strings.Contains(e.String(), w) {
			t.Errorf("missing %s in\n%s", w, e.String())
		}
	}
	if strings.Contains(e.String(), "configured dataset") {
		t.Errorf("datasets in the config overview:\n%s", e.String())
	}
	var n bytes.Buffer
	log = slog.New(slog.NewJSONHandler(&n, nil))
	cmdConfig(log, nil, filepath.Join(t.TempDir(), "c.yaml"))
	if !strings.Contains(n.String(), `"msg":"no config yet",`) || !strings.Contains(n.String(), `"fix":"zfs-tierd dataset add DATASET"`) {
		t.Errorf("no config:\n%s", n.String())
	}
}
