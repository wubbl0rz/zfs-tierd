package main

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/logx"
	"zfs-tierd/internal/ui"
)

// runSet runs config set with the human output.
func runSet(t *testing.T, path string, args ...string) (rc int, stdout, stderr string) {
	t.Helper()
	var o, e bytes.Buffer
	out := ui.New(&o, &e, false, false, false)
	log := slog.New(logx.NewPretty(&e, slog.LevelWarn, false))
	rc = cmdConfigSet(log, out, path, args)
	return rc, o.String(), e.String()
}

// setCases change the existing config; old is replaced by new, the rest
// of the file stays byte for byte.
func TestConfigSet(t *testing.T) {
	for _, tc := range []struct {
		args     []string
		old, new string
		said     string
	}{
		// A global option; the comment on its line stays.
		{[]string{"schedule", "22:00-04:00"}, `schedule: "01:00-05:00"   # short nights`, `schedule: 22:00-04:00   # short nights`,
			"schedule: 01:00-05:00 → 22:00-04:00"},
		{[]string{"batch.max_seconds", "10"}, "  max_seconds: 3\n", "  max_seconds: 10\n", "batch.max_seconds: 3 → 10"},
		// A dataset option.
		{[]string{"tiertest/media", "rules.min_age", "0"}, "      min_age: 7d          #", "      min_age: 0          #",
			"tiertest/media rules.min_age: 7d → 0"},
		// Absent: inserted at its place.
		{[]string{"tiertest/media", "enabled", "false"}, "  - name: tiertest/media\n", "  - name: tiertest/media\n    enabled: false\n",
			"tiertest/media enabled: true → false"},
		{[]string{"tiertest/gone", "rules.max_size", "4G"}, "  - name: tiertest/gone    # dataset destroyed since\n",
			"  - name: tiertest/gone    # dataset destroyed since\n    rules:\n      max_size: 4G\n", "tiertest/gone rules.max_size: 0 → 4G"},
		{[]string{"batch.max_bytes", "1G"}, "batch:\n", "batch:\n  max_bytes: 1G\n", "batch.max_bytes: 512M → 1G"},
		{[]string{"emergency.enabled", "false"}, "  max_seconds: 3\n", "  max_seconds: 3\nemergency:\n  enabled: false\n",
			"emergency.enabled: true → false"},
		// A list, set and emptied.
		{[]string{"tiertest/media", "rules.pinned", "*.iso", "cache/"}, "      min_age: 7d          # a week on the SSD\n",
			"      min_age: 7d          # a week on the SSD\n      pinned: [\"*.iso\", \"cache/\"]\n",
			`tiertest/media rules.pinned: (unset) → ["*.iso", "cache/"]`},
		{[]string{"tiertest/media", "rules.pinned"}, "      min_age: 7d          # a week on the SSD\n",
			"      min_age: 7d          # a week on the SSD\n      pinned: []\n", "tiertest/media rules.pinned: (unset) → []"},
	} {
		path := writeConfigFile(t, existing, 0o600)
		rc, stdout, stderr := runSet(t, path, tc.args...)
		b, _ := os.ReadFile(path)
		if !strings.Contains(existing, tc.old) {
			t.Fatalf("%v: %q not in the config", tc.args, tc.old)
		}
		if want := strings.Replace(existing, tc.old, tc.new, 1); rc != 0 || string(b) != want {
			t.Errorf("%v: rc %d %s\ngot\n%s\nwant\n%s", tc.args, rc, stderr, b, want)
		}
		if want := tc.said + "; apply: systemctl reload zfs-tierd\n"; stdout != want || strings.Contains(stderr, "error") {
			t.Errorf("%v: stdout %q, want %q; stderr %q", tc.args, stdout, want, stderr)
		}
		if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
			t.Errorf("%v: mode %v", tc.args, fi.Mode())
		}
	}
}

// A pinned list set and emptied again reads back as given.
func TestConfigSetPinnedRoundTrip(t *testing.T) {
	path := writeConfigFile(t, config.Template([]string{"tank/a"}), 0o644)
	if rc, _, stderr := runSet(t, path, "tank/a", "rules.pinned", "a b/", "*.iso"); rc != 0 {
		t.Fatal(stderr)
	}
	c, err := config.Load(path)
	if err != nil || strings.Join(c.Datasets[0].Rules.Pinned, "|") != "a b/|*.iso" {
		t.Fatalf("%v %q", err, c.Datasets[0].Rules.Pinned)
	}
	if rc, _, stderr := runSet(t, path, "tank/a", "rules.pinned"); rc != 0 {
		t.Fatal(stderr)
	}
	if c, err = config.Load(path); err != nil || len(c.Datasets[0].Rules.Pinned) != 0 {
		t.Fatalf("%v %q", err, c.Datasets[0].Rules.Pinned)
	}
	b, _ := os.ReadFile(path)
	if want := strings.Replace(config.Template([]string{"tank/a"}), `pinned: ["*.tmp", "*.part"]`, "pinned: []", 1); string(b) != want {
		t.Errorf("got\n%s", b)
	}
}

// Nothing is written when the value, the dataset or the config is
// wrong; the error names the key and its form, or the fix.
func TestConfigSetRefuses(t *testing.T) {
	for _, tc := range []struct {
		args []string
		rc   int
		msg  string
	}{
		{[]string{"batch.max_seconds", "5s"}, 1, `batch.max_seconds: invalid value "5s", expected whole seconds, at least 1: nothing written`},
		{[]string{"batch.max_seconds", "-1"}, 1, "batch.max_seconds: invalid value -1, expected whole seconds, at least 1: nothing written"},
		{[]string{"schedule", "02:00"}, 1, `schedule: invalid value "02:00", expected HH:MM-HH:MM (e.g. 02:00-06:00): nothing written`},
		// The value passes as text, the validation refuses it: no err with the same words.
		{[]string{"schedule", "1-5"}, 1, "error: schedule: invalid value 1-5, expected HH:MM-HH:MM (e.g. 02:00-06:00): nothing written\n"},
		{[]string{"emergency.stop_at", "95%"}, 1, "emergency.stop_at: invalid value 95%, expected a percentage below start_at"},
		{[]string{"rewrite_flags.physical", "maybe"}, 1, "rewrite_flags.physical: invalid value maybe, expected auto, on or off"},
		{[]string{"tiertest/media", "rules.pinned", "/abs"}, 1, `rules.pinned: invalid value ["/abs"], expected .gitignore patterns`},
		{[]string{"tiertest/media", "rules.max_size", "1"}, 0, ""}, // min_size 0
		{[]string{"batch.max_bytes", "512MiB"}, 1, "error: batch.max_bytes: 512MiB, write it as 512M: nothing written\n"},
		{[]string{"tiertest/media", "ssd_value", "lots"}, 1, `ssd_value: invalid value "lots", expected a size (e.g. 16M): nothing written`},
		{[]string{"tiertest/media", "rules.snapshot_shared", "keep"}, 1, "rules.snapshot_shared: invalid value keep, expected move or skip"},
		{[]string{"tiertest/nope", "enabled", "false"}, 1, "tiertest/nope: not in the config  path="},
		{[]string{"tiertest/nope", "enabled", "false"}, 1, "\n  zfs-tierd dataset add tiertest/nope\n"},
		{[]string{"frob", "1"}, 2, `unknown key "frob"`},
	} {
		path := writeConfigFile(t, existing, 0o600)
		rc, stdout, stderr := runSet(t, path, tc.args...)
		b, _ := os.ReadFile(path)
		if tc.rc == 0 {
			if rc != 0 {
				t.Errorf("%v: rc %d %s", tc.args, rc, stderr)
			}
			continue
		}
		if rc != tc.rc || string(b) != existing || !strings.Contains(stderr, tc.msg) || stdout != "" {
			t.Errorf("%v: rc %d, stdout %q\nstderr %s\nwant %q\n%s", tc.args, rc, stdout, stderr, tc.msg, b)
		}
	}
	missing := filepath.Join(t.TempDir(), "config.yaml")
	rc, _, stderr := runSet(t, missing, "tank/a", "enabled", "false")
	if _, err := os.Stat(missing); rc != 1 || err == nil || !strings.Contains(stderr, "error: no config yet: "+missing+"\n  zfs-tierd dataset add tank/a\n") {
		t.Errorf("missing config: rc %d\n%s", rc, stderr)
	}
	// An invalid config is named as such, not the value.
	path := writeConfigFile(t, "schedule: nope\n", 0o600)
	if rc, _, stderr := runSet(t, path, "batch.max_seconds", "4"); rc != 1 || !strings.Contains(stderr, "invalid config: nothing written") {
		t.Errorf("invalid config: rc %d\n%s", rc, stderr)
	}
}

// The same value again writes nothing.
func TestConfigSetUnchanged(t *testing.T) {
	path := writeConfigFile(t, existing, 0o600)
	before, _ := os.Stat(path)
	rc, stdout, _ := runSet(t, path, "batch.max_seconds", "3")
	after, _ := os.Stat(path)
	if rc != 0 || stdout != "batch.max_seconds = 3 already, nothing written\n" || !os.SameFile(before, after) {
		t.Errorf("rc %d %q", rc, stdout)
	}
}

// The file keeps its group (the owner needs root to test).
func TestConfigSetKeepsOwner(t *testing.T) {
	groups, _ := os.Getgroups()
	gid := -1
	for _, g := range groups {
		if g != os.Getgid() {
			gid = g
		}
	}
	if gid < 0 {
		t.Skip("no second group to give the config")
	}
	path := writeConfigFile(t, existing, 0o600)
	if err := os.Chown(path, -1, gid); err != nil {
		t.Skip(err)
	}
	if rc, _, stderr := runSet(t, path, "batch.max_seconds", "4"); rc != 0 {
		t.Fatal(stderr)
	}
	fi, _ := os.Stat(path)
	if g := fi.Sys().(*syscall.Stat_t).Gid; int(g) != gid {
		t.Errorf("gid %d, want %d", g, gid)
	}
}

// The guide names every key.
func TestConfigSetGuideKeys(t *testing.T) {
	b, err := os.ReadFile("../../guide/config.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range config.Keys {
		if !strings.Contains(string(b), "`"+k.Name+"`") {
			t.Errorf("guide/config.md lacks `%s`", k.Name)
		}
	}
}

func TestKeyList(t *testing.T) {
	got := keyList("Global keys:", []string{"schedule", "batch.a", "batch.b", "x.c", "y"})
	if want := "Global keys: schedule, batch.{a,b}, x.c, y"; got != want {
		t.Errorf("%q", got)
	}
}

// Without the human output, config written carries the old value.
func TestConfigSetLogsOld(t *testing.T) {
	path := writeConfigFile(t, existing, 0o600)
	var e bytes.Buffer
	log := slog.New(slog.NewTextHandler(&e, nil))
	if rc := cmdConfigSet(log, nil, path, []string{"tiertest/media", "rules.min_age", "0"}); rc != 0 ||
		!strings.Contains(e.String(), `msg="config written" key=rules.min_age value=0 old=7d dataset=tiertest/media`) {
		t.Errorf("rc %d\n%s", rc, e.String())
	}
}
