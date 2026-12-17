package main

import (
	"bytes"
	"context"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"zfs-tierd/internal/logx"
	"zfs-tierd/internal/ui"
	"zfs-tierd/internal/zfs"
	"zfs-tierd/internal/zfs/zfstest"
)

// zfsCase is one way ZFS is unusable: the probe, the answer of
// `zfs version` ("" : not run) and the error with its fix.
type zfsCase struct {
	name             string
	missing          string
	noDev            bool
	version, failOut string
	want             string
}

var zfsCases = []zfsCase{
	{name: "no zfs", missing: "zfs",
		want: "error: zfs not found: zfs-tierd needs OpenZFS 2.4.1 or newer\n  zfs-tierd help --guide install\n"},
	{name: "no module", noDev: true, want: "error: ZFS kernel module not loaded\n  modprobe zfs\n"},
	{name: "module cannot be loaded", failOut: "The ZFS modules cannot be auto-loaded.\nTry running 'modprobe zfs' as root to manually load them.",
		want: "error: ZFS kernel module not loaded\n  modprobe zfs\n"},
	{name: "too old", version: "zfs-2.3.9-1\nzfs-kmod-2.3.9-1\n",
		want: "error: OpenZFS 2.3.9 is too old: zfs-tierd needs 2.4.1 or newer\n  zfs-tierd help --guide install\n"},
}

// useZFS makes the precheck and newZFS see tc; the returned fake answers
// nothing but `zfs version`.
func useZFS(t *testing.T, tc zfsCase) *zfstest.Fake {
	t.Helper()
	f := zfstest.New(t)
	switch {
	case tc.version != "":
		f.On("zfs version", tc.version)
	case tc.failOut != "":
		f.Fail("zfs version", tc.failOut)
	}
	oldProbe, oldNew := zfsProbe, newZFS
	t.Cleanup(func() { zfsProbe, newZFS = oldProbe, oldNew })
	zfsProbe = zfs.Probe{
		Find: func(tool string) bool { return tool != tc.missing },
		Stat: func(path string) error {
			if path == zfs.Device && tc.noDev {
				return fs.ErrNotExist
			}
			return nil
		},
	}
	newZFS = func(log *slog.Logger) *zfs.Client { return &zfs.Client{R: f, Log: log} }
	return f
}

// runPrechecked runs a command line through runCommand as run does without
// --log-format: human output, or the log only with --json. It returns
// stdout, the log and the exit code.
func runPrechecked(t *testing.T, args ...string) (stdout, log string, code int) {
	t.Helper()
	o, c, done, _, errs := parse(args...)
	if done {
		t.Fatalf("%v: code %d: %s", args, c, errs)
	}
	tmp, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	oldStdout := os.Stdout
	os.Stdout = tmp
	defer func() { os.Stdout = oldStdout }()
	var outb, logb bytes.Buffer
	var out *ui.Out
	var l *slog.Logger
	if o.json {
		l = slog.New(logx.NewPretty(&logb, slog.LevelWarn, false))
	} else {
		out = ui.New(&outb, &logb, false, false, false)
		l = slog.New(logx.NewPretty(out.LogWriter(), slog.LevelWarn, false))
	}
	code = runCommand(context.Background(), l, out, o)
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	direct, _ := io.ReadAll(tmp)
	return outb.String() + string(direct), logb.String(), code
}

// Every command that reads ZFS stops with the same one error and its fix
// when ZFS is missing, not loaded or too old: exit 1, nothing on stdout
// (--json included), no other command run.
func TestPrecheck(t *testing.T) {
	cmds := [][]string{
		{"status"}, {"status", "--short"}, {"status", "--json"},
		{"run-once"}, {"run-once", "--dry-run"}, {"run-once", "--dry-run", "--json"}, {"run-once", "--emergency"},
		{"explain", "/tank/a"}, {"explain", "--json", "/tank/a"}, {"check"}, {"check", "--json"}, {"check", "--full", "--json"},
		{"dataset"}, {"dataset", "--json"}, {"dataset", "add", "tank/a"}, {"dataset", "remove", "tank/a"},
		{"move", "--to", "hdd", "/tank/a"}, {"recover"},
	}
	for _, tc := range zfsCases {
		for _, args := range cmds {
			t.Run(tc.name+"/"+strings.Join(args, " "), func(t *testing.T) {
				f := useZFS(t, tc)
				cfg := filepath.Join(t.TempDir(), "config.yaml")
				stdout, log, code := runPrechecked(t, append([]string{"--config", cfg}, args...)...)
				if code != 1 || stdout != "" || log != tc.want {
					t.Errorf("code %d, stdout %q, log:\n%s\nwant:\n%s", code, stdout, log, tc.want)
				}
				if len(f.Calls) > 1 {
					t.Errorf("calls %v", f.Calls)
				}
			})
		}
	}
}

// The config commands do not need ZFS.
func TestPrecheckNotForConfig(t *testing.T) {
	useZFS(t, zfsCases[0])
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	if _, log, code := runPrechecked(t, "--config", cfg, "config"); code != 0 || strings.Contains(log, "not found") {
		t.Errorf("config: code %d, log %q", code, log)
	}
	// config --json: the document, without ZFS too.
	if stdout, log, code := runPrechecked(t, "--config", cfg, "config", "--json"); code != 0 || log != "" ||
		!strings.HasPrefix(stdout, `{"version":1,`) || !strings.Contains(stdout, `"exists":false,`) {
		t.Errorf("config --json: code %d, stdout %q, log %q", code, stdout, log)
	}
	for _, c := range []string{"config", "config edit", "config set", "config get"} {
		if needsZFS(c) {
			t.Errorf("%s needs ZFS", c)
		}
	}
}

// A usable ZFS: the precheck's `zfs version` is the only one the command
// runs (status reads the versions for its rewrite flags as well).
func TestPrecheckOnce(t *testing.T) {
	f := zfstest.New(t)
	f.On("zfs version", "zfs-2.4.5-1\nzfs-kmod-2.4.5-1\n")
	c := &zfs.Client{R: f}
	old := zfsProbe
	t.Cleanup(func() { zfsProbe = old })
	zfsProbe = zfs.Probe{Find: func(string) bool { return true }, Stat: func(string) error { return nil }}
	var b bytes.Buffer
	if !zfsReady(context.Background(), slog.New(slog.NewTextHandler(&b, nil)), c) {
		t.Fatalf("not ready: %s", b.String())
	}
	if vs, err := c.Versions(context.Background()); err != nil || vs.Kmod.String() != "2.4.5" {
		t.Fatal(vs, err)
	}
	if len(f.Calls) != 1 {
		t.Errorf("calls %v", f.Calls)
	}
}
