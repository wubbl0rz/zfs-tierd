//go:build integration

// Integration tests on throwaway pools tiertest-* from sparse image
// files in /var/tmp. They need root; run them with
// test/run-integration.sh. Each test works in its own pool
// tiertest-it-<test> (itPool, datasets <pool>/it-<name>) or in pools
// tiertest-<name> of its own (testPool), destroyed when it ends.
//
// Tests that call t.Parallel run together, after all serial tests.
// A test may be parallel only if it touches nothing outside its own
// pools: no sysctl or module tunable, no default lock (daemon), no
// recover --all, no pkill/pgrep by name, no listing of all pools (config,
// recover's report of windows on other pools), no process in a mount
// namespace of its own (it holds the other tests' mounts: their datasets
// cannot be destroyed while it runs), and no tight timing assertions
// that a busy machine could break.
package test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/rewrite"
	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/zfs"
)

var bin string // zfs-tierd binary

func TestMain(m *testing.M) {
	if p := os.Getenv(mmapEnv); p != "" {
		mmapWriter(p) // helper process of TestMmapWriter
	}
	if os.Getenv(idleEnv) != "" {
		idle() // helper process of TestOpenFiles
	}
	if d := os.Getenv(leaseEnv); d != "" {
		leaseHolder(d) // helper process of TestLeasedFiles
	}
	// Parallel tests on other pools: their windows are not foreign
	// windows of this test (TestRecoverRenamedPool names its pool).
	os.Setenv(zfs.OtherPoolsEnv, "")
	bin = os.Getenv("ZFS_TIERD_BIN")
	if os.Geteuid() != 0 || bin == "" {
		fmt.Fprintln(os.Stderr, "integration tests need root and ZFS_TIERD_BIN; use test/run-integration.sh")
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// slow skips a test in the quick tier (test/run-integration.sh --quick,
// -test.short): long tests of rare conditions and of zdb's formats
// (heavy setup: 140,000 files, 1-2 GiB of data, degraded pools, hung
// FUSE mounts, racers). The full run before a commit runs them all.
func slow(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("slow: skipped in the quick tier (-short)")
	}
}

// withStateDir adds --state-dir to a zfs-tierd command line unless it
// has one: the directory of the --config file (a scratch directory of the
// test), else a new temporary directory. Tests never use the default
// (next to the binary, shared by all tests).
func withStateDir(t *testing.T, args []string) []string {
	t.Helper()
	if slices.Contains(args, "--state-dir") {
		return args
	}
	dir := ""
	if i := slices.Index(args, "--config"); i >= 0 && i+1 < len(args) {
		dir = filepath.Dir(args[i+1])
	} else {
		dir = t.TempDir()
	}
	return append([]string{"--state-dir", dir}, args...)
}

// rewriteHook writes a shell script with body and returns the
// environment entry that makes the rewrite child run it before every
// ioctl (rewrite.HookEnv; arguments: path, flags in hex, offset,
// length).
func rewriteHook(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "hook")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return rewrite.HookEnv + "=" + p
}

// binOverride maps a top-level test to another zfs-tierd binary for its
// commands (useBin).
var binOverride sync.Map

// useBin runs the zfs-tierd commands of the test (tierd, cli, human)
// with the binary at path until the test ends.
func useBin(t *testing.T, path string) {
	top, _, _ := strings.Cut(t.Name(), "/")
	binOverride.Store(top, path)
	t.Cleanup(func() { binOverride.Delete(top) })
}

// binOf returns the zfs-tierd binary of the test: bin unless useBin.
func binOf(t *testing.T) string {
	top, _, _ := strings.Cut(t.Name(), "/")
	if p, ok := binOverride.Load(top); ok {
		return p.(string)
	}
	return bin
}

// tierd is exec.Command for the zfs-tierd binary with withStateDir.
func tierd(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	return exec.Command(binOf(t), withStateDir(t, args)...)
}

func run(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
	}
	return string(out)
}

// itPools maps a top-level test to its pool (itPool).
var itPools sync.Map

// itPool returns the pool of the (top-level) test: tiertest-it-<test
// name>, created on first use with the layout of test/setup-pool.sh (an
// 8 GiB HDD and a mirrored 4 GiB special vdev, sparse images in
// /var/tmp/<pool>, mounted at /<pool>) and destroyed when the test ends.
// A leftover of an aborted run is destroyed first.
func itPool(t *testing.T) string {
	t.Helper()
	top, _, _ := strings.Cut(t.Name(), "/")
	if p, ok := itPools.Load(top); ok {
		return p.(string)
	}
	p := throwawayPrefix + "it-" + strings.ToLower(strings.TrimPrefix(top, "Test"))
	assertThrowaway(t, p)
	dir := "/var/tmp/" + p
	destroyPool(t, p)
	os.RemoveAll(dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		itPools.Delete(top)
		destroyPool(t, p)
		os.RemoveAll(dir)
		os.Remove("/" + p) // the empty mountpoint
	})
	run(t, "truncate", "-s", "8G", dir+"/h1")
	run(t, "truncate", "-s", "4G", dir+"/s1", dir+"/s2")
	// -f: single HDD + mirrored special vdev (only in a test pool).
	run(t, "zpool", "create", "-f", "-o", "ashift=12", p, dir+"/h1", "special", "mirror", dir+"/s1", dir+"/s2")
	itPools.Store(top, p)
	return p
}

// dataset creates <itPool>/it-<name> (recordsize 1M, everything to SSD)
// and returns its name and mountpoint.
func dataset(t *testing.T, name string, extra ...string) (string, string) {
	t.Helper()
	ds := itPool(t) + "/it-" + name
	exec.Command("zfs", "destroy", "-r", ds).Run()
	args := append([]string{"create", "-o", "recordsize=1M", "-o", "special_small_blocks=1M"}, extra...)
	run(t, "zfs", append(args, ds)...)
	t.Cleanup(func() {
		for i := 0; i < 5; i++ {
			if exec.Command("zfs", "destroy", "-r", ds).Run() == nil {
				return
			}
			time.Sleep(time.Second)
		}
		t.Errorf("cannot destroy %s", ds)
	})
	return ds, "/" + ds
}

func writeRandom(t *testing.T, path string, size int64) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := io.CopyN(f, rand.Reader, size); err != nil {
		t.Fatal(err)
	}
}

// shortCtimeTolerance shortens the correction run's ctime tolerance
// (10 s) to 1 s in the testhook binary: a test that needs files older
// than the tolerance sleeps 1.1 s instead of 11 s.
var shortCtimeTolerance = mover.CtimeToleranceEnv + "=1s"

// poolSync syncs the pool of the test (itPool).
func poolSync(t *testing.T) { run(t, "zpool", "sync", itPool(t)) }

// config writes a config for one dataset and returns its path.
func config(t *testing.T, ds, extra string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.yaml")
	entry := "  - name: " + ds + "\n"
	if !strings.Contains(extra, "rules:") {
		entry += "    rules:\n      min_age: 0\n"
	}
	c := "schedule: \"02:00-06:00\"\nbatch:\n  max_bytes: 32M\n  max_seconds: 5\ndatasets:\n" + entry + minAge0(extra)
	if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// record is one JSON log line.
type record map[string]any

func (r record) msg() string { s, _ := r["msg"].(string); return s }

// is reports whether the message is msg, also with details after a
// colon ("run finished: ok, moved 3 files, ...").
func (r record) is(msg string) bool {
	return r.msg() == msg || strings.HasPrefix(r.msg(), msg+": ")
}

// get follows a dotted path into slog groups ("move.files").
func (r record) get(path string) any {
	var cur any = map[string]any(r)
	for _, k := range strings.Split(path, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = m[k]
	}
	return cur
}

func (r record) num(path string) int {
	f, _ := r.get(path).(float64)
	return int(f)
}

func (r record) str(path string) string { s, _ := r.get(path).(string); return s }

type result struct {
	code int
	logs []record
	raw  string
}

func (r result) find(msg string) record {
	for _, l := range r.logs {
		if l.is(msg) {
			return l
		}
	}
	return nil
}

func (r result) must(t *testing.T, msg string) record {
	t.Helper()
	l := r.find(msg)
	if l == nil {
		t.Fatalf("no log %q in:\n%s", msg, r.raw)
	}
	return l
}

// cli runs zfs-tierd with JSON logs. onLog (optional) sees every record
// while the command runs; it gets the process so it can signal it.
func cli(t *testing.T, onLog func(record, *os.Process), args ...string) result {
	t.Helper()
	return cliEnv(t, nil, onLog, args...)
}

// cliEnv is cli with extra environment variables (e.g. PATH).
func cliEnv(t *testing.T, env []string, onLog func(record, *os.Process), args ...string) result {
	t.Helper()
	flags := []string{"--log-format", "json", "--debug"}
	// A lock of its own for the commands that take the lock.
	if slices.ContainsFunc(args, func(a string) bool {
		return slices.Contains([]string{"run-once", "recover", "move", "pin", "unpin"}, a)
	}) &&
		!slices.Contains(args, "--lock") {
		flags = append(flags, "--lock", filepath.Join(t.TempDir(), "lock"))
	}
	cmd := tierd(t, append(flags, args...)...)
	if env != nil {
		cmd.Env = append(os.Environ(), env...)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var res result
	var raw bytes.Buffer
	sc := bufio.NewScanner(stderr)
	for sc.Scan() {
		line := sc.Bytes()
		raw.Write(line)
		raw.WriteByte('\n')
		var r record
		if json.Unmarshal(line, &r) != nil {
			continue
		}
		res.logs = append(res.logs, r)
		if onLog != nil {
			onLog(r, cmd.Process)
		}
	}
	err = cmd.Wait()
	res.raw = raw.String()
	if ee, ok := err.(*exec.ExitError); ok {
		res.code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return res
}

// runOnce runs the mover now and requires success.
func runOnce(t *testing.T, cfg string) result {
	t.Helper()
	r := cli(t, nil, "--config", cfg, "--now", "run-once")
	if r.code != 0 {
		t.Fatalf("run-once exit %d:\n%s", r.code, r.raw)
	}
	return r
}

// place says where a file's data lives.
type place string

const (
	onSSD    place = "ssd"
	onHDD    place = "hdd"
	mixed    place = "mixed"
	embedded place = "embedded" // no data blocks of its own
)

// placement maps every file (first path) of a dataset to its place.
func placement(t *testing.T, ds, mp string) map[string]place {
	t.Helper()
	return placementPool(t, itPool(t), ds, mp)
}

// inventoryOf runs the inventory of one filesystem of pool p for the
// files of tree.
func inventoryOf(t *testing.T, p, ds string, special map[uint64]bool, tree *scan.Tree) map[uint64]zfs.FileMap {
	t.Helper()
	inv, err := zfs.New().Inventory(context.Background(), p, zfs.Placement{Special: special}, []zfs.Want{{Name: ds, File: func(o uint64) (zfs.FileInfo, bool) {
		f, ok := tree.Lookup(o)
		if !ok {
			return zfs.FileInfo{}, false
		}
		return fileInfo(f), true
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if inv.Err[0] != nil {
		t.Fatal(inv.Err[0])
	}
	return inv.Files[0]
}

// vdevCache holds the result of TopVdevs per pool and vdev set (the
// GUIDs of `zpool status`): TopVdevs runs `zdb -C` and dumps the ZAP of
// every removed vdev with `zdb -dddd`, each of which takes about a
// second.
var vdevCache = struct {
	sync.Mutex
	m map[string][]zfs.TopVdev
}{m: map[string][]zfs.TopVdev{}}

// topVdevs is zfs.Client.TopVdevs of pool p with the vdev IDs cached
// while the pool's vdevs stay the same; the allocation and state come
// from a fresh `zpool status`. A new pool of the same name, an added or
// removed vdev change the GUIDs and read the vdev config again.
func topVdevs(t *testing.T, p string) []zfs.TopVdev {
	t.Helper()
	ctx := context.Background()
	c := zfs.New()
	fresh, err := c.PoolVdevs(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	key := p
	for _, v := range fresh {
		key += fmt.Sprintf(" %d", v.GUID)
	}
	vdevCache.Lock()
	vs, ok := vdevCache.m[key]
	vdevCache.Unlock()
	if !ok {
		if vs, err = c.TopVdevs(ctx, p); err != nil {
			t.Fatal(err)
		}
		vdevCache.Lock()
		vdevCache.m[key] = vs
		vdevCache.Unlock()
	}
	vs = slices.Clone(vs)
	for i := range vs {
		for _, f := range fresh {
			if f.GUID == vs[i].GUID {
				vs[i].Alloc, vs[i].State = f.Alloc, f.State
			}
		}
	}
	return vs
}

// placementPool is placement for a dataset in pool p.
func placementPool(t *testing.T, p, ds, mp string) map[string]place {
	t.Helper()
	vs := topVdevs(t, p)
	run(t, "zpool", "sync", p)
	tree, err := scan.Walk(mp)
	if err != nil {
		t.Fatal(err)
	}
	inv := inventoryOf(t, p, ds, zfs.SpecialIDs(vs), tree)
	m := map[string]place{}
	for ino, f := range tree.Files() {
		var s, h uint64
		for _, e := range inv[ino].Extents {
			if e.Class == zfs.ClassSSD {
				s += e.Length
			} else {
				h += e.Length
			}
		}
		switch {
		case s > 0 && h > 0:
			m[f.Paths[0]] = mixed
		case s > 0:
			m[f.Paths[0]] = onSSD
		case h > 0:
			m[f.Paths[0]] = onHDD
		default:
			m[f.Paths[0]] = embedded
		}
	}
	return m
}

func expectPlaces(t *testing.T, got map[string]place, want map[string]place) {
	t.Helper()
	for p, w := range want {
		if got[p] != w {
			t.Errorf("%s: %s, want %s", p, got[p], w)
		}
	}
}

// specialAlloc returns the bytes allocated on the special vdevs.
func specialAlloc(t *testing.T) uint64 {
	t.Helper()
	poolSync(t)
	vs := topVdevs(t, itPool(t))
	var n uint64
	for _, v := range vs {
		if v.Class == "special" {
			n += v.Alloc
		}
	}
	return n
}

// holder keeps a file open in a separate process until stopped.
type holder struct {
	cmd  *exec.Cmd
	once sync.Once
}

// hold opens path for writing (">>") or reading ("<") in a shell. With
// nsPath, the shell runs in its own mount namespace and sees the dataset
// bind-mounted at nsPath – like a process in an LXC container.
func hold(t *testing.T, mode, path, nsPath string) *holder {
	t.Helper()
	var cmd *exec.Cmd
	if nsPath == "" {
		cmd = exec.Command("sh", "-c", fmt.Sprintf(`exec 3%s"$1"; echo ready; exec sleep 600`, mode), "sh", path)
	} else {
		dir, base := filepath.Dir(path), filepath.Base(path)
		script := fmt.Sprintf(`mkdir -p %q && mount --bind %q %q && exec 3%s"%s/%s"; echo ready; exec sleep 600`,
			nsPath, dir, nsPath, mode, nsPath, base)
		cmd = exec.Command("unshare", "-m", "--propagation", "private", "sh", "-c", script)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, _ := bufio.NewReader(out).ReadString('\n')
	if strings.TrimSpace(line) != "ready" {
		t.Fatalf("holder did not start: %q", line)
	}
	h := &holder{cmd: cmd}
	t.Cleanup(h.stop)
	return h
}

func (h *holder) stop() {
	h.once.Do(func() {
		h.cmd.Process.Kill()
		h.cmd.Wait()
	})
}

// prop returns a dataset property value and source.
func prop(t *testing.T, ds, p string) (string, string) {
	t.Helper()
	f := strings.Fields(run(t, "zfs", "get", "-H", "-p", "-o", "value,source", p, ds))
	if len(f) < 2 {
		t.Fatalf("zfs get %s %s: %v", p, ds, f)
	}
	return f[0], strings.Join(f[1:], " ")
}

// inode returns the inode (ZFS object number) of p.
func inode(t *testing.T, p string) uint64 {
	t.Helper()
	var st syscall.Stat_t
	if err := syscall.Lstat(p, &st); err != nil {
		t.Fatal(err)
	}
	return st.Ino
}

// minAge0 adds "min_age: 0" below the "    rules:" line of a dataset
// entry that has no min_age: the tests move files written moments ago,
// the default min_age (24h) would keep them on the SSD.
func minAge0(entry string) string {
	if strings.Contains(entry, "min_age") {
		return entry
	}
	return strings.Replace(entry, "    rules:\n", "    rules:\n      min_age: 0\n", 1)
}
