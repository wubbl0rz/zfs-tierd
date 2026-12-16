package main

import (
	"bytes"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"zfs-tierd/internal/logx"
)

// runGet runs config get; stdout is the value.
func runGet(t *testing.T, path string, args ...string) (rc int, stdout, stderr string) {
	t.Helper()
	var o, e bytes.Buffer
	log := slog.New(logx.NewPretty(&e, slog.LevelWarn, false))
	rc = cmdConfigGet(log, &o, path, args)
	return rc, o.String(), e.String()
}

// config get prints the bare value in effect, defaults included, a
// list one item per line and nothing for an unset option.
func TestConfigGet(t *testing.T) {
	path := writeConfigFile(t, existing+`hooks:
  after: /usr/local/sbin/after
`, 0o600)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"schedule"}, "01:00-05:00\n"},
		{[]string{"batch.max_seconds"}, "3\n"},
		{[]string{"batch.max_bytes"}, "512MiB\n"},
		{[]string{"emergency.enabled"}, "true\n"},
		{[]string{"hooks.after"}, "/usr/local/sbin/after\n"},
		{[]string{"hooks.before"}, ""},
		{[]string{"tiertest/media", "rules.min_age"}, "7d\n"},
		{[]string{"tiertest/gone", "rules.min_age"}, "24h\n"},
		{[]string{"tiertest/gone", "rules.max_size"}, "0\n"},
		{[]string{"tiertest/media", "ssd_value"}, "16MiB\n"},
		{[]string{"tiertest/gone", "rules.pinned"}, ""},
	} {
		if rc, stdout, stderr := runGet(t, path, tc.args...); rc != 0 || stdout != tc.want || strings.Contains(stderr, "error") {
			t.Errorf("%v: rc %d stdout %q, want %q; stderr %q", tc.args, rc, stdout, tc.want, stderr)
		}
	}
	// A list, one item per line, after config set wrote it.
	if rc, _, stderr := runSet(t, path, "tiertest/media", "rules.pinned", "*.iso", "a b/"); rc != 0 {
		t.Fatal(stderr)
	}
	if rc, stdout, _ := runGet(t, path, "tiertest/media", "rules.pinned"); rc != 0 || stdout != "*.iso\na b/\n" {
		t.Errorf("pinned: rc %d %q", rc, stdout)
	}
	// get prints what set shows as the new value.
	rc, said, _ := runSet(t, path, "tiertest/media", "rules.max_size", "4G")
	if _, stdout, _ := runGet(t, path, "tiertest/media", "rules.max_size"); rc != 0 || !strings.Contains(said, "→ "+strings.TrimSuffix(stdout, "\n")+";") {
		t.Errorf("set said %q, get printed %q", said, stdout)
	}
}

func TestConfigGetRefuses(t *testing.T) {
	path := writeConfigFile(t, existing, 0o600)
	for _, tc := range []struct {
		args []string
		rc   int
		msg  string
	}{
		{[]string{"tiertest/nope", "enabled"}, 1, "tiertest/nope: not in the config  path=" + path + "\n  zfs-tierd dataset add tiertest/nope\n"},
		{[]string{"frob"}, 2, `unknown key "frob"`},
	} {
		if rc, stdout, stderr := runGet(t, path, tc.args...); rc != tc.rc || stdout != "" || !strings.Contains(stderr, tc.msg) {
			t.Errorf("%v: rc %d stdout %q\nstderr %s\nwant %q", tc.args, rc, stdout, stderr, tc.msg)
		}
	}
	missing := filepath.Join(t.TempDir(), "config.yaml")
	if rc, _, stderr := runGet(t, missing, "schedule"); rc != 1 || !strings.Contains(stderr, "no config yet") {
		t.Errorf("missing config: rc %d\n%s", rc, stderr)
	}
	bad := writeConfigFile(t, "schedule: nope\n", 0o600)
	if rc, _, stderr := runGet(t, bad, "schedule"); rc != 1 || !strings.Contains(stderr, "invalid config") {
		t.Errorf("invalid config: rc %d\n%s", rc, stderr)
	}
}
