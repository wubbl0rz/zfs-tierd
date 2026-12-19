//go:build integration

package test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"zfs-tierd/internal/zfs"
)

// The daemon tests use the default mover lock (/run/zfs-tierd.lock):
// with a private lock the daemon's recover loop could close the windows
// of a zfs-tierd run someone started by hand meanwhile. The daemon lock
// is therefore the default one too; a daemon running on this machine
// makes these tests fail instead of interfering.

// daemonProc is a running `zfs-tierd daemon` with JSON logs.
type daemonProc struct {
	cmd  *exec.Cmd
	mu   sync.Mutex
	logs []record
	raw  bytes.Buffer
	done chan struct{}
	code int
}

// startDaemon starts the daemon with the given extra flags and
// environment; it is killed when the test ends.
// testLocks holds one lock directory per test, shared by its daemons.
var testLocks sync.Map

// testLock is the mover lock of test t: the same for all daemons of t.
func testLock(t *testing.T) string {
	if p, ok := testLocks.Load(t.Name()); ok {
		return p.(string)
	}
	p := filepath.Join(t.TempDir(), "lock")
	testLocks.Store(t.Name(), p)
	return p
}

func startDaemon(t *testing.T, env []string, flags ...string) *daemonProc {
	t.Helper()
	args := append([]string{"--log-format", "json", "--debug"}, flags...)
	if !slices.Contains(flags, "--lock") {
		// The daemon lock sits next to the mover lock: a lock of the test's
		// own keeps an installed zfs-tierd.service out of the way.
		args = append(args, "--lock", testLock(t))
	}
	cmd := tierd(t, append(args, "daemon")...)
	cmd.Env = append(os.Environ(), env...)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	d := &daemonProc{cmd: cmd, done: make(chan struct{})}
	go func() {
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			var r record
			ok := json.Unmarshal(sc.Bytes(), &r) == nil
			d.mu.Lock()
			d.raw.Write(sc.Bytes())
			d.raw.WriteByte('\n')
			if ok {
				d.logs = append(d.logs, r)
			}
			d.mu.Unlock()
		}
		err := cmd.Wait()
		d.mu.Lock()
		if ee, ok := err.(*exec.ExitError); ok {
			d.code = ee.ExitCode()
			if ee.ExitCode() == -1 {
				d.code = -int(ee.Sys().(syscall.WaitStatus).Signal())
			}
		}
		d.mu.Unlock()
		close(d.done)
	}()
	t.Cleanup(func() {
		select {
		case <-d.done:
		default:
			cmd.Process.Signal(syscall.SIGTERM)
			select {
			case <-d.done:
			case <-time.After(30 * time.Second):
				cmd.Process.Kill()
				<-d.done
			}
		}
		if t.Failed() {
			t.Logf("daemon log:\n%s", d.output())
		}
	})
	return d
}

func (d *daemonProc) output() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.raw.String()
}

// find returns the first record with msg (and, if given, the dataset).
func (d *daemonProc) find(msg, dataset string) record {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, r := range d.logs {
		if r.is(msg) && (dataset == "" || r.str("dataset") == dataset) {
			return r
		}
	}
	return nil
}

// waitFor waits until a record with msg (and dataset) is logged.
func (d *daemonProc) waitFor(t *testing.T, msg, dataset string, timeout time.Duration) record {
	t.Helper()
	end := time.Now().Add(timeout)
	for time.Now().Before(end) {
		if r := d.find(msg, dataset); r != nil {
			return r
		}
		select {
		case <-d.done:
			if r := d.find(msg, dataset); r != nil {
				return r
			}
			t.Fatalf("daemon exited (code %d) without logging %q:\n%s", d.code, msg, d.output())
		case <-time.After(50 * time.Millisecond):
		}
	}
	t.Fatalf("no log %q within %v:\n%s", msg, timeout, d.output())
	return nil
}

// wait waits for the exit and returns the code (-signal if killed).
func (d *daemonProc) wait(t *testing.T, timeout time.Duration) int {
	t.Helper()
	select {
	case <-d.done:
		return d.code
	case <-time.After(timeout):
		t.Fatalf("daemon did not exit within %v:\n%s", timeout, d.output())
	}
	return 0
}

func (d *daemonProc) signal(t *testing.T, s os.Signal) {
	t.Helper()
	if err := d.cmd.Process.Signal(s); err != nil {
		t.Fatal(err)
	}
}

// schedule returns a window around now ("covering"), or one that starts
// in three hours.
func schedule(covering bool) string {
	now := time.Now()
	if covering {
		return now.Add(-time.Minute).Format("15:04") + "-" + now.Add(time.Hour).Format("15:04")
	}
	return now.Add(3*time.Hour).Format("15:04") + "-" + now.Add(4*time.Hour).Format("15:04")
}

// daemonConfig writes a config for ds with the given schedule.
func daemonConfig(t *testing.T, ds, sched string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.yaml")
	c := fmt.Sprintf("schedule: %q\nbatch:\n  max_bytes: 32M\n  max_seconds: 5\ndatasets:\n  - name: %s\n    rules:\n      min_age: 0\n", sched, ds)
	if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// hangingRewrite returns the environment for a zfs-tierd whose rewrites
// of files below /<itPool>/it-* hang (sleep 47 in the rewrite test
// hook) until the watchdog or a signal kills the rewrite child.
func hangingRewrite(t *testing.T) string {
	t.Helper()
	h := rewriteHook(t, fmt.Sprintf("case \"$1\" in /%s/it-*) exec sleep 47 ;; esac\n", itPool(t)))
	t.Cleanup(func() { exec.Command("pkill", "-x", "-f", "sleep 47").Run() })
	return h
}

// waitWindow waits until ds has an open window (local journal).
func waitWindow(t *testing.T, ds string, timeout time.Duration) {
	t.Helper()
	end := time.Now().Add(timeout)
	for time.Now().Before(end) {
		if _, src := prop(t, ds, "zfs-tierd:window"); src == "local" {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s: no window opened within %v", ds, timeout)
}

// expectClosed checks that ds has no window and its rule is back.
func expectClosed(t *testing.T, ds string) {
	t.Helper()
	if _, src := prop(t, ds, "zfs-tierd:window"); src == "local" {
		t.Errorf("%s: window journal left behind", ds)
	}
	if v, src := prop(t, ds, "special_small_blocks"); v != "1048576" || src != "local" {
		t.Errorf("%s: special_small_blocks %s %s", ds, v, src)
	}
}

// (a) Started inside the schedule window the daemon moves at once.
func TestDaemonRun(t *testing.T) {
	ds, mp := dataset(t, "daemon-run")
	writeRandom(t, mp+"/a.bin", 3*MiB)
	writeRandom(t, mp+"/sub/b.bin", 5*MiB)
	poolSync(t)
	d := startDaemon(t, nil, "--config", daemonConfig(t, ds, schedule(true)))
	d.waitFor(t, "run finished", "", 2*time.Minute)
	if r := d.find("mover done", ds); r == nil || r.num("moved.files") != 2 {
		t.Errorf("mover done: %v", r)
	}
	expectPlaces(t, placement(t, ds, mp), map[string]place{"a.bin": onHDD, "sub/b.bin": onHDD})
	expectClosed(t, ds)
	d.waitFor(t, "waiting for the schedule", "", 30*time.Second)
	d.signal(t, syscall.SIGTERM)
	if code := d.wait(t, 30*time.Second); code != 0 {
		t.Fatalf("exit %d", code)
	}
}

// (b) SIGTERM while a (hanging) rewrite holds a window open: the window
// is closed and the daemon exits 0.
func TestDaemonSigterm(t *testing.T) {
	ds, mp := dataset(t, "daemon-term")
	writeRandom(t, mp+"/a.bin", 3*MiB)
	poolSync(t)
	d := startDaemon(t, []string{hangingRewrite(t)}, "--config", daemonConfig(t, ds, schedule(true)))
	waitWindow(t, ds, time.Minute)
	d.signal(t, syscall.SIGTERM)
	if code := d.wait(t, time.Minute); code != 0 {
		t.Fatalf("exit %d", code)
	}
	expectClosed(t, ds)
	d.waitFor(t, "stopped", "", time.Second)
}

// (c) SIGKILL with an open window: the restarted daemon closes it before
// it reports ready.
func TestDaemonKillRestart(t *testing.T) {
	ds, mp := dataset(t, "daemon-kill")
	writeRandom(t, mp+"/a.bin", 3*MiB)
	poolSync(t)
	d := startDaemon(t, []string{hangingRewrite(t)}, "--config", daemonConfig(t, ds, schedule(true)))
	waitWindow(t, ds, time.Minute)
	d.signal(t, syscall.SIGKILL)
	d.wait(t, 30*time.Second)
	if v, src := prop(t, ds, "zfs-tierd:window"); src != "local" {
		t.Fatalf("window closed without the daemon: %s %s", v, src)
	}

	d = startDaemon(t, nil, "--config", daemonConfig(t, ds, schedule(false)))
	r := d.waitFor(t, "closed window left open by a crash", ds, 30*time.Second)
	if r.str("level") != "WARN" {
		t.Errorf("recover record: %v", r)
	}
	d.waitFor(t, "daemon started", "", 10*time.Second)
	expectClosed(t, ds)
}

// (d) The recover loop closes a crashed window on a pool of the config
// within its interval, and leaves windows on other pools alone.
func TestDaemonRecoverLoop(t *testing.T) {
	ds, _ := dataset(t, "daemon-loop")
	other := mkds(t, testPool(t, "dloop", 12, "h1")+"/w")
	t.Setenv(zfs.OtherPoolsEnv, zfs.PoolOf(other)) // TestMain hides other pools
	d := startDaemon(t, nil, "--config", daemonConfig(t, ds, schedule(false)), "--recover-interval", "2s")
	d.waitFor(t, "waiting for the schedule", "", 30*time.Second)

	run(t, "zfs", "set", "zfs-tierd:window=1048576,local", "special_small_blocks=0", ds)
	run(t, "zfs", "set", "zfs-tierd:window=1048576,local", "special_small_blocks=0", other)
	d.waitFor(t, "closed window left open by a crash", ds, 15*time.Second)
	expectClosed(t, ds)
	// Set by hand, not by a night of zfs-tierd: a warning whose fix only
	// removes the journal.
	if w := d.waitFor(t, zfs.ForeignWindowMsg, other, 10*time.Second); w.str("level") != "WARN" ||
		w.str("fix") != "zfs inherit zfs-tierd:window "+other {
		t.Errorf("window on another pool: %v", w)
	}
	if _, src := prop(t, other, "zfs-tierd:window"); src != "local" {
		t.Fatalf("%s: window on a pool outside the config closed", other)
	}
	if d.find("closed window left open by a crash", other) != nil {
		t.Fatalf("daemon closed %s", other)
	}
}

// Windows on pools outside the config: recover and run-once leave them
// open, recover --all and recover with a broken config close them.
func TestRecoverPoolScope(t *testing.T) {
	ds, _ := dataset(t, "scope")
	other := mkds(t, testPool(t, "scope", 12, "h1")+"/w")
	t.Setenv(zfs.OtherPoolsEnv, zfs.PoolOf(other)) // TestMain hides other pools
	cfg := daemonConfig(t, ds, schedule(false))
	open := func() {
		run(t, "zfs", "set", "zfs-tierd:window=1048576,local", "special_small_blocks=0", other)
	}
	isOpen := func() bool { _, src := prop(t, other, "zfs-tierd:window"); return src == "local" }
	// Default lock (see above): never closes the windows of a running mover.
	tierd := func(args ...string) string {
		out, err := tierd(t, append([]string{"--log-format", "json"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		return string(out)
	}

	open()
	// Set by hand, not by a night of zfs-tierd: a warning, exit 0
	// (TestRecoverRenamedPool: a window of zfs-tierd exits 1).
	b, err := exec.Command(binOf(t), withStateDir(t, []string{"--log-format", "json", "--config", cfg, "recover"})...).CombinedOutput()
	if err != nil {
		t.Errorf("recover with a hand-set window on another pool: %v, want exit 0", err)
	}
	if out := string(b); !isOpen() || !strings.Contains(out, zfs.ForeignWindowMsg) {
		t.Fatalf("recover closed or did not report a window outside the config:\n%s", out)
	}
	tierd("--config", cfg, "--now", "run-once")
	if !isOpen() {
		t.Fatal("run-once closed a window outside the config")
	}
	tierd("--config", cfg, "recover", "--all")
	if isOpen() {
		t.Fatal("recover --all left the window open")
	}

	open()
	broken := filepath.Join(t.TempDir(), "broken.yaml")
	os.WriteFile(broken, []byte("schedule: [\n"), 0o644)
	out := tierd("--config", broken, "recover")
	if isOpen() || !strings.Contains(out, "config unreadable: recovering windows on all pools") {
		t.Fatalf("recover with a broken config left the window open:\n%s", out)
	}
}

// (e) SIGHUP with a broken config: error logged, the daemon keeps running.
func TestDaemonReloadBroken(t *testing.T) {
	ds, _ := dataset(t, "daemon-hup")
	cfg := daemonConfig(t, ds, schedule(false))
	d := startDaemon(t, nil, "--config", cfg)
	d.waitFor(t, "daemon started", "", 30*time.Second)
	if err := os.WriteFile(cfg, []byte("schedule: [\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	d.signal(t, syscall.SIGHUP)
	if r := d.waitFor(t, "config reload failed: keeping the previous config", "", 10*time.Second); r.str("level") != "ERROR" {
		t.Errorf("reload record: %v", r)
	}
	select {
	case <-d.done:
		t.Fatalf("daemon exited after SIGHUP:\n%s", d.output())
	case <-time.After(500 * time.Millisecond):
	}
	d.signal(t, syscall.SIGTERM)
	if code := d.wait(t, 30*time.Second); code != 0 {
		t.Fatalf("exit %d", code)
	}
}

// (e2) A hand-edited config is not read until a reload: status warns;
// config set makes the daemon read it at once and the log names the
// change; a broken file keeps the previous config (status says so).
func TestDaemonReloadByCommand(t *testing.T) {
	ds, _ := dataset(t, "daemon-cmd")
	cfg := daemonConfig(t, ds, schedule(false))
	good, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	d := startDaemon(t, nil, "--config", cfg)
	d.waitFor(t, "daemon started", "", 30*time.Second)
	status := func() string {
		out, _ := tierd(t, "--config", cfg, "--lock", testLock(t), "status").CombinedOutput()
		return string(out)
	}
	if out := status(); strings.Contains(out, "config changed") {
		t.Fatalf("status before any change:\n%s", out)
	}
	edited := strings.Replace(string(good), "max_seconds: 5", "max_seconds: 6", 1)
	if err := os.WriteFile(cfg, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	if out := status(); !strings.Contains(out, "running, config changed since read") ||
		!strings.Contains(out, "systemctl reload zfs-tierd") {
		t.Errorf("status after a hand edit:\n%s", out)
	}
	if d.find("config reloaded", "") != nil {
		t.Fatalf("hand edit read without a reload:\n%s", d.output())
	}

	if out, err := tierd(t, "--config", cfg, "--lock", testLock(t), "config", "set", "batch.max_seconds", "7").CombinedOutput(); err != nil {
		t.Fatalf("config set: %v\n%s", err, out)
	}
	if r := d.waitFor(t, "config reloaded", "", 10*time.Second); r.num("changes") != 1 {
		t.Errorf("reload record: %v", r)
	}
	if r := d.find("config changed", ""); r == nil || r.str("option") != "batch.max_seconds" || r.str("old") != "5" || r.str("new") != "7" {
		t.Errorf("change record: %v\n%s", r, d.output())
	}
	if out := status(); strings.Contains(out, "config changed") {
		t.Errorf("status after config set:\n%s", out)
	}

	if err := os.WriteFile(cfg, []byte("schedule: [\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	d.signal(t, syscall.SIGHUP)
	if r := d.waitFor(t, "config reload failed: keeping the previous config", "", 10*time.Second); r.str("level") != "ERROR" {
		t.Errorf("reload record: %v", r)
	}
	if out := status(); !strings.Contains(out, "daemon keeps the previous config") {
		t.Errorf("status with the broken config:\n%s", out)
	}
	d.signal(t, syscall.SIGTERM)
	if code := d.wait(t, 30*time.Second); code != 0 {
		t.Fatalf("exit %d", code)
	}
}

// (f) A second daemon refuses to start.
func TestDaemonSecondInstance(t *testing.T) {
	ds, _ := dataset(t, "daemon-two")
	cfg := daemonConfig(t, ds, schedule(false))
	d := startDaemon(t, nil, "--config", cfg)
	d.waitFor(t, "daemon started", "", 30*time.Second)
	d2 := startDaemon(t, nil, "--config", cfg)
	if code := d2.wait(t, 30*time.Second); code != 1 {
		t.Fatalf("second daemon exit %d:\n%s", code, d2.output())
	}
	d2.waitFor(t, "another zfs-tierd daemon is running: not starting", "", time.Second)
	if d.find("stopping", "") != nil {
		t.Fatal("first daemon stopped")
	}
}

// (g) READY=1 reaches $NOTIFY_SOCKET, after a STATUS line.
func TestDaemonNotify(t *testing.T) {
	ds, _ := dataset(t, "daemon-notify")
	sock := filepath.Join(t.TempDir(), "notify")
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: sock, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	d := startDaemon(t, []string{"NOTIFY_SOCKET=" + sock}, "--config", daemonConfig(t, ds, schedule(false)))
	var got []string
	buf := make([]byte, 4096)
	conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	for len(got) < 3 {
		n, err := conn.Read(buf)
		if err != nil {
			t.Fatalf("notifications so far %q: %v\n%s", got, err, d.output())
		}
		got = append(got, string(buf[:n]))
	}
	if got[0] != "STATUS=recovering open windows" || got[1] != "READY=1" || !strings.HasPrefix(got[2], "STATUS=idle, next run ") {
		t.Fatalf("notifications: %q", got)
	}
	d.signal(t, syscall.SIGTERM)
	conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	n, err := conn.Read(buf)
	if err != nil || string(buf[:n]) != "STOPPING=1" {
		t.Fatalf("after SIGTERM: %q %v", buf[:n], err)
	}
	if code := d.wait(t, 30*time.Second); code != 0 {
		t.Fatalf("exit %d", code)
	}
}
