package main

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"zfs-tierd/internal/logx"
)

// TestMain lets the user running the unit tests own their scratch
// configs and state directories (checkPaths); umask 022 keeps them from
// being group-writable (a user's umask is often 002).
func TestMain(m *testing.M) {
	ownerUID = uint32(os.Getuid())
	syscall.Umask(0o022)
	// The tests run without root's capabilities.
	capsAccess = func() error { return nil }
	fownerAccess = func() bool { return true }
	os.Exit(m.Run())
}

// A config file or state directory others can change
// is refused like a broken config, with the fix in the log; the binary
// only gets a warning.
func TestUnsafePaths(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(p, []byte("schedule: \"02:00-06:00\"\ndatasets:\n  - name: tank/data\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(dir, "state")
	if err := os.Mkdir(state, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := readConfig(p, state); err != nil {
		t.Fatalf("safe: %v", err)
	}
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))

	os.Chmod(p, 0o666)
	if _, ok := loadConfig(log, p, state); ok ||
		!strings.Contains(logs.String(), `msg="config file `+p+` is writable by others" fix="`+UnsafeFlagHint+`"`) ||
		strings.Contains(logs.String(), "chown") {
		t.Errorf("world-writable config:\n%s", logs.String())
	}
	os.Chmod(p, 0o644)
	os.Chmod(state, 0o777)
	if _, err := readConfig(p, state); err == nil ||
		err.Error() != "state directory "+state+" is writable by others" {
		t.Errorf("world-writable state directory: %v", err)
	}
	os.Chmod(state, 0o755)

	os.Chmod(dir, 0o777)
	logs.Reset()
	checkBinary(log, p)
	if !strings.Contains(logs.String(), "level=WARN msg=\""+BinaryUnsafeMsg+"\" err=\"directory "+dir+" of the binary is writable by others\"") {
		t.Errorf("binary:\n%s", logs.String())
	}
}

// --allow-unsafe-paths: an unsafe config
// or state directory is used with a warning instead of refused.
func TestAllowUnsafePaths(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(p, []byte("schedule: \"02:00-06:00\"\ndatasets:\n  - name: tank/data\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	os.Chmod(p, 0o666)
	state := filepath.Join(dir, "state")
	if err := os.Mkdir(state, 0o777); err != nil {
		t.Fatal(err)
	}
	os.Chmod(state, 0o777)
	var logs bytes.Buffer
	defer func() { allowUnsafePaths, unsafeLog = false, nil }()
	allowUnsafePaths, unsafeLog = true, slog.New(slog.NewTextHandler(&logs, nil))
	if _, err := readConfig(p, state); err != nil {
		t.Fatalf("refused with --allow-unsafe-paths: %v", err)
	}
	if n := strings.Count(logs.String(), "level=WARN msg=\""+UnsafeAllowedMsg+"\""); n != 2 {
		t.Errorf("want 2 warnings (config, state dir), got %d:\n%s", n, logs.String())
	}
	allowUnsafePaths = false
	if _, err := readConfig(p, state); err == nil {
		t.Error("unsafe config accepted without the flag")
	}
}

// A config that cannot be parsed: the parser's message with the path,
// config edit as the fix, with or without a terminal.
func TestInvalidConfigFix(t *testing.T) {
	path := writeConfigFile(t, "datasets:\n  - name: tank/a\n  x: y: z\n", 0o600)
	cfg, ok := loadConfig(slog.New(slog.DiscardHandler), path, t.TempDir())
	if ok || cfg != nil {
		t.Fatal("invalid config loaded")
	}
	var b bytes.Buffer
	loadConfig(slog.New(logx.NewPretty(&b, slog.LevelWarn, false)), path, t.TempDir())
	if got := b.String(); !strings.HasPrefix(got, "error: "+path+": yaml: line ") ||
		!strings.HasSuffix(got, "\n  zfs-tierd config edit\n") || strings.Count(got, "\n") != 2 {
		t.Errorf("got\n%s", got)
	}
}

// A size not in ZFS form names its key, the ZFS form and config edit.
func TestSizeConfigError(t *testing.T) {
	path := writeConfigFile(t, "schedule: \"02:00-06:00\"\nbatch:\n  max_bytes: 512MiB\ndatasets: []\n", 0o600)
	var b bytes.Buffer
	loadConfig(slog.New(logx.NewPretty(&b, slog.LevelWarn, false)), path, t.TempDir())
	// HasSuffix: the first load in a test binary may warn about the binary.
	if got, want := b.String(), "error: "+path+": line 3: batch.max_bytes: 512MiB, write it as 512M\n  zfs-tierd config edit\n"; !strings.HasSuffix(got, "\n"+want) && got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

// A config the daemon cannot load names its fix (config edit, dataset,
// --allow-unsafe-paths); a cause without a command has none: the
// daemon loads the file again once it changes.
func TestDaemonLoadFix(t *testing.T) {
	state := t.TempDir()
	dir := t.TempDir()
	write := func(name, text string, perm os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(text), perm); err != nil {
			t.Fatal(err)
		}
		os.Chmod(p, perm)
		return p
	}
	base := "schedule: \"02:00-06:00\"\ndatasets:\n  - name: tank/a\n"
	for _, tc := range []struct{ name, path, fix string }{
		{"invalid YAML", write("yaml.yaml", "datasets:\n  - name: tank/a\n  x: y: z\n", 0o600), InvalidConfigFix},
		{"invalid value", write("value.yaml", "schedule: \"25:00-06:00\"\n", 0o600), InvalidConfigFix},
		{"unknown key", write("key.yaml", base+"bogus: 1\n", 0o600), InvalidConfigFix},
		{"size form", write("size.yaml", base+"batch:\n  max_bytes: 512MiB\n", 0o600), InvalidConfigFix},
		{"unsafe", write("unsafe.yaml", base, 0o666), UnsafeFlagHint},
		{"missing", filepath.Join(dir, "missing.yaml"), NoConfigFix},
		{"directory", t.TempDir(), ""},
	} {
		_, err := readConfig(tc.path, state)
		if err == nil {
			t.Errorf("%s: loaded", tc.name)
			continue
		}
		if f := configFix(err); f != tc.fix {
			t.Errorf("%s: fix %q, want %q (%v)", tc.name, f, tc.fix, err)
		}
	}
}
