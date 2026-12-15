package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"zfs-tierd/internal/config"
)

// setDefaults sets the build-time defaults for one test.
func setDefaults(t *testing.T, cfg, state string) {
	t.Helper()
	oc, osd := defaultConfig, defaultStateDir
	defaultConfig, defaultStateDir = cfg, state
	t.Cleanup(func() { defaultConfig, defaultStateDir = oc, osd })
}

func TestPathDefaults(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	exe, _ = filepath.EvalSymlinks(exe)
	bin := filepath.Dir(exe)

	setDefaults(t, "", "")
	if p, _ := configPath(""); p != filepath.Join(bin, config.FileName) {
		t.Errorf("config default %q, want next to the binary %q", p, bin)
	}
	if d, _ := stateDirPath(""); d != bin {
		t.Errorf("state dir default %q, want %q", d, bin)
	}
	if p, _ := configPath("/x/c.yaml"); p != "/x/c.yaml" {
		t.Errorf("--config ignored: %q", p)
	}
	// --config never moves the state: it belongs to the installation.
	if d, _ := stateDirPath(""); d != bin {
		t.Errorf("state dir %q", d)
	}
	if d, _ := stateDirPath("/s"); d != "/s" {
		t.Errorf("--state-dir ignored: %q", d)
	}

	setDefaults(t, "/etc/zfs-tierd/config.yaml", "/var/lib/zfs-tierd")
	if p, _ := configPath(""); p != "/etc/zfs-tierd/config.yaml" {
		t.Errorf("build-time config default ignored: %q", p)
	}
	if d, _ := stateDirPath(""); d != "/var/lib/zfs-tierd" {
		t.Errorf("build-time state dir ignored: %q", d)
	}
	if d, _ := stateDirPath("/s"); d != "/s" {
		t.Errorf("--state-dir does not override the build-time default: %q", d)
	}
}

// readConfig sets the state directory: --state-dir, else the default,
// never the directory of the config.
func TestReadConfigStateDir(t *testing.T) {
	setDefaults(t, "", "/var/lib/zfs-tierd")
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte("schedule: \"02:00-06:00\"\ndatasets:\n  - name: tank/data\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := readConfig(p, "")
	if err != nil || cfg.StateDir != "/var/lib/zfs-tierd" || cfg.Path != p {
		t.Fatalf("cfg %+v err %v", cfg, err)
	}
	if cfg, err = readConfig(p, "/s"); err != nil || cfg.StateDir != "/s" {
		t.Fatalf("cfg %+v err %v", cfg, err)
	}
}

// A package build sets the defaults with -ldflags -X; the help
// shows them.
func TestLdflagsDefaults(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary")
	}
	bin := filepath.Join(t.TempDir(), "zfs-tierd")
	build := exec.Command("go", "build", "-o", bin, "-ldflags",
		"-X main.defaultConfig=/etc/zfs-tierd/config.yaml -X main.defaultStateDir=/var/lib/zfs-tierd", ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	out, err := exec.Command(bin, "--help").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"config file (default: /etc/zfs-tierd/config.yaml)",
		"state directory (default: /var/lib/zfs-tierd)"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("help lacks %q:\n%s", want, out)
		}
	}
	// A plain build keeps everything next to the binary.
	plain := filepath.Join(t.TempDir(), "zfs-tierd")
	if out, err := exec.Command("go", "build", "-o", plain, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	out, _ = exec.Command(plain, "--help").Output()
	for _, want := range []string{"config file (default: config.yaml next to the binary)", "(default: next to the binary)"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("plain help lacks %q:\n%s", want, out)
		}
	}
}
