package check

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/night"
	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/ui"
	"zfs-tierd/internal/zfs"
	"zfs-tierd/internal/zfs/zfstest"
)

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../zfs/testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const propsCmd = "zfs get -j -p type,mounted,keystatus,keyformat,encryptionroot,recordsize,special_small_blocks,zfs-tierd:window,checksum,compression,dedup,readonly "

// onProps answers DatasetProps of ds with the -H style lines tab.
func onProps(f *zfstest.Fake, ds, tab string) { f.On(propsCmd+ds, zfstest.DatasetJSON(ds, tab)) }

func props(recordsize, ssb, keystatus, window string) string {
	wsrc := "-"
	if window != "-" {
		wsrc = "local"
	}
	// A locked dataset is the child of a passphrase encryption root.
	keyformat, root := "none", "-"
	if keystatus == "unavailable" {
		keyformat, root = "passphrase", "tiertest/secure"
	}
	return "type\tfilesystem\t-\nmounted\tyes\t-\nkeystatus\t" + keystatus + "\t-\n" +
		"keyformat\t" + keyformat + "\t-\nencryptionroot\t" + root + "\t-\n" +
		"recordsize\t" + recordsize + "\tlocal\nspecial_small_blocks\t" + ssb + "\tlocal\n" +
		"zfs-tierd:window\t" + window + "\t" + wsrc + "\n" +
		"checksum\ton\tdefault\ncompression\tlz4\tlocal\ndedup\toff\tdefault\nreadonly\toff\tdefault\n"
}

// zdbConf returns the recorded zdb -C of tiertest (ashift 9) with the
// given ashift of the data vdev and the special mirror.
func zdbConf(t *testing.T, data, special int) string {
	t.Helper()
	conf := fixture(t, "zdb-C.txt")
	i := strings.Index(conf, "children[1]:") // the special mirror
	if i < 0 || strings.Count(conf, "ashift: 9") != 2 {
		t.Fatal("fixture layout changed")
	}
	return strings.Replace(conf[:i], "ashift: 9", fmt.Sprintf("ashift: %d", data), 1) +
		strings.Replace(conf[i:], "ashift: 9", fmt.Sprintf("ashift: %d", special), 1)
}

const treeCmd = "zfs get -j -p -r -t filesystem,volume type,guid,special_small_blocks,mounted,keystatus,keyformat,encryptionroot,mountpoint,canmount,recordsize,checksum,compression,dedup,readonly,origin,usedbysnapshots,receive_resume_token,written,createtxg,creation,acltype,xattr,atime,refquota,casesensitivity,available,used,quota,referenced "

// snapCmd lists the snapshots of a tree (mover.LoadShared).
const snapCmd = "zfs list -H -p -t snapshot -r -o name,createtxg,creation,clones "

// nodeProps overrides tree properties per dataset (checksum, compression,
// dedup, encryptionroot); tests that set it restore it.
var nodeProps = map[string]map[string]string{}

func nodeProp(name, prop, def string) string {
	if v, ok := nodeProps[name][prop]; ok {
		return v
	}
	return def
}

// treeNode is one dataset in a recursive zfs get answer.
type treeNode struct {
	name, typ, ssb, ssbSource, mounted, keystatus string
}

func (n treeNode) recordsize() string {
	if n.typ == "volume" {
		return "-"
	}
	return "1048576"
}

func (n treeNode) lines() string {
	l := func(p, v, src string) string { return n.name + "\t" + p + "\t" + v + "\t" + src + "\n" }
	mp := "/" + n.name
	if n.typ == "volume" {
		mp = "-"
	}
	return l("type", n.typ, "-") + l("guid", zfstest.GUIDOf(n.name), "-") + l("special_small_blocks", n.ssb, n.ssbSource) + l("mounted", n.mounted, "-") +
		l("keystatus", n.keystatus, "-") + l("keyformat", "none", "-") + l("encryptionroot", nodeProp(n.name, "encryptionroot", "-"), "-") +
		l("mountpoint", mp, "default") + l("canmount", "on", "default") + l("recordsize", n.recordsize(), "default") +
		l("checksum", nodeProp(n.name, "checksum", "on"), "default") + l("compression", nodeProp(n.name, "compression", "lz4"), "local") +
		l("dedup", nodeProp(n.name, "dedup", "off"), "default") + l("readonly", nodeProp(n.name, "readonly", "off"), "default") +
		l("origin", nodeProp(n.name, "origin", "-"), "-") + l("usedbysnapshots", nodeProp(n.name, "usedbysnapshots", "0"), "-") +
		l("receive_resume_token", nodeProp(n.name, "receive_resume_token", "-"), "-") + l("written", nodeProp(n.name, "written", "4096"), "-") +
		l("createtxg", nodeProp(n.name, "createtxg", "1"), "-") + l("creation", nodeProp(n.name, "creation", "1"), "-") +
		l("acltype", "off", nodeProp(n.name, "acltype.source", "default")) + l("xattr", "sa", "default") +
		l("atime", "on", "default") + l("refquota", "0", "default") +
		l("casesensitivity", nodeProp(n.name, "casesensitivity", "sensitive"), "-") +
		l("available", nodeProp(n.name, "available", "1000000000"), "-") + l("used", nodeProp(n.name, "used", "4096"), "-") +
		l("quota", nodeProp(n.name, "quota", "0"), "default") + l("referenced", nodeProp(n.name, "referenced", "4096"), "-")
}

// onTree answers the tree query of name with the dataset alone, or with
// the given nodes.
func onTree(f *zfstest.Fake, name string, nodes ...treeNode) {
	if nodes == nil {
		nodes = []treeNode{{name, "filesystem", "1048576", "local", "yes", "-"}}
	}
	out := ""
	for _, n := range nodes {
		out += n.lines()
	}
	f.On(treeCmd+name, zfstest.GetJSON(out))
	if _, set := f.Responses()[snapCmd+name]; !set {
		f.On(snapCmd+name, "")
	}
}

const (
	bcloneCmd = "zpool get -Hp -o value bcloneused,bclonesaved "
	dedupCmd  = "zpool status -D -j --json-int "
)

// healthy sets up the recorded tiertest pool.
func healthy(t *testing.T) *zfstest.Fake {
	f := zfstest.New(t)
	f.On("zfs version", fixture(t, "zfs-version.txt"))
	f.On("zpool list -H -o name tiertest", "tiertest\n")
	f.On("zpool status -j --json-int tiertest", fixture(t, "zpool-status-j.json"))
	f.OnWindows("")
	f.OnMarkers("tiertest", "")
	f.OnReceived("")
	f.On(bcloneCmd+"tiertest", "0\n0\n")
	f.On(dedupCmd+"tiertest", `{"pools":{"tiertest":{"name":"tiertest"}}}`)
	f.On("zdb -C tiertest", zdbConf(t, 12, 12))
	f.On("zpool get -H -o value feature@physical_rewrite tiertest", "active\n")
	onProps(f, "tiertest/data", props("1048576", "1048576", "-", "-"))
	onTree(f, "tiertest/data")
	f.On("zdb -bbbbb -L tiertest", fixture(t, "zdb-bbbbb-gang.txt"))
	return f
}

func cfg(t *testing.T, yaml string) *config.Config {
	t.Helper()
	c, err := config.Parse([]byte("schedule: \"02:00-06:00\"\n" + yaml))
	if err != nil {
		t.Fatal(err)
	}
	// The recorded pool uses special_small_blocks=1M: without an explicit
	// ssd_value the tests compare against that.
	if !strings.Contains(yaml, "ssd_value") {
		for i := range c.Datasets {
			c.Datasets[i].SSDValue = 1 << 20
		}
	}
	return c
}

var env = Env{ModuleParam: func(string) (string, error) { return "25", nil }}

// run runs check and fails t for each warning or error the runs do not
// log (runLogged).
func run(t *testing.T, f *zfstest.Fake, c *config.Config) *Report {
	t.Helper()
	return runEnv(t, f, c, env)
}

func runEnv(t *testing.T, f *zfstest.Fake, c *config.Config, e Env) *Report {
	t.Helper()
	r := Run(context.Background(), &zfs.Client{R: f}, c, e)
	checkRunLogged(t, f, c, e, r)
	return r
}

// find returns the first finding whose message contains msg.
func find(r *Report, msg string) *Finding {
	for i := range r.Findings {
		if strings.Contains(r.Findings[i].Msg, msg) {
			return &r.Findings[i]
		}
	}
	return nil
}

func dump(r *Report) string {
	var b strings.Builder
	for _, f := range r.Findings {
		b.WriteString(f.Level.String() + " " + f.Scope + " " + f.Msg + "\n")
	}
	return b.String()
}

func TestHealthy(t *testing.T) {
	r := run(t, healthy(t), cfg(t, "datasets:\n  - name: tiertest/data\n"))
	if r.Errors() != 0 || r.Warnings() != 0 {
		t.Fatalf("expected clean report:\n%s", dump(r))
	}
	p := find(r, "zdb inventory probe ok")
	if p == nil {
		t.Fatalf("no probe:\n%s", dump(r))
	}
	if r.Userland != "2.4.1" || r.Kmod != "2.4.1" || r.RewriteP == nil || !*r.RewriteP {
		t.Errorf("header: %q %q %v", r.Userland, r.Kmod, r.RewriteP)
	}
	want := []Row{
		{Name: "tiertest", Type: "pool", Special: "mirror", Fill: "22.5M of 1.41G (2%)", Status: "ok"},
		{Name: "tiertest/data", Type: "dataset", SSB: "1M", Filesystems: 1, Status: "ok"},
	}
	// The numbers of --json, then the cells.
	rows := slices.Clone(r.Rows)
	if p := rows[0].FillPct; p == nil || *p < 1.5 || *p >= 2.5 {
		t.Errorf("pool fill %v, want 2", p)
	}
	if u, l := rows[0].FillUsed, rows[0].FillLimit; u == nil || l == nil || ui.Fill(*u, *l) != rows[0].Fill {
		t.Errorf("pool fill bytes %v of %v, want those of %q", u, l, rows[0].Fill)
	}
	if b := rows[1].SSBBytes; b == nil || *b != 1<<20 {
		t.Errorf("special_small_blocks %v, want 1M", b)
	}
	for i := range rows {
		rows[i].FillPct, rows[i].FillUsed, rows[i].FillLimit, rows[i].SSBBytes = nil, nil, nil, nil
	}
	if !slices.Equal(rows, want) {
		t.Errorf("rows:\n got %+v\nwant %+v", rows, want)
	}
}

func TestRowStatus(t *testing.T) {
	f := healthy(t)
	onProps(f, "tiertest/data", props("1048576", "524288", "-", "-"))
	onTree(f, "tiertest/data")
	f.Fail(propsCmd+"tiertest/nope", "cannot open 'tiertest/nope': dataset does not exist")
	onProps(f, "tiertest/off", props("1048576", "1048576", "-", "-"))
	onTree(f, "tiertest/off")
	r := run(t, f, cfg(t, "datasets:\n  - name: tiertest/data\n  - name: tiertest/nope\n"+
		"  - name: tiertest/off\n    enabled: false\n"))
	got := map[string]string{}
	for _, row := range r.Rows {
		got[row.Name] = row.Status + " " + row.SSB
	}
	for name, want := range map[string]string{
		"tiertest": "ok ", "tiertest/data": "warning 512K", "tiertest/nope": "error ", "tiertest/off": "disabled 1M",
	} {
		if got[name] != want {
			t.Errorf("%s: %q, want %q", name, got[name], want)
		}
	}
	if r.Rows[0].Name != "tiertest" || len(r.Rows) != 4 {
		t.Errorf("rows %+v", r.Rows)
	}
}

func TestOldVersionStops(t *testing.T) {
	f := zfstest.New(t)
	f.On("zfs version", "zfs-2.3.4-pve1\nzfs-kmod-2.3.4-pve1\n")
	r := run(t, f, cfg(t, "datasets:\n  - name: tiertest/data\n"))
	if r.Errors() != 1 || len(f.Calls) != 1 {
		t.Fatalf("calls %v\n%s", f.Calls, dump(r))
	}
}

func TestDatasetProblems(t *testing.T) {
	f := healthy(t)
	onProps(f, "tiertest/data", props("131072", "65536", "unavailable", "-"))
	onTree(f, "tiertest/data")
	f.Fail(propsCmd+"tiertest/nope", "cannot open 'tiertest/nope': dataset does not exist")
	r := run(t, f, cfg(t, "datasets:\n  - name: tiertest/data\n  - name: tiertest/nope\n"))
	for _, want := range []struct {
		msg   string
		level slog.Level
		fix   string
	}{
		{"locked", slog.LevelWarn, "zfs mount -l tiertest/data   # asks for the passphrase of tiertest/secure"},
		{"passphrase key: skipped after a reboot", slog.LevelInfo, ""},
		{"special_small_blocks is 64K, config says 1M", slog.LevelWarn, "zfs set special_small_blocks=1M tiertest/data"},
		{"recordsize 128K: slower inventory", slog.LevelInfo, ""},
		{"does not exist", slog.LevelError, ""},
	} {
		fd := find(r, want.msg)
		if fd == nil || fd.Level != want.level {
			t.Errorf("%q missing or wrong level:\n%s", want.msg, dump(r))
			continue
		}
		if want.fix != "" && (len(fd.Fix) == 0 || !strings.HasPrefix(fd.Fix[0], want.fix)) {
			t.Errorf("%q: fix %v", want.msg, fd.Fix)
		}
	}
	// Locked: no zdb probe.
	for _, c := range f.Calls {
		if strings.HasPrefix(c, "zdb -bbbbb") {
			t.Errorf("probed a locked dataset: %s", c)
		}
	}
}

func TestOpenWindowSuppressesValueWarning(t *testing.T) {
	f := healthy(t)
	onProps(f, "tiertest/data", props("1048576", "0", "-", "1048576,local"))
	onTree(f, "tiertest/data")
	r := run(t, f, cfg(t, "datasets:\n  - name: tiertest/data\n"))
	if fd := find(r, "window open"); fd == nil || fd.Fix[0] != "zfs-tierd recover" {
		t.Fatalf("%s", dump(r))
	}
	if find(r, "special_small_blocks is") != nil {
		t.Fatal("special_small_blocks=0 of an open window reported as misconfiguration")
	}
}

// Windows on datasets of the pool that are not configured are reported too:
// recover leaves them open. Anyone allowed to set user properties can
// write one, so a warning whose fix only removes the journal; an
// unreadable journal of a configured dataset is an error with the hand
// fix. A window of an unfinished night (dataset GUID in the night state:
// a configured dataset renamed, its pool imported under another name)
// is an error with recover --all, the command that closes it.
func TestOpenWindowsOnPool(t *testing.T) {
	windows := func(c *config.Config, f *zfstest.Fake) []string {
		f.OnWindows("tiertest/other\t0,default\ntiertest/broken\txyz\ntiertest/data\tgarbage\nelse/x\t0,local\n")
		onProps(f, "tiertest/data", props("1048576", "0", "-", "garbage"))
		r := run(t, f, c)
		var got []string
		for _, fd := range r.Findings {
			if strings.Contains(fd.Msg, "window") {
				got = append(got, fd.Level.String()+" "+fd.Scope+" "+strings.Join(fd.Fix, " | "))
			}
		}
		return got
	}
	got := windows(cfg(t, "datasets:\n  - name: tiertest/data\n"), healthy(t))
	want := []string{
		"WARN tiertest/other zfs inherit zfs-tierd:window tiertest/other",
		"WARN tiertest/broken zfs inherit zfs-tierd:window tiertest/broken",
		"ERROR tiertest/data zfs get special_small_blocks tiertest/data   # value before the window | " +
			"zfs set special_small_blocks=VALUE tiertest/data | zfs inherit zfs-tierd:window tiertest/data",
		"WARN else/x zfs inherit zfs-tierd:window else/x",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q", got)
	}

	c := cfg(t, "datasets:\n  - name: tiertest/data\n")
	c.StateDir = t.TempDir()
	if _, err := (night.Store{Dir: c.StateDir}).Begin("tiertest", 7, 5, time.Now(), "tiertest/data", 41); err != nil {
		t.Fatal(err)
	}
	f := healthy(t)
	f.On("zfs get -H -p -o name,value guid tiertest/other", "tiertest/other\t41\n")
	f.On("zfs get -H -p -o name,value guid tiertest/other else/x", "tiertest/other\t41\nelse/x\t43\n")
	got = windows(c, f)
	want[0] = "ERROR tiertest/other zfs-tierd recover --all"
	if !slices.Equal(got, want) {
		t.Fatalf("got %q", got)
	}
	(night.Store{Dir: c.StateDir}).Begin("tiertest", 7, 5, time.Now(), "tiertest/x", 43)
	f = healthy(t)
	f.On("zfs get -H -p -o name,value guid tiertest/other", "tiertest/other\t41\n")
	f.On("zfs get -H -p -o name,value guid tiertest/other else/x", "tiertest/other\t41\nelse/x\t43\n")
	got = windows(c, f)
	want[3] = "ERROR else/x zfs-tierd recover --all"
	if !slices.Equal(got, want) {
		t.Fatalf("got %q", got)
	}
}

// While a run holds the mover lock its windows and night state are in
// use: INFO, no "window open" warning and no recover fix.
func TestRunInProgress(t *testing.T) {
	dir := t.TempDir()
	night := `{"night":{"pool":"tiertest","guid":"7","txg":5,"started":"2026-12-09T02:00:00Z"}}` + "\n" + `{"dataset":"tiertest/data"}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "night-tiertest.jsonl"), []byte(night), 0o600); err != nil {
		t.Fatal(err)
	}
	c := cfg(t, "datasets:\n  - name: tiertest/data\n")
	c.StateDir = dir
	setup := func() *zfstest.Fake {
		f := healthy(t)
		f.OnWindows("tiertest/data\t1048576,local\n")
		onProps(f, "tiertest/data", props("1048576", "0", "-", "1048576,local"))
		onTree(f, "tiertest/data")
		return f
	}
	e := env
	e.Running = func() (int, bool) { return 4242, true }
	r := runEnv(t, setup(), c, e)
	if r.Warnings() != 0 || r.Errors() != 0 || find(r, "window open: new writes") != nil || find(r, "unfinished night") != nil {
		t.Fatalf("run in progress reported as a problem:\n%s", dump(r))
	}
	if find(r, RunningMsg) == nil || find(r, RunningWindowMsg) == nil || find(r, RunningNightMsg) == nil {
		t.Fatalf("run in progress not reported:\n%s", dump(r))
	}
	// Without a run the same state is a crash.
	e.Running = func() (int, bool) { return 0, false }
	r = runEnv(t, setup(), c, e)
	if fd := find(r, "window open: new writes"); fd == nil || fd.Level != slog.LevelWarn || find(r, "unfinished night") == nil {
		t.Fatalf("crash not reported:\n%s", dump(r))
	}
}

func TestPoolProblems(t *testing.T) {
	f := healthy(t)
	f.On("zpool get -H -o value feature@physical_rewrite tiertest", "disabled\n")
	// Special vdev without mirror, degraded.
	st := strings.Replace(fixture(t, "zpool-status-j.json"), `"vdev_type":"mirror"`, `"vdev_type":"disk"`, 1)
	st = strings.Replace(st, `"class":"special","state":"ONLINE"`, `"class":"special","state":"DEGRADED"`, 1)
	f.On("zpool status -j --json-int tiertest", st)
	r := run(t, f, cfg(t, "datasets:\n  - name: tiertest/data\n"))
	if fd := find(r, "no redundancy"); fd == nil || fd.Level != slog.LevelError ||
		fd.Fix[0] != "zpool attach tiertest /var/tmp/tiertest/ssd1.img NEW_SSD" {
		t.Errorf("redundancy:\n%s", dump(r))
	}
	if fd := find(r, "physical_rewrite disabled"); fd == nil || fd.Level != slog.LevelWarn ||
		fd.Fix[0] != "zpool set feature@physical_rewrite=enabled tiertest   # irreversible: older ZFS cannot import" {
		t.Errorf("feature:\n%s", dump(r))
	}
	if !strings.Contains(st, `"DEGRADED"`) || strings.Contains(st, `"vdev_type":"mirror"`) {
		t.Fatal("fixture layout changed")
	}
	if find(r, "mirror-1 is DEGRADED") == nil {
		t.Errorf("degraded:\n%s", dump(r))
	}
}

func TestPhysicalOnButDisabledIsError(t *testing.T) {
	f := healthy(t)
	f.On("zpool get -H -o value feature@physical_rewrite tiertest", "disabled\n")
	r := run(t, f, cfg(t, "rewrite_flags:\n  physical: on\ndatasets:\n  - name: tiertest/data\n"))
	if fd := find(r, "physical_rewrite disabled"); fd == nil || fd.Level != slog.LevelError {
		t.Fatalf("%s", dump(r))
	}
}

func TestNoSpecialVdev(t *testing.T) {
	f := healthy(t)
	st := strings.Replace(fixture(t, "zpool-status-j.json"), `"special"`, `"spares_unused"`, 1)
	f.On("zpool status -j --json-int tiertest", st)
	r := run(t, f, cfg(t, "datasets:\n  - name: tiertest/data\n"))
	if fd := find(r, "no special vdev"); fd == nil || fd.Level != slog.LevelError {
		t.Fatalf("%s", dump(r))
	}
}

// The fill is in percent of the data limit, like status and
// emergency.start_at: 80 of 100 bytes with a 25% metadata reserve is
// 107%, above the limit; 74 bytes are 99%.
func TestFillWarning(t *testing.T) {
	r := &Report{}
	checkFill("tank", mover.Special{Size: 100, Alloc: 80, ReservePct: 25}, r)
	if f := find(r, "SSD at 107% of its data limit: new writes go to the HDDs"); r.Warnings() != 1 || f == nil {
		t.Fatalf("%s", dump(r))
	}
	r = &Report{}
	checkFill("tank", mover.Special{Size: 100, Alloc: 74, ReservePct: 25}, r)
	if f := find(r, "SSD fill"); r.Warnings() != 0 || f == nil || !slices.Contains(f.Attrs, any("98.7")) {
		t.Fatalf("%s", dump(r))
	}
}

func TestZdbFormatError(t *testing.T) {
	f := healthy(t)
	f.On("zdb -bbbbb -L tiertest", "\nTraversing all blocks ...\n\nobjset 54 object 2 level 0 offset 0x0 [L0 ZFS plain file] what is this\n")
	r := run(t, f, cfg(t, "datasets:\n  - name: tiertest/data\n"))
	if fd := find(r, "output not understood"); fd == nil || fd.Level != slog.LevelError {
		t.Fatalf("%s", dump(r))
	}
}

func TestLayoutWarnings(t *testing.T) {
	for _, tc := range []struct {
		data, special int
		want          []string
	}{
		{12, 12, nil},
		{12, 13, []string{"ashift differs (data 12, special 13): no vdev can be removed"}},
		{12, 9, []string{
			"ashift differs (data 12, special 9): no vdev can be removed",
			"ashift 9 on mirror-1: slow on 4K disks",
		}},
		{9, 9, []string{"ashift 9 on /var/tmp/tiertest/hdd1.img, mirror-1: slow on 4K disks"}},
	} {
		f := healthy(t)
		f.On("zdb -C tiertest", zdbConf(t, tc.data, tc.special))
		r := run(t, f, cfg(t, "datasets:\n  - name: tiertest/data\n"))
		var got []string
		for _, fd := range r.Findings {
			if strings.Contains(fd.Msg, "ashift") {
				if fd.Level != LayoutLevel {
					t.Errorf("level %v: %s", fd.Level, fd.Msg)
				}
				got = append(got, fd.Msg)
			}
		}
		if !slices.Equal(got, tc.want) || r.Errors() != 0 || r.Warnings() != len(tc.want) {
			t.Errorf("data %d special %d:\n%s", tc.data, tc.special, dump(r))
		}
	}
}

func TestRaidzWarning(t *testing.T) {
	f := healthy(t)
	st := strings.Replace(fixture(t, "zpool-status-j.json"), `"vdev_type":"file"`, `"vdev_type":"raidz1"`, 1)
	f.On("zpool status -j --json-int tiertest", st)
	r := run(t, f, cfg(t, "datasets:\n  - name: tiertest/data\n"))
	fd := find(r, "pool has a RAIDZ vdev: the special vdev can never be removed again")
	if fd == nil || fd.Level != LayoutLevel || r.Warnings() != 1 {
		t.Fatalf("%s", dump(r))
	}
}

func TestEvalDataset(t *testing.T) {
	d := config.Dataset{Name: "tank/media", SSDValue: 1 << 20}
	m := func(rs, ssb, key string) map[string]zfs.Prop {
		return map[string]zfs.Prop{
			"type": {Value: "filesystem"}, "mounted": {Value: "yes"}, "keystatus": {Value: key},
			"recordsize": {Value: rs}, zfs.PropSpecialSmallBlocks: {Value: ssb}, zfs.PropWindow: {Value: "-", Source: "-"},
		}
	}
	short := func(fs []Finding) []string {
		var s []string
		for _, f := range fs {
			if f.Level >= slog.LevelWarn {
				s = append(s, f.Short+" | "+strings.Join(f.Fix, ";"))
			}
		}
		return s
	}
	if got := short(EvalDataset(d, m("1048576", "1048576", "-"))); got != nil {
		t.Errorf("ready dataset: %q", got)
	}
	// A small recordsize is no reason to hide a dataset.
	want := []string{"special_small_blocks not set | zfs set special_small_blocks=1M tank/media"}
	if got := short(EvalDataset(d, m("131072", "0", "-"))); !slices.Equal(got, want) {
		t.Errorf("got %q", got)
	}
	want = []string{
		"locked | zfs mount -l tank/media",
		"recordsize 16M is above special_small_blocks 1M | zfs set special_small_blocks=16M tank/media   # and ssd_value in the config",
	}
	if got := short(EvalDataset(d, m("16777216", "1048576", "unavailable"))); !slices.Equal(got, want) {
		t.Errorf("got %q", got)
	}
	// readonly=on from a read-only pool import (source temporary): zfs
	// set readonly=off cannot help, a read-write import does.
	p := m("1048576", "1048576", "-")
	p["readonly"] = zfs.Prop{Value: "on", Source: "temporary"}
	want = []string{"read-only import or mount | zpool export tank && zpool import tank   # if a read-only import;" +
		"zfs unmount tank/media && zfs mount tank/media   # if a read-only mount"}
	if got := short(EvalDataset(d, p)); !slices.Equal(got, want) {
		t.Errorf("got %q", got)
	}
	p["readonly"] = zfs.Prop{Value: "on", Source: "local"}
	if got := short(EvalDataset(d, p)); len(got) != 1 || !strings.Contains(got[0], "zfs set readonly=off tank/media") {
		t.Errorf("got %q", got)
	}
}

func TestUnlockFix(t *testing.T) {
	for _, tc := range []struct {
		format, root, want string
	}{
		{"hex", "tank/a", "zfs mount -l tank/a"},
		{"passphrase", "tank/a", "zfs mount -l tank/a   # asks for the passphrase"},
		{"passphrase", "tank", "zfs mount -l tank/a   # asks for the passphrase of tank"},
	} {
		got := unlockFix("tank/a", map[string]zfs.Prop{"keyformat": {Value: tc.format}, "encryptionroot": {Value: tc.root}})
		if got != tc.want {
			t.Errorf("%s/%s: got %q, want %q", tc.format, tc.root, got, tc.want)
		}
	}
}

// The tree of a configured dataset: member count, a locked member, an
// opted-out child, a zvol on the SSD and an overlapping configured child.
func TestTree(t *testing.T) {
	f := healthy(t)
	onTree(f, "tiertest/data",
		treeNode{"tiertest/data", "filesystem", "1048576", "local", "yes", "available"},
		treeNode{"tiertest/data/a", "filesystem", "1048576", "inherited from tiertest/data", "yes", "available"},
		treeNode{"tiertest/data/locked", "filesystem", "1048576", "inherited from tiertest/data", "no", "unavailable"},
		treeNode{"tiertest/data/own", "filesystem", "0", "local", "yes", "-"},
		treeNode{"tiertest/data/own/x", "filesystem", "0", "inherited from tiertest/data/own", "yes", "-"},
		treeNode{"tiertest/data/vm", "volume", "1048576", "inherited from tiertest/data", "-", "-"},
		treeNode{"tiertest/data/vm0", "volume", "0", "local", "-", "-"},
	)
	r := run(t, f, cfg(t, "datasets:\n  - name: tiertest/data\n"))
	if r.Rows[1].Filesystems != 3 {
		t.Errorf("filesystems %d, want 3\n%s", r.Rows[1].Filesystems, dump(r))
	}
	if r.Errors() != 0 || r.Warnings() != 2 {
		t.Fatalf("want 2 warnings:\n%s", dump(r))
	}
	lk := find(r, "tiertest/data/locked: locked, skipped")
	if lk == nil || len(lk.Fix) != 1 || lk.Fix[0] != "zfs mount -l tiertest/data/locked" {
		t.Errorf("locked member: %+v\n%s", lk, dump(r))
	}
	zv := find(r, "zvols stay on the SSD: tiertest/data/vm")
	if zv == nil || len(zv.Fix) != 1 || !strings.HasPrefix(zv.Fix[0], "zfs set special_small_blocks=0 tiertest/data/vm ") {
		t.Errorf("zvol: %+v\n%s", zv, dump(r))
	}
	if tr := find(r, "dataset tree"); tr == nil || fmt.Sprint(tr.Attrs) != "[filesystems 3 members tiertest/data,tiertest/data/a,tiertest/data/locked]" {
		t.Errorf("tree info %+v", tr)
	}
}

// Replication targets in the tree (a member, then the root) are reported
// with the fix; the mover skips them.
func TestTreeReplicationTarget(t *testing.T) {
	nodeProps = map[string]map[string]string{
		"tiertest/data/rep": {"written": "0", "acltype.source": "received"},
	}
	t.Cleanup(func() { nodeProps = map[string]map[string]string{} })
	f := healthy(t)
	onTree(f, "tiertest/data",
		treeNode{"tiertest/data", "filesystem", "1048576", "local", "yes", "-"},
		treeNode{"tiertest/data/rep", "filesystem", "1048576", "inherited from tiertest/data", "yes", "-"},
	)
	r := run(t, f, cfg(t, "datasets:\n  - name: tiertest/data\n"))
	rep := find(r, "tiertest/data/rep: replication target (received property acltype), skipped")
	if rep == nil || rep.Level != slog.LevelInfo || !rep.Note || len(rep.Fix) != 1 ||
		rep.Fix[0] != "zfs set special_small_blocks=0 tiertest/data/rep   # out of the tree" {
		t.Errorf("replication target: %+v\n%s", rep, dump(r))
	}

	nodeProps["tiertest/data"] = map[string]string{"receive_resume_token": "1-abc"}
	f = healthy(t)
	onTree(f, "tiertest/data")
	r = run(t, f, cfg(t, "datasets:\n  - name: tiertest/data\n"))
	root := find(r, "replication target (resumable zfs receive), skipped")
	if root == nil || root.Short != "replication target (zfs receive)" || r.Rows[1].Status != "warning" {
		t.Errorf("root: %+v\n%s", root, dump(r))
	}
	if find(r, "zdb inventory probe ok") != nil {
		t.Errorf("probe ran on a skipped root:\n%s", dump(r))
	}
}

func TestTreeOverlap(t *testing.T) {
	f := healthy(t)
	onTree(f, "tiertest/data",
		treeNode{"tiertest/data", "filesystem", "1048576", "local", "yes", "-"},
		treeNode{"tiertest/data/a", "filesystem", "1048576", "inherited from tiertest/data", "yes", "-"},
	)
	a := props("1048576", "1048576", "-", "-")
	a = strings.Replace(a, "special_small_blocks\t1048576\tlocal", "special_small_blocks\t1048576\tinherited from tiertest/data", 1)
	onProps(f, "tiertest/data/a", a)
	onTree(f, "tiertest/data/a", treeNode{"tiertest/data/a", "filesystem", "1048576", "inherited from tiertest/data", "yes", "-"})
	r := run(t, f, cfg(t, "datasets:\n  - name: tiertest/data\n  - name: tiertest/data/a\n"))
	if r.Errors() != 2 {
		t.Fatalf("want an overlap error on both datasets:\n%s", dump(r))
	}
	for _, row := range r.Rows[1:] {
		if row.Status != "error" {
			t.Errorf("%s: %s", row.Name, row.Status)
		}
	}
	if strings.Count(dump(r), "overlapping datasets: tiertest/data/a in the tree of tiertest/data") != 2 {
		t.Errorf("messages:\n%s", dump(r))
	}
}

func TestTreeRecordsize(t *testing.T) {
	d := config.Dataset{Name: "tank/data", SSDValue: 1 << 20}
	node := func(name, rs string) zfs.TreeNode {
		return zfs.TreeNode{Name: name, Props: map[string]zfs.Prop{"recordsize": {Value: rs}}}
	}
	fs := TreeRecordsize(d, []zfs.TreeNode{
		node("tank/data", "4194304"), // the root: EvalDataset's job
		node("tank/data/a", "131072"),
		node("tank/data/b", "2097152"),
		node("tank/data/vol", "-"),
	})
	if len(fs) != 1 || fs[0].Level != slog.LevelWarn ||
		fs[0].Msg != "recordsize 2M of tank/data/b above ssd_value 1M: its blocks go to the HDDs" ||
		fs[0].Fix[0] != "zfs set special_small_blocks=2M tank/data   # and ssd_value in the config" {
		t.Fatalf("%+v", fs)
	}
}

// A record zdb prints with a forged line (a name with newlines) is a
// warning in the probe, not an error. The probe runs once per pool, for
// the first usable dataset (zdb -bbbbb reads the whole pool).
func TestZdbProbeOncePerPool(t *testing.T) {
	f := healthy(t)
	onProps(f, "tiertest/other", props("1048576", "1048576", "-", "-"))
	onTree(f, "tiertest/other")
	r := run(t, f, cfg(t, "datasets:\n  - name: tiertest/data\n  - name: tiertest/other\n"))
	n := 0
	for _, c := range f.Calls {
		if strings.HasPrefix(c, "zdb -bbbbb") {
			n++
		}
	}
	if n != 1 || find(r, "zdb inventory probe ok") == nil {
		t.Fatalf("%d probes\n%s", n, dump(r))
	}
}

// Dedup and block cloning anywhere in the pool make zdb need more memory:
// a note above 512 MiB, nothing below; the table sizes come from zpool
// status -D and zdb -P -TT, not from a zdb run over the table.
func TestZdbExtraNote(t *testing.T) {
	c := cfg(t, "datasets:\n  - name: tiertest/data\n")
	dedup := func(n int) string { return fmt.Sprintf(`{"pools":{"tiertest":{"dedup_stats":{"obj_count":%d}}}}`, n) }
	for _, tc := range []struct {
		dedup, cloned int
		want          string
	}{
		{0, 0, ""},
		{300000, 0, ""}, // 381 MiB
		{500000, 0, "zdb needs about 635M more RAM (dedup in tiertest)"},
		{0, 4000000, "zdb needs about 648M more RAM (block cloning in tiertest)"},
		{300000, 1000000, "(dedup and block cloning in tiertest)"},
	} {
		f := healthy(t)
		f.On(dedupCmd+"tiertest", dedup(tc.dedup))
		if tc.cloned > 0 {
			f.On(bcloneCmd+"tiertest", "4294967296\n4294967296\n")
			f.On("zdb -P -TT tiertest", fmt.Sprintf("BRT: used 4294967296; saved 4294967296; ratio 2.00x\nBRT: vdev 0: refcnt %d; used 4294967296; saved 4294967296\nBRT: vdev 1: empty\n", tc.cloned))
		}
		r := run(t, f, c)
		got := find(r, "more RAM (")
		switch {
		case tc.want == "" && got != nil:
			t.Errorf("%d/%d: unexpected %s", tc.dedup, tc.cloned, got.Msg)
		case tc.want != "" && (got == nil || !strings.Contains(got.Msg, tc.want) || got.Level != slog.LevelInfo || !got.Note || got.Scope != "tiertest" || !slices.Equal(got.Fix, []string{mover.ZdbExtraFix})):
			t.Errorf("%d/%d: got %+v\n%s", tc.dedup, tc.cloned, got, dump(r))
		}
		if slices.Contains(f.Calls, "zdb -TTTT tiertest") {
			t.Error("check read the whole block reference table")
		}
	}
	f := healthy(t)
	f.Fail(dedupCmd+"tiertest", "boom")
	if r := run(t, f, c); find(r, "cannot read the size of the dedup table") == nil {
		t.Errorf("no warning:\n%s", dump(r))
	}
}

// The block clone note follows rules.clone_shared of the pool's enabled
// datasets, one note per setting naming its datasets (the plan logs the
// same text per dataset).
func TestBcloneNoteCloneShared(t *testing.T) {
	on, off := true, false
	ds := func(name, mode string, enabled *bool) config.Dataset {
		return config.Dataset{Name: name, Enabled: enabled, Rules: config.Rules{CloneShared: mode}}
	}
	for _, tc := range []struct {
		name string
		ds   []config.Dataset
		want map[string]string // message → datasets
	}{
		{"move", []config.Dataset{ds("tiertest/a", config.CloneMove, nil)},
			map[string]string{mover.BcloneMsg: "tiertest/a"}},
		{"skip", []config.Dataset{ds("tiertest/a", config.CloneSkip, &on)},
			map[string]string{mover.BcloneKeptMsg: "tiertest/a"}},
		{"mixed", []config.Dataset{ds("tiertest/a", config.CloneMove, nil), ds("tiertest/b", config.CloneSkip, nil),
			ds("tiertest/c", config.CloneSkip, nil), ds("tiertest/off", config.CloneMove, &off), ds("other/x", config.CloneMove, nil)},
			map[string]string{mover.BcloneMsg: "tiertest/a", mover.BcloneKeptMsg: "tiertest/b, tiertest/c"}},
	} {
		f := healthy(t)
		f.On(bcloneCmd+"tiertest", "4096\n8192\n")
		f.On("zdb -P -TT tiertest", "BRT: vdev 0: refcnt 1; used 4096; saved 4096\n")
		r := &Report{}
		checkBclone(context.Background(), &zfs.Client{R: f}, "tiertest", tc.ds, r)
		got := map[string]string{}
		for _, fd := range r.Findings {
			if !strings.HasPrefix(fd.Msg, "block clones in the pool") {
				continue
			}
			a := slog.GroupValue(attrsOf(fd.Attrs)...).String()
			if !fd.Note || fd.Level != slog.LevelInfo || fd.Scope != "tiertest" || !strings.Contains(a, "bcloneused=4K") {
				t.Errorf("%s: %+v", tc.name, fd)
			}
			for _, x := range attrsOf(fd.Attrs) {
				if x.Key == "datasets" {
					got[fd.Msg] = x.Value.String()
				}
			}
		}
		if !maps.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// check reports a failed self-test of the open-file detection as an
// error, and kernel file servers that export a path of the tree (their
// writers are invisible) as a note.
func TestOpenFilesBlindAndKernelShares(t *testing.T) {
	e := env
	e.LeaseAccess = func() error { return &scan.BlindError{Cause: "CAP_LEASE is missing"} }
	e.KernelShares = func() []scan.KernelShare {
		return []scan.KernelShare{{Server: scan.ServerNFSv3, Path: "/tiertest/data/nfs"}}
	}
	r := runEnv(t, healthy(t), cfg(t, "datasets:\n  - name: tiertest/data\n"), e)
	b := find(r, scan.BlindMsg)
	if b == nil || b.Level != slog.LevelError || b.Msg != scan.BlindMsg+": CAP_LEASE is missing" || len(b.Fix) != 1 {
		t.Errorf("blind: %+v\n%s", b, dump(r))
	}
	n := find(r, mover.KernelNFSMsg)
	if n == nil || n.Level != slog.LevelInfo || !n.Note || n.Scope != "tiertest/data" ||
		!strings.HasSuffix(n.Msg, ": /tiertest/data/nfs") {
		t.Errorf("nfs: %+v\n%s", n, dump(r))
	}
}

// check reports a blocked openat2 (a seccomp filter) as an error with
// the fix.
func TestOpenat2Blocked(t *testing.T) {
	e := env
	e.Openat2 = func() error { return &scan.Openat2Error{Cause: "ENOSYS: function not implemented"} }
	r := runEnv(t, healthy(t), cfg(t, "datasets:\n  - name: tiertest/data\n"), e)
	o := find(r, scan.Openat2Msg)
	if o == nil || o.Level != slog.LevelError || o.Msg != scan.Openat2Msg+": ENOSYS: function not implemented" ||
		!slices.Equal(o.Fix, []string{scan.Openat2Fix}) {
		t.Errorf("openat2: %+v\n%s", o, dump(r))
	}
}

// check reports missing capabilities the runs need as an error with the
// fix, a missing CAP_FOWNER as a warning.
func TestCapsMissing(t *testing.T) {
	e := env
	e.CapsAccess = func() error { return &scan.CapsError{Cause: "CAP_SYS_ADMIN is missing"} }
	e.FownerAccess = func() bool { return false }
	r := runEnv(t, healthy(t), cfg(t, "datasets:\n  - name: tiertest/data\n"), e)
	c := find(r, scan.CapsMsg)
	if c == nil || c.Level != slog.LevelError || c.Msg != scan.CapsMsg+": CAP_SYS_ADMIN is missing" ||
		!slices.Equal(c.Fix, []string{scan.CapsFix}) {
		t.Errorf("caps: %+v\n%s", c, dump(r))
	}
	if r.Errors() == 0 {
		t.Error("no error counted")
	}
	f := find(r, scan.FownerMsg)
	if f == nil || f.Level != slog.LevelWarn || !slices.Equal(f.Fix, []string{scan.FownerFix}) {
		t.Errorf("fowner: %+v\n%s", f, dump(r))
	}
}

// No datasets: tiering is off, check warns with the fix and exits 0
// (warnings only); a configured dataset has no such warning.
func TestCheckOff(t *testing.T) {
	r := run(t, healthy(t), cfg(t, "datasets: []\n"))
	f := find(r, config.OffMsg)
	if f == nil || f.Level != slog.LevelWarn || len(f.Fix) != 1 || f.Fix[0] != "zfs-tierd dataset add DATASET" {
		t.Fatalf("finding %+v in %+v", f, r.Findings)
	}
	if r.Errors() != 0 || len(r.Rows) != 0 {
		t.Errorf("errors %d, rows %+v", r.Errors(), r.Rows)
	}
	if find(run(t, healthy(t), cfg(t, "datasets:\n  - name: tiertest/data\n")), config.OffMsg) != nil {
		t.Error("off warning with a dataset")
	}
}

// check warns when the zfs send detection cannot read which binary root
// processes run (CAP_SYS_PTRACE missing).
func TestSendBlind(t *testing.T) {
	e := env
	e.SendAccess = func() bool { return false }
	r := runEnv(t, healthy(t), cfg(t, "datasets:\n  - name: tiertest/data\n"), e)
	w := find(r, scan.SendBlindMsg)
	if w == nil || w.Level != slog.LevelWarn || !slices.Equal(w.Fix, []string{scan.SendBlindFix}) {
		t.Errorf("send blind: %+v\n%s", w, dump(r))
	}
	e.SendAccess = func() bool { return true }
	if w := find(runEnv(t, healthy(t), cfg(t, "datasets:\n  - name: tiertest/data\n"), e), scan.SendBlindMsg); w != nil {
		t.Errorf("warned with CAP_SYS_PTRACE: %+v", w)
	}
}

// Pending correction markers: the state directory decides. A recorded
// member away during a night (info), one recorded whose property is gone
// (info: still corrected), one recorded after a zpool reguid (warning),
// a recorded filesystem that no longer exists (info: dropped), a
// property of another pool (info: the runs remove it inside the trees,
// leave it outside), an invalid one, an unrecorded one of this pool
// (warning: not trusted) – with the command that removes them – and a
// recorded one outside the configured trees.
func TestMarkerFindings(t *testing.T) {
	f := healthy(t)
	f.On("zpool get -Hp -o value guid tiertest", "4242\n")
	onTree(f, "tiertest/data", treeNode{"tiertest/data", "filesystem", "1048576", "local", "yes", "-"},
		treeNode{"tiertest/data/na", "filesystem", "1048576", "inherited from tiertest/data", "no", "-"},
		treeNode{"tiertest/data/nop", "filesystem", "1048576", "inherited from tiertest/data", "no", "-"},
		treeNode{"tiertest/data/rg", "filesystem", "1048576", "inherited from tiertest/data", "yes", "-"},
		treeNode{"tiertest/data/rc", "filesystem", "1048576", "inherited from tiertest/data", "yes", "-"},
		treeNode{"tiertest/data/forged", "filesystem", "1048576", "inherited from tiertest/data", "yes", "-"},
		treeNode{"tiertest/data/bad", "filesystem", "1048576", "inherited from tiertest/data", "yes", "-"})
	f.OnMarkers("tiertest", "tiertest/data/na\t4242,10,1765000000\tlocal\n"+
		"tiertest/data/rc\t4242,10,1765000000\treceived\n"+
		"tiertest/data/forged\t4242,1,1\tlocal\n"+
		"tiertest/data/bad\t"+strings.Repeat("x", 500)+"\tlocal\n"+
		"tiertest/rx\t77,10,1765000000\tlocal\n"+
		"tiertest/old\t4242,10,1765000000\tlocal\n")
	guid := func(n string) uint64 { g, _ := strconv.ParseUint(zfstest.GUIDOf(n), 10, 64); return g }
	var lines string
	for _, n := range []string{"tiertest/data", "tiertest/data/na", "tiertest/data/nop", "tiertest/data/rg", "tiertest/data/rc",
		"tiertest/data/forged", "tiertest/data/bad", "tiertest/rx", "tiertest/old"} {
		lines += n + "\t" + zfstest.GUIDOf(n) + "\n"
	}
	f.OnGUIDs("tiertest", lines)
	c := cfg(t, "datasets:\n  - name: tiertest/data\n")
	c.StateDir = t.TempDir()
	start := time.Unix(1765000000, 0)
	rec := func(ds string, pool uint64) night.Away {
		return night.Away{Pool: "tiertest", PoolGUID: pool, Dataset: ds, GUID: guid(ds), Txg: 10, Started: start}
	}
	destroyed := rec("tiertest/data/gone", 4242)
	destroyed.GUID = 5
	if _, err := (night.AwayStore{Dir: c.StateDir}).Mark([]night.Away{rec("tiertest/data/na", 4242), rec("tiertest/data/nop", 4242),
		rec("tiertest/data/rg", 1111), rec("tiertest/old", 4242), destroyed}); err != nil {
		t.Fatal(err)
	}
	r := run(t, f, c)
	var got []string
	for _, fd := range r.Findings {
		if strings.Contains(fd.Msg, "marker") || strings.Contains(fd.Msg, "away during a night") || strings.Contains(fd.Msg, "correction record") || strings.Contains(fd.Msg, "GUID changed") {
			fix := ""
			if len(fd.Fix) > 0 {
				fix = " " + fd.Fix[0]
			}
			got = append(got, fd.Level.String()+" "+fd.Scope+" "+fd.Msg[:20]+fix)
		}
	}
	want := []string{
		"INFO tiertest/data/gone correction record of",
		"INFO tiertest/data/na member away during a",
		"INFO tiertest/data/nop member away during a",
		"INFO tiertest/data/nop correction marker re",
		"INFO tiertest/data/rg member away during a",
		"INFO tiertest/data/rg correction marker re",
		"WARN tiertest/data/rg pool GUID changed: m",
		"INFO tiertest/old correction marker ou zfs inherit zfs-tierd:pending tiertest/old",
		"INFO tiertest/data/rc correction marker of",
		"WARN tiertest/data/forged correction marker no zfs inherit zfs-tierd:pending tiertest/data/forged",
		"WARN tiertest/data/bad invalid correction m zfs inherit zfs-tierd:pending tiertest/data/bad",
		"INFO tiertest/rx correction marker of zfs inherit zfs-tierd:pending tiertest/rx",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q\n%s", got, dump(r))
	}
	// A long value is cut in the report.
	if b := find(r, mover.MarkerInvalidMsg); b == nil || !strings.Contains(fmt.Sprint(b.Attrs), "(500 bytes)") || strings.Contains(fmt.Sprint(b.Attrs), strings.Repeat("x", 65)) {
		t.Errorf("invalid: %+v", b)
	}
}

// Proxmox guest storage in a tree is a warning (here the root: no fix), read from
// Proxmox's config only; without /etc/pve nothing.
func TestGuestStorage(t *testing.T) {
	e := env
	e.PVERoot = t.TempDir()
	c := cfg(t, "datasets:\n  - name: tiertest/data\n")
	if find(runEnv(t, healthy(t), c, e), mover.GuestStorageMsg) != nil {
		t.Fatal("warning without Proxmox")
	}
	dir := filepath.Join(e.PVERoot, "etc/pve/lxc")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.PVERoot, "etc/pve/storage.cfg"), []byte("zfspool: tank-ct\n\tpool tiertest/data\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "101.conf"), []byte("hostname: web\nrootfs: tank-ct:subvol-101-disk-0,size=8G\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := runEnv(t, healthy(t), c, e)
	f := find(r, mover.GuestStorageMsg)
	if f == nil || f.Level != slog.LevelWarn || f.Scope != "tiertest/data" ||
		!strings.HasSuffix(f.Msg, ": storage tank-ct (zfspool, pool tiertest/data)") || len(f.Fix) != 0 {
		t.Errorf("%+v\n%s", f, dump(r))
	}
}

// A leaf path from zpool status that is gone (device renamed after the
// import) makes zdb fail even with the wider search: the error gets a
// fix that refreshes the paths.
func TestLeafMissingFix(t *testing.T) {
	f := healthy(t)
	st := strings.ReplaceAll(fixture(t, "zpool-status-j.json"), "/var/tmp/tiertest/", "/nonexistent-zfs-tierd-test/")
	f.On("zpool status -j --json-int tiertest", st)
	f.Fail("zdb -C tiertest", "zdb: can't open '13440849014822894648': No such file or directory")
	r := run(t, f, cfg(t, "datasets:\n  - name: tiertest/data\n"))
	fd := find(r, "cannot read vdev layout")
	if fd == nil || fd.Level != slog.LevelError || len(fd.Fix) != 1 || fd.Fix[0] != zfs.LeafFix("tiertest") ||
		!strings.Contains(fmt.Sprint(fd.Attrs...), "/nonexistent-zfs-tierd-test/hdd1.img") {
		t.Fatalf("%s\n%+v", dump(r), fd)
	}
}
