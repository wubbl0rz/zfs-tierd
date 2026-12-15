package main

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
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
		!strings.Contains(logs.String(), `msg="cannot load config" err="config file `+p+` can be changed by other users than root: `+p+` is writable by others"`) ||
		!strings.Contains(logs.String(), `fix="chown root:root `+p+` && chmod go-w `+p+`"`) ||
		!strings.Contains(logs.String(), `hint="`+UnsafeFlagHint+`"`) {
		t.Errorf("world-writable config:\n%s", logs.String())
	}
	os.Chmod(p, 0o644)
	os.Chmod(state, 0o777)
	if _, err := readConfig(p, state); err == nil ||
		err.Error() != "state directory "+state+" can be changed by other users than root: "+state+" is writable by others" {
		t.Errorf("world-writable state directory: %v", err)
	}
	os.Chmod(state, 0o755)

	os.Chmod(dir, 0o777)
	logs.Reset()
	checkBinary(log, p)
	if !strings.Contains(logs.String(), "level=WARN msg=\""+BinaryUnsafeMsg+"\" path="+dir+" problem=\"writable by others\"") {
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
