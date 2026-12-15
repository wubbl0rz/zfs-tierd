//go:build integration

// Integration tests of the human output and the pool checks on throwaway
// pools: check (layout and dataset findings), setup (non-interactive and
// through a real pty), recover, dry-run and run-once. Every test creates
// its own pool tiertest-<name> from sparse image files in
// /var/tmp/tiertest-<name>/ and destroys it afterwards.
package test

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
	"golang.org/x/sys/unix"
)

const throwawayPrefix = "tiertest-"

// assertThrowaway stops the test unless pool is one of the throwaway
// pools this file may create and destroy (never the host's pools).
func assertThrowaway(t *testing.T, pool string) {
	t.Helper()
	if !strings.HasPrefix(pool, throwawayPrefix) || len(pool) == len(throwawayPrefix) ||
		strings.ContainsAny(pool, "/@# \t") {
		t.Fatalf("refusing to touch pool %q: not a %s* test pool", pool, throwawayPrefix)
	}
}

func destroyPool(t *testing.T, pool string) {
	t.Helper()
	assertThrowaway(t, pool)
	if exec.Command("zpool", "list", "-H", pool).Run() != nil {
		return
	}
	for i := 0; i < 10; i++ {
		if exec.Command("zpool", "destroy", "-f", pool).Run() == nil {
			return
		}
		time.Sleep(time.Second)
	}
	t.Errorf("cannot destroy pool %s", pool)
}

// vdevWords are the zpool vdev keywords; every other layout word is an
// image file.
var vdevWords = map[string]bool{"mirror": true, "raidz": true, "raidz1": true, "raidz2": true, "special": true}

// images creates the image files named in layout (sparse, 256 MiB) in
// dir and returns the layout with their full paths.
func images(t *testing.T, dir string, layout []string) []string {
	t.Helper()
	out := make([]string, len(layout))
	for i, w := range layout {
		if vdevWords[w] {
			out[i] = w
			continue
		}
		p := filepath.Join(dir, w)
		run(t, "truncate", "-s", "256M", p)
		out[i] = p
	}
	return out
}

// testPool creates the pool tiertest-<name> with the given ashift and
// vdev layout ("h1", "special", "mirror", "s1", "s2" ...), mounted below
// /var/tmp/tiertest-<name>/mnt. It is destroyed when the test ends, also
// on failure; a leftover from an aborted run is destroyed first.
func testPool(t *testing.T, name string, ashift int, layout ...string) string {
	t.Helper()
	pool := throwawayPrefix + name
	assertThrowaway(t, pool)
	dir := "/var/tmp/" + pool
	destroyPool(t, pool)
	os.RemoveAll(dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		destroyPool(t, pool)
		if strings.HasPrefix(dir, "/var/tmp/"+throwawayPrefix) {
			os.RemoveAll(dir)
		}
	})
	// -f: mismatched replication (file + mirror) is fine in a test pool.
	args := []string{"create", "-f", "-o", fmt.Sprintf("ashift=%d", ashift), "-m", dir + "/mnt", pool}
	run(t, "zpool", append(args, images(t, dir, layout)...)...)
	return pool
}

// addVdevs adds vdevs with their own ashift to a test pool (-f: other
// ashift or replication than the pool).
func addVdevs(t *testing.T, pool string, ashift int, layout ...string) {
	t.Helper()
	assertThrowaway(t, pool)
	args := []string{"add", "-f", "-o", fmt.Sprintf("ashift=%d", ashift), pool}
	run(t, "zpool", append(args, images(t, "/var/tmp/"+pool, layout)...)...)
}

// mkds creates a dataset in a test pool (recordsize 1M and
// special_small_blocks 1M unless overridden) and returns its name.
func mkds(t *testing.T, ds string, opts ...string) string {
	t.Helper()
	assertThrowaway(t, strings.SplitN(ds, "/", 2)[0])
	m := map[string]string{"recordsize": "1M", "special_small_blocks": "1M"}
	var args []string
	for _, o := range opts {
		k, v, _ := strings.Cut(o, "=")
		if _, ok := m[k]; ok {
			m[k] = v
			continue
		}
		args = append(args, "-o", o)
	}
	for _, k := range []string{"recordsize", "special_small_blocks"} {
		if m[k] != "" {
			args = append(args, "-o", k+"="+m[k])
		}
	}
	run(t, "zfs", append(append([]string{"create"}, args...), ds)...)
	return ds
}

// writeConfig writes a config with the given dataset entries (YAML list
// items below "datasets:") and returns its path. Entries without an
// ssd_value get 1M, the special_small_blocks of mkds.
func writeConfig(t *testing.T, entries ...string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.yaml")
	c := "schedule: \"02:00-06:00\"\nbatch:\n  max_bytes: 32MiB\n  max_seconds: 5\ndatasets:\n"
	for _, e := range entries {
		if !strings.Contains(e, "ssd_value") {
			e += "\n    ssd_value: 1M"
		}
		if !strings.Contains(e, "rules:") {
			e += "\n    rules:"
		}
		e = minAge0(e + "\n")
		e = strings.TrimSuffix(e, "\n")
		c += "  - " + e + "\n"
	}
	if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// humanResult is the outcome of a run in human mode.
type humanResult struct {
	code           int
	stdout, stderr string
}

func (h humanResult) String() string {
	return fmt.Sprintf("exit %d\n--- stdout\n%s--- stderr\n%s", h.code, h.stdout, h.stderr)
}

// humanEnv is the environment of the child: never journald, so
// --log-format auto picks the human output.
func humanEnv(extra ...string) []string {
	var env []string
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "JOURNAL_STREAM=") && !strings.HasPrefix(e, "NO_COLOR=") {
			env = append(env, e)
		}
	}
	return append(env, extra...)
}

// human runs zfs-tierd with the default log format, stdin /dev/null and
// stdout/stderr pipes (no terminal: tables without progress or colors).
func human(t *testing.T, args ...string) humanResult {
	t.Helper()
	return humanWith(t, nil, args...)
}

// humanWith is human with extra environment variables.
func humanWith(t *testing.T, env []string, args ...string) humanResult {
	t.Helper()
	var flags []string
	// --lock is only valid for the commands that take the lock; a --lock
	// in args comes later and wins.
	if slices.Contains(args, "run-once") || slices.Contains(args, "recover") {
		flags = []string{"--lock", filepath.Join(t.TempDir(), "lock")}
	}
	cmd := tierd(t, append(flags, args...)...)
	cmd.Env = humanEnv(env...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	r := humanResult{stdout: out.String(), stderr: errb.String()}
	if ee, ok := err.(*exec.ExitError); ok {
		r.code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return r
}

// tableRows returns the cells of the table whose header line starts
// with head: every line after the header up to the first empty line.
func tableRows(t *testing.T, out, head string) [][]string {
	t.Helper()
	lines := strings.Split(out, "\n")
	for i, l := range lines {
		if !strings.HasPrefix(l, head) {
			continue
		}
		var rows [][]string
		for _, r := range lines[i+1:] {
			if r == "" {
				break
			}
			rows = append(rows, strings.Fields(r))
		}
		return rows
	}
	t.Fatalf("no table %q in:\n%s", head, out)
	return nil
}

// expectRows compares table rows with want ("a b c" per row). A "*"
// cell matches anything, "%" a percentage, "dur" a compact duration.
func expectRows(t *testing.T, got [][]string, want ...string) {
	t.Helper()
	ok := len(got) == len(want)
	for i := 0; ok && i < len(want); i++ {
		w := strings.Fields(want[i])
		if len(w) != len(got[i]) {
			ok = false
			break
		}
		for j, c := range w {
			switch {
			case c == "*":
			case c == "%":
				ok = ok && regexp.MustCompile(`^\d+%$`).MatchString(got[i][j])
			case c == "dur":
				ok = ok && regexp.MustCompile(`^(\d+s|\d+m\d\ds|\d+h\d\dm)$`).MatchString(got[i][j])
			default:
				ok = ok && c == got[i][j]
			}
		}
	}
	if !ok {
		var g []string
		for _, r := range got {
			g = append(g, strings.Join(r, " "))
		}
		t.Errorf("table rows:\n  %s\nwant:\n  %s", strings.Join(g, "\n  "), strings.Join(want, "\n  "))
	}
}

// checkSections splits the human check output into the findings block
// (message and fix lines between the table and the summary) and the
// summary line.
func checkSections(t *testing.T, out string) (findings []string, summary string) {
	t.Helper()
	blocks := strings.Split(strings.TrimRight(out, "\n"), "\n\n")
	if len(blocks) < 3 {
		t.Fatalf("unexpected check output:\n%s", out)
	}
	summary = blocks[len(blocks)-1]
	// Without --full the summary is followed by the file scan hint.
	if s, ok := strings.CutSuffix(summary, "\nfiles not scanned (zfs-tierd check --full)"); ok {
		summary = s
	} else {
		t.Errorf("no file scan hint after the summary:\n%s", out)
	}
	if !strings.HasPrefix(blocks[1], "NAME ") {
		t.Fatalf("no table in check output:\n%s", out)
	}
	if len(blocks) == 4 {
		findings = strings.Split(blocks[2], "\n")
	} else if len(blocks) != 3 {
		t.Fatalf("unexpected check output:\n%s", out)
	}
	return findings, summary
}

// expectRecord requires a JSON record with msg (exact), level, scope and
// fix (empty: no fix).
func expectRecord(t *testing.T, r result, msg, level, scope, fix string) {
	t.Helper()
	rec := r.find(msg)
	if rec == nil {
		t.Errorf("no record %q in:\n%s", msg, r.raw)
		return
	}
	if rec.str("level") != level || rec.str("scope") != scope || rec.str("fix") != fix {
		t.Errorf("record %q: level %q scope %q fix %q, want %q %q %q",
			msg, rec.str("level"), rec.str("scope"), rec.str("fix"), level, scope, fix)
	}
}

// Vdev layout warnings and errors of check on real pools, in JSON and
// human mode.
func TestCheckLayout(t *testing.T) {
	t.Parallel()
	type finding struct{ level, msg, fix string }
	cases := []struct {
		name    string
		create  func(t *testing.T, pool string) string // returns the pool
		special string                                 // SPECIAL cell
		status  string
		want    func(pool, dir string) []finding
		summary string
		code    int
	}{
		{
			name: "mixash",
			create: func(t *testing.T, name string) string {
				p := testPool(t, name, 9, "h1")
				addVdevs(t, p, 12, "special", "mirror", "s1", "s2")
				return p
			},
			special: "mirror", status: "warning",
			want: func(pool, dir string) []finding {
				return []finding{
					{"WARN", "ashift differs between vdevs (data 9, special 12): no vdev can ever be removed from this pool", ""},
					{"WARN", "ashift 9 is below 12 (4K sectors) on " + dir + "/h1; slow on modern disks; only fixable by recreating the vdev", ""},
				}
			},
			summary: "2 warnings",
		},
		{
			name: "ash9",
			create: func(t *testing.T, name string) string {
				return testPool(t, name, 9, "h1", "special", "mirror", "s1", "s2")
			},
			special: "mirror", status: "warning",
			want: func(pool, dir string) []finding {
				return []finding{
					{"WARN", "ashift 9 is below 12 (4K sectors) on " + dir + "/h1, mirror-1; slow on modern disks; only fixable by recreating the vdev", ""},
				}
			},
			summary: "1 warning",
		},
		{
			name: "raidz",
			create: func(t *testing.T, name string) string {
				return testPool(t, name, 12, "raidz", "h1", "h2", "h3", "special", "mirror", "s1", "s2")
			},
			special: "mirror", status: "warning",
			want: func(pool, dir string) []finding {
				return []finding{{"WARN", "pool has a RAIDZ vdev: the special vdev can never be removed again", ""}}
			},
			summary: "1 warning",
		},
		{
			// raidz2 data survives two failed disks, a 2-way special
			// mirror one (special vdev advisor).
			name: "rz2mirror2",
			create: func(t *testing.T, name string) string {
				return testPool(t, name, 12, "raidz2", "h1", "h2", "h3", "h4", "special", "mirror", "s1", "s2")
			},
			special: "mirror", status: "warning",
			want: func(pool, dir string) []finding {
				return []finding{
					{"WARN", "pool has a RAIDZ vdev: the special vdev can never be removed again", ""},
					{"WARN", "the special vdev survives fewer failed disks than the data vdevs: it is the weakest part of the pool, " +
						"and losing it loses the whole pool",
						"zpool attach " + pool + " " + dir + "/s1 <new-ssd>   # one more SSD in the mirror per disk the data vdevs survive"},
				}
			},
			summary: "2 warnings",
		},
		{
			name: "rz2mirror3",
			create: func(t *testing.T, name string) string {
				return testPool(t, name, 12, "raidz2", "h1", "h2", "h3", "h4", "special", "mirror", "s1", "s2", "s3")
			},
			special: "mirror", status: "warning",
			want: func(pool, dir string) []finding {
				return []finding{{"WARN", "pool has a RAIDZ vdev: the special vdev can never be removed again", ""}}
			},
			summary: "1 warning",
		},
		{
			name: "single",
			create: func(t *testing.T, name string) string {
				return testPool(t, name, 12, "h1", "special", "s1")
			},
			special: "file", status: "error",
			want: func(pool, dir string) []finding {
				return []finding{{"ERROR", "special vdev " + dir + "/s1 (file) has NO redundancy: if it fails, the WHOLE POOL is lost",
					"zpool attach " + pool + " " + dir + "/s1 <new-ssd>"}}
			},
			summary: "1 error", code: 1,
		},
		{
			name: "nospecial",
			create: func(t *testing.T, name string) string {
				return testPool(t, name, 12, "h1")
			},
			special: "none", status: "error",
			want: func(pool, dir string) []finding {
				return []finding{{"ERROR", "pool has no special vdev; tiering needs one",
					"zpool add " + pool + " special mirror <ssd1> <ssd2>"}}
			},
			summary: "1 error", code: 1,
		},
		{
			name: "clean",
			create: func(t *testing.T, name string) string {
				return testPool(t, name, 12, "h1", "special", "mirror", "s1", "s2")
			},
			special: "mirror", status: "ok",
			want:    func(pool, dir string) []finding { return nil },
			summary: "everything ok",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pool := c.create(t, "lay-"+c.name)
			dir := "/var/tmp/" + pool
			ds := mkds(t, pool+"/ds")
			cfg := writeConfig(t, "name: "+ds)
			want := c.want(pool, dir)
			fill := "%"
			if c.special == "none" {
				fill = "-"
			}

			// JSON
			r := cli(t, nil, "--config", cfg, "check")
			if r.code != c.code {
				t.Errorf("json: exit %d, want %d\n%s", r.code, c.code, r.raw)
			}
			for _, f := range want {
				expectRecord(t, r, f.msg, f.level, pool, f.fix)
			}
			for _, rec := range r.logs {
				if (rec.str("level") == "WARN" || rec.str("level") == "ERROR") && rec.msg() != "check failed" &&
					!slices.ContainsFunc(want, func(f finding) bool { return f.msg == rec.msg() }) {
					t.Errorf("json: unexpected record %v", rec)
				}
			}
			if c.code == 0 {
				if p := r.must(t, "check passed"); p.num("warnings") != len(want) {
					t.Errorf("json: %v", p)
				}
			} else if f := r.must(t, "check failed"); f.num("errors") != 1 {
				t.Errorf("json: %v", f)
			}

			// Human
			h := human(t, "--config", cfg, "check")
			if h.code != c.code || h.stderr != "" {
				t.Errorf("human: exit %d (want %d) or stderr:\n%s", h.code, c.code, h)
			}
			if !strings.HasPrefix(h.stdout, "OpenZFS 2.") {
				t.Errorf("human: no version line:\n%s", h.stdout)
			}
			expectRows(t, tableRows(t, h.stdout, "NAME "),
				pool+" pool "+c.special+" "+fill+" - - "+c.status,
				ds+" dataset - - 1M 1 ok")
			findings, summary := checkSections(t, h.stdout)
			var wantLines []string
			for _, f := range want {
				wantLines = append(wantLines, pool+": "+f.msg)
				if f.fix != "" {
					wantLines = append(wantLines, "  "+f.fix)
				}
			}
			if !slices.Equal(findings, wantLines) {
				t.Errorf("human findings:\n%s\nwant:\n%s", strings.Join(findings, "\n"), strings.Join(wantLines, "\n"))
			}
			if summary != c.summary {
				t.Errorf("human summary %q, want %q", summary, c.summary)
			}
		})
	}
}

// Dataset findings of check on a real pool, in JSON and human mode.
func TestCheckDatasets(t *testing.T) {
	t.Parallel()
	pool := testPool(t, "dsets", 12, "h1", "special", "mirror", "s1", "s2")
	ok := mkds(t, pool+"/ok")
	ssb := mkds(t, pool+"/ssb", "special_small_blocks=128K")
	rs := mkds(t, pool+"/rs", "recordsize=128K")
	key := filepath.Join(t.TempDir(), "key")
	os.WriteFile(key, []byte(strings.Repeat("cd", 32)), 0o600)
	enc := mkds(t, pool+"/enc", "encryption=on", "keyformat=hex", "keylocation=file://"+key)
	run(t, "zfs", "unmount", enc)
	run(t, "zfs", "unload-key", enc)
	unm := mkds(t, pool+"/unm")
	run(t, "zfs", "unmount", unm)
	win := mkds(t, pool+"/win")
	off := mkds(t, pool+"/off")
	missing := pool + "/missing"
	cfg := writeConfig(t, "name: "+ok, "name: "+ssb, "name: "+rs, "name: "+enc, "name: "+unm,
		"name: "+win, "name: "+off+"\n    enabled: false", "name: "+missing)
	// The open window last, so a recover elsewhere has little time to
	// close it.
	run(t, "zfs", "set", "zfs-tierd:window=1048576,local", "special_small_blocks=0", win)

	type finding struct{ level, scope, msg, fix string }
	want := []finding{
		{"WARN", ssb, "special_small_blocks is 128K, config says 1M", "zfs set special_small_blocks=1M " + ssb},
		// A small recordsize is only a note, never a warning.
		{"INFO", rs, "recordsize is 128K: smaller records make the inventory slower (more blocks per file)", ""},
		{"WARN", enc, "locked (encryption key not loaded), the mover skips it", "zfs mount -l " + enc},
		// Encrypted filesystems never get -P: a note.
		{"INFO", enc, "encrypted, moved without -P: " + enc + ". zfs rewrite -P on an encrypted dataset breaks raw incremental sends " +
			"on this ZFS (the replica cannot be mounted, OpenZFS #19366, fixed in no release yet); without -P, replicas fed by " +
			"incremental zfs send receive the moved data again", ""},
		{"WARN", unm, "not mounted, the mover skips it", "zfs mount " + unm + "   # several unmounted after a refused `zpool export`: zfs mount -a && zfs share -a"},
		{"WARN", win, "tiering window is open (crash?), new writes go to the HDDs", "zfs-tierd recover"},
		{"ERROR", missing, "dataset does not exist", ""},
	}

	r := cli(t, nil, "--config", cfg, "check")
	if r.code != 1 {
		t.Errorf("json: exit %d\n%s", r.code, r.raw)
	}
	for _, f := range want {
		expectRecord(t, r, f.msg, f.level, f.scope, f.fix)
	}
	expectRecord(t, r, "dataset disabled in config", "INFO", off, "")
	if f := r.must(t, "check failed"); f.num("errors") != 1 || f.num("warnings") != 4 {
		t.Errorf("json: %v", f)
	}
	for _, rec := range r.logs {
		if rec.str("level") == "WARN" && !slices.ContainsFunc(want, func(f finding) bool { return f.msg == rec.msg() }) {
			t.Errorf("json: unexpected warning %v", rec)
		}
	}

	h := human(t, "--config", cfg, "check")
	if h.code != 1 || h.stderr != "" {
		t.Errorf("human: exit %d or stderr:\n%s", h.code, h)
	}
	expectRows(t, tableRows(t, h.stdout, "NAME "),
		pool+" pool mirror % - - ok",
		ok+" dataset - - 1M 1 ok",
		ssb+" dataset - - 128K 1 warning",
		rs+" dataset - - 1M 1 ok",
		enc+" dataset - - 1M 1 warning",
		unm+" dataset - - 1M 1 warning",
		win+" dataset - - 0 1 warning",
		off+" dataset - - 1M 1 disabled",
		missing+" dataset - - - - error")
	findings, summary := checkSections(t, h.stdout)
	var wantLines []string
	for _, f := range want {
		wantLines = append(wantLines, f.scope+": "+f.msg)
		if f.fix != "" {
			wantLines = append(wantLines, "  "+f.fix)
		}
	}
	if !slices.Equal(findings, wantLines) {
		t.Errorf("human findings:\n%s\nwant:\n%s", strings.Join(findings, "\n"), strings.Join(wantLines, "\n"))
	}
	if summary != "1 error, 4 warnings" {
		t.Errorf("human summary %q", summary)
	}
}

// configDatasets returns the dataset names of a written config.
func configDatasets(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		Datasets []struct{ Name string } `yaml:"datasets"`
	}
	if err := yaml.Unmarshal(b, &c); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	var names []string
	for _, d := range c.Datasets {
		names = append(names, d.Name)
	}
	return names
}

// inPool keeps the names in pool (setup looks at every pool with a
// special vdev, also the host's).
func inPool(names []string, pool string) []string {
	var out []string
	for _, n := range names {
		if strings.HasPrefix(n, pool+"/") {
			out = append(out, n)
		}
	}
	return out
}

// setupPool creates a pool with two ready datasets (one nested) and two
// that are not ready but can be set up (special_small_blocks unset, or
// below the recordsize of a child).
func setupPool(t *testing.T, name string) (pool string, ready, notReady []string) {
	pool = testPool(t, name, 12, "h1", "special", "mirror", "s1", "s2")
	a := mkds(t, pool+"/a")
	mkds(t, a+"/kid", "special_small_blocks=")                          // member of a's tree
	b := mkds(t, a+"/b")                                                // own special_small_blocks: own tree
	mkds(t, pool+"/small", "recordsize=128K", "special_small_blocks=0") // opted out: not listed
	nossb := mkds(t, pool+"/nossb", "special_small_blocks=")
	mkds(t, nossb+"/deep", "special_small_blocks=") // below an unset child: not listed
	big := mkds(t, pool+"/big")
	mkds(t, big+"/c", "special_small_blocks=", "recordsize=4M")
	return pool, []string{a, b}, []string{nossb, big}
}

// setup without a terminal takes the ready datasets and lists the others
// with reason and fix; an existing config stays; explicit datasets.
func TestSetupNonInteractive(t *testing.T) {
	pool, ready, notReady := setupPool(t, "setup")
	nossb, big := notReady[0], notReady[1]
	cfg := filepath.Join(t.TempDir(), "config.yaml")

	h := human(t, "--config", cfg, "setup", "--yes")
	if h.code != 0 {
		t.Fatalf("setup: %s", h)
	}
	if got := inPool(configDatasets(t, cfg), pool); !slices.Equal(got, ready) {
		t.Errorf("config datasets of %s: %v, want %v", pool, got, ready)
	}
	for _, re := range []string{
		`(?m)^\d+ datasets? not shown, not ready for tiering:$`,
		`(?m)^  ` + regexp.QuoteMeta(nossb) + ` +special_small_blocks not set\n +zfs set special_small_blocks=16M ` + regexp.QuoteMeta(nossb) + `$`,
		`(?m)^  ` + regexp.QuoteMeta(big) + ` +recordsize 4M of ` + regexp.QuoteMeta(big) + `/c is above special_small_blocks 1M\n +zfs set special_small_blocks=4M ` +
			regexp.QuoteMeta(big) + `   # and ssd_value: 4M in the config$`,
		`(?m)^taking the datasets ready for tiering:$`,
		`(?m)^  ` + regexp.QuoteMeta(ready[0]) + `\n      ` + regexp.QuoteMeta(ready[0]) + `/kid\n  ` + regexp.QuoteMeta(ready[1]) + `$`,
		`(?m)^wrote ` + regexp.QuoteMeta(cfg) + ` \(\d+ datasets?\)$`,
		`(?m)^next: zfs-tierd check, then zfs-tierd dry-run$`,
	} {
		if !regexp.MustCompile(re).MatchString(h.stdout) {
			t.Errorf("setup output does not match %s:\n%s", re, h.stdout)
		}
	}
	if strings.Contains(h.stdout, " "+pool+"\n") || strings.Contains(h.stdout, " "+pool+",") {
		t.Errorf("pool root offered:\n%s", h.stdout)
	}
	for _, n := range []string{pool + "/small", nossb + "/deep", ready[0] + "/kid  "} {
		if strings.Contains(h.stdout, n) {
			t.Errorf("%s listed:\n%s", n, h.stdout)
		}
	}
	text, _ := os.ReadFile(cfg)
	if !strings.Contains(string(text), "  # tree at setup time: 2 filesystems ("+ready[0]+", "+ready[0]+"/kid); "+
		"new inheriting children are included automatically\n  - name: "+ready[0]+"\n    enabled: true\n    ssd_value: 1M\n") {
		t.Errorf("config without tree comment or ssd_value:\n%s", text)
	}

	// Existing file without a terminal: unchanged, ZFS untouched.
	before, _ := os.ReadFile(cfg)
	h = human(t, "--config", cfg, "setup", "--yes")
	if h.code != 0 || !strings.Contains(h.stdout, cfg+" exists, left unchanged") {
		t.Errorf("setup on an existing config: %s", h)
	}
	if after, _ := os.ReadFile(cfg); !bytes.Equal(before, after) {
		t.Error("config changed without a terminal")
	}

	// Explicit datasets on a new path: exactly those, no scan output.
	cfg2 := filepath.Join(t.TempDir(), "config.yaml")
	h = human(t, "--config", cfg2, "setup", ready[0])
	if h.code != 0 || !strings.Contains(h.stdout, "wrote "+cfg2+" (1 dataset)\n") {
		t.Errorf("setup with dataset: %s", h)
	}
	if got := configDatasets(t, cfg2); !slices.Equal(got, []string{ready[0]}) {
		t.Errorf("config datasets: %v", got)
	}
	if strings.Contains(h.stdout, "not ready for tiering") {
		t.Errorf("explicit datasets: scan output shown:\n%s", h.stdout)
	}
	// A dataset that is not ready is refused (nothing written, ZFS
	// unchanged); a ready one is added to the existing config.
	before, _ = os.ReadFile(cfg2)
	h = human(t, "--config", cfg2, "setup", nossb, ready[1])
	if h.code != 1 || !strings.Contains(h.stderr, nossb+": not ready for tiering, not added") ||
		!strings.Contains(h.stderr, "zfs set special_small_blocks=16M "+nossb) {
		t.Errorf("setup with a dataset that is not ready: %s", h)
	}
	if after, _ := os.ReadFile(cfg2); !bytes.Equal(before, after) {
		t.Error("config changed although a dataset was refused")
	}
	if v, src := prop(t, nossb, "special_small_blocks"); v != "0" || src != "default" {
		t.Errorf("%s special_small_blocks %s (%s)", nossb, v, src)
	}
	h = human(t, "--config", cfg2, "setup", ready[1], ready[0])
	if h.code != 0 || !strings.Contains(h.stdout, ready[0]+": already configured\n") ||
		!strings.Contains(h.stdout, "updated "+cfg2+": added "+ready[1]+" (2 datasets)\n") {
		t.Errorf("setup adding a dataset: %s", h)
	}
	if after, _ := os.ReadFile(cfg2); !bytes.HasPrefix(after, before) {
		t.Errorf("existing part changed:\n%s", after)
	}
	if got := configDatasets(t, cfg2); !slices.Equal(got, []string{ready[0], ready[1]}) {
		t.Errorf("config datasets: %v", got)
	}

	// Log mode: the same as records.
	cfg3 := filepath.Join(t.TempDir(), "config.yaml")
	r := cli(t, nil, "--config", cfg3, "setup", "--yes")
	if r.code != 0 {
		t.Fatalf("setup (json): %s", r.raw)
	}
	var reasons []string
	for _, rec := range r.logs {
		if rec.msg() == "dataset not ready for tiering" && strings.HasPrefix(rec.str("dataset"), pool+"/") {
			reasons = append(reasons, rec.str("dataset")+": "+rec.str("reason")+" | "+rec.str("fix"))
		}
	}
	wantReasons := []string{
		big + ": recordsize 4M of " + big + "/c is above special_small_blocks 1M | zfs set special_small_blocks=4M " + big + "   # and ssd_value: 4M in the config",
		nossb + ": special_small_blocks not set | zfs set special_small_blocks=16M " + nossb,
	}
	if !slices.Equal(reasons, wantReasons) {
		t.Errorf("json reasons:\n%s\nwant:\n%s", strings.Join(reasons, "\n"), strings.Join(wantReasons, "\n"))
	}
	w := r.must(t, "config written")
	if got := inPool(strings.Split(w.str("datasets"), ","), pool); !slices.Equal(got, ready) || w.str("path") != cfg3 {
		t.Errorf("config written: %v", w)
	}
	if got := inPool(configDatasets(t, cfg3), pool); !slices.Equal(got, ready) {
		t.Errorf("json config datasets of %s: %v", pool, got)
	}
}

// pty is a pseudo terminal pair: the test drives master, the child
// gets slave as its controlling terminal.
type pty struct {
	master, slave *os.File
	mu            sync.Mutex
	out           bytes.Buffer // everything the child wrote
}

// openPty opens /dev/ptmx (posix_openpt), unlocks it and opens the slave
// with the given size.
func openPty(t *testing.T, rows, cols uint16) *pty {
	t.Helper()
	m, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("no pty: %v", err)
	}
	fd := int(m.Fd())
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		t.Fatalf("unlockpt: %v", err)
	}
	n, err := unix.IoctlGetUint32(fd, unix.TIOCGPTN)
	if err != nil {
		t.Fatalf("ptsname: %v", err)
	}
	s, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.IoctlSetWinsize(int(s.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: rows, Col: cols}); err != nil {
		t.Fatal(err)
	}
	p := &pty{master: m, slave: s}
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := m.Read(buf)
			p.mu.Lock()
			p.out.Write(buf[:n])
			p.mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() { s.Close(); m.Close() })
	return p
}

func (p *pty) text() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.out.String()
}

// waitFor waits until the output contains s.
func (p *pty) waitFor(t *testing.T, s string) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for !strings.Contains(p.text(), s) {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %q in:\n%q", s, p.text())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (p *pty) send(t *testing.T, keys ...string) {
	t.Helper()
	for _, k := range keys {
		if _, err := p.master.Write([]byte(k)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond) // one key per read
	}
}

func (p *pty) termios(t *testing.T) unix.Termios {
	t.Helper()
	tio, err := unix.IoctlGetTermios(int(p.slave.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}
	return *tio
}

var ansi = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)

// pickerItems returns the dataset names of the first complete picker
// drawing, in order.
func pickerItems(out string) []string {
	item := regexp.MustCompile(`^(?:> |  )\[[x ]\] (\S+)`)
	var names []string
	for _, l := range strings.Split(ansi.ReplaceAllString(strings.ReplaceAll(out, "\r", ""), ""), "\n") {
		m := item.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		if slices.Contains(names, m[1]) {
			break // next drawing
		}
		names = append(names, m[1])
	}
	return names
}

// startSetup runs setup on the pty as its controlling terminal.
func startSetup(t *testing.T, p *pty, cfg string) *exec.Cmd {
	t.Helper()
	cmd := tierd(t, "--config", cfg, "setup")
	cmd.Env = humanEnv("TERM=xterm", "NO_COLOR=1")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = p.slave, p.slave, p.slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	return cmd
}

func waitExit(t *testing.T, cmd *exec.Cmd) int {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		return 0
	case <-time.After(60 * time.Second):
		cmd.Process.Kill()
		t.Fatal("setup did not exit")
	}
	return -1
}

// expectTermRestored compares the terminal settings with those before.
func expectTermRestored(t *testing.T, p *pty, before unix.Termios) {
	t.Helper()
	after := p.termios(t)
	if after != before {
		t.Errorf("terminal settings not restored:\nbefore %+v\nafter  %+v", before, after)
	}
	if after.Lflag&unix.ECHO == 0 || after.Lflag&unix.ICANON == 0 {
		t.Errorf("echo/icanon off after setup: %#x", after.Lflag)
	}
	if !strings.Contains(p.text(), "\x1b[?25h") {
		t.Error("cursor not shown again")
	}
}

// pickKeys returns the keys that move the cursor from the first item to
// each of the named items (in item order) and toggle it.
func pickKeys(t *testing.T, items []string, names ...string) []string {
	t.Helper()
	idx := map[string]int{}
	for i, n := range items {
		idx[n] = i
	}
	want := slices.Clone(names)
	for _, n := range want {
		if _, ok := idx[n]; !ok {
			t.Fatalf("%s not offered: %v", n, items)
		}
	}
	slices.SortFunc(want, func(a, b string) int { return idx[a] - idx[b] })
	var keys []string
	pos := 0
	for _, n := range want {
		for ; pos < idx[n]; pos++ {
			keys = append(keys, "j")
		}
		keys = append(keys, " ")
	}
	return keys
}

// The setup picker through a real terminal: clear all, pick two with
// arrow keys/j and space, confirm. Datasets that can be set up are offered
// in their own section, not selected.
func TestSetupPicker(t *testing.T) {
	pool, ready, notReady := setupPool(t, "pick")
	extra := mkds(t, pool+"/c")
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	p := openPty(t, 100, 250)
	before := p.termios(t)
	cmd := startSetup(t, p, cfg)

	p.waitFor(t, "Select datasets to tier")
	p.waitFor(t, "q: quit)")
	p.waitFor(t, notReady[1]+"/c")
	time.Sleep(300 * time.Millisecond) // the whole drawing
	items := pickerItems(p.text())
	idx := map[string]int{}
	for i, n := range items {
		idx[n] = i
	}
	for _, n := range append(slices.Clone(ready), append(slices.Clone(notReady), extra)...) {
		if _, ok := idx[n]; !ok {
			t.Fatalf("%s not offered: %v", n, items)
		}
	}
	text := ansi.ReplaceAllString(strings.ReplaceAll(p.text(), "\r", ""), "")
	for _, n := range notReady {
		if !regexp.MustCompile(`(?m)^  \[ \] ` + regexp.QuoteMeta(n) + ` .* will set special_small_blocks=16M$`).MatchString(text) {
			t.Errorf("%s not offered to set up:\n%s", n, text)
		}
	}
	if i := strings.Index(text, "not ready, select to set up:"); i < 0 || i > strings.Index(text, notReady[0]) {
		t.Errorf("no section heading above %s:\n%s", notReady[0], text)
	}

	// a twice: select all, clear all. Then select ready[1] (arrow keys)
	// and extra (j), in item order.
	want := []string{ready[1], extra}
	slices.SortFunc(want, func(a, b string) int { return idx[a] - idx[b] })
	keys := []string{"a", "a"}
	pos := 0
	for i, n := range want {
		for ; pos < idx[n]; pos++ {
			if i == 0 {
				keys = append(keys, "\x1b[B")
			} else {
				keys = append(keys, "j")
			}
		}
		keys = append(keys, " ")
	}
	// Up and down again: no change.
	keys = append(keys, "\x1b[A", "\x1bOB", "\r")
	p.send(t, keys...)
	if code := waitExit(t, cmd); code != 0 {
		t.Fatalf("setup exit %d:\n%s", code, p.text())
	}
	p.waitFor(t, "next: zfs-tierd check, then zfs-tierd dry-run")
	if got := configDatasets(t, cfg); !slices.Equal(got, want) {
		t.Errorf("config datasets %v, want %v", got, want)
	}
	if !strings.Contains(p.text(), "wrote "+cfg+" (2 datasets)") {
		t.Errorf("no wrote line:\n%q", p.text())
	}
	if strings.Contains(p.text(), "Continue?") {
		t.Errorf("asked although nothing is set up:\n%q", p.text())
	}
	expectTermRestored(t, p, before)
}

// q aborts the picker: exit 1, no file, terminal restored.
func TestSetupPickerQuit(t *testing.T) {
	_, ready, _ := setupPool(t, "pickq")
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	p := openPty(t, 100, 250)
	before := p.termios(t)
	cmd := startSetup(t, p, cfg)
	p.waitFor(t, ready[1])
	p.send(t, " ", "q")
	if code := waitExit(t, cmd); code != 1 {
		t.Errorf("setup exit %d, want 1:\n%s", code, p.text())
	}
	p.waitFor(t, "aborted")
	if _, err := os.Stat(cfg); !os.IsNotExist(err) {
		t.Errorf("config written after q: %v", err)
	}
	expectTermRestored(t, p, before)
}

// An existing, heavily commented config: setup preselects the configured
// datasets (a missing one with a note), adds one and removes one; the
// file differs only in the datasets list.
func TestSetupEdit(t *testing.T) {
	pool, ready, _ := setupPool(t, "edit")
	gone := pool + "/gone"
	orig := `# hand-written config
# with comments everywhere

schedule: "01:00-05:00"     # short nights
batch:                      # tuned by hand
  max_bytes: 64MiB
  max_seconds: 3            # careful

datasets:
  # the main share
  - name: ` + ready[0] + `
    ssd_value: 1M           # set by hand
    rules:
      min_age: 7d           # a week on the SSD
      pinned: ["*.iso"]

  # destroyed last week
  - name: ` + gone + `
    enabled: false

rewrite_flags:
  physical: auto            # keep -P
`
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfg, []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}
	p := openPty(t, 100, 250)
	before := p.termios(t)
	cmd := startSetup(t, p, cfg)
	p.waitFor(t, "q: quit)")
	p.waitFor(t, gone)
	time.Sleep(300 * time.Millisecond) // the whole drawing
	text := ansi.ReplaceAllString(strings.ReplaceAll(p.text(), "\r", ""), "")
	for _, re := range []string{
		`(?m)^(?:> |  )\[x\] ` + regexp.QuoteMeta(ready[0]) + ` `,
		`(?m)^  \[ \] ` + regexp.QuoteMeta(ready[1]) + ` `,
		`(?m)^  \[x\] ` + regexp.QuoteMeta(gone) + ` .* missing$`,
	} {
		if !regexp.MustCompile(re).MatchString(text) {
			t.Errorf("picker does not match %s:\n%s", re, text)
		}
	}
	p.send(t, append(pickKeys(t, pickerItems(p.text()), ready[1], gone), "\r")...)
	if code := waitExit(t, cmd); code != 0 {
		t.Fatalf("setup exit %d:\n%s", code, p.text())
	}
	p.waitFor(t, "a running daemon reads the change after: systemctl reload zfs-tierd")
	if !strings.Contains(p.text(), "updated "+cfg+": added "+ready[1]+"; removed "+gone+" (2 datasets)") {
		t.Errorf("no updated line:\n%q", p.text())
	}
	got, _ := os.ReadFile(cfg)
	// Expected: gone's entry with its comment and the blank line after
	// it removed, the new entry appended to the list.
	head := orig[:strings.Index(orig, "  # destroyed last week")]
	tail := "\nrewrite_flags:\n  physical: auto            # keep -P\n"
	if !strings.HasPrefix(string(got), head+"  # tree at setup time: 1 filesystem ("+ready[1]+"); ") ||
		!strings.HasSuffix(string(got), tail) {
		t.Errorf("config not edited in place:\n%s", got)
	}
	added := strings.TrimSuffix(strings.TrimPrefix(string(got), head), tail)
	if strings.Count(added, "  - name: ") != 1 || !strings.Contains(added, "  - name: "+ready[1]+"\n    enabled: true\n    ssd_value: 1M\n") {
		t.Errorf("added entry:\n%s", added)
	}
	if got := configDatasets(t, cfg); !slices.Equal(got, []string{ready[0], ready[1]}) {
		t.Errorf("config datasets %v", got)
	}
	if fi, _ := os.Stat(cfg); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode())
	}
	expectTermRestored(t, p, before)
}

// A dataset that is not ready, selected in the picker: setup lists the
// command, the child joining the tree and a zvol below it, and asks.
// N changes nothing; y sets special_small_blocks=16M and writes it.
func TestSetupNotReady(t *testing.T) {
	pool := testPool(t, "setupnr", 12, "h1", "special", "mirror", "s1", "s2")
	nossb := mkds(t, pool+"/nossb", "special_small_blocks=")
	kid := mkds(t, nossb+"/kid", "special_small_blocks=")
	vol := nossb + "/vol"
	run(t, "zfs", "create", "-V", "16M", vol)

	for _, answer := range []string{"n", "y"} {
		cfg := filepath.Join(t.TempDir(), "config.yaml")
		p := openPty(t, 100, 250)
		before := p.termios(t)
		cmd := startSetup(t, p, cfg)
		p.waitFor(t, "q: quit)")
		p.waitFor(t, kid)
		time.Sleep(300 * time.Millisecond)
		items := pickerItems(p.text())
		// a twice clears the preselection (datasets of other pools; nossb
		// is not selected, so the first a selects all), then take nossb.
		keys := append([]string{"a", "a"}, pickKeys(t, items, nossb)...)
		p.send(t, append(keys, "\r")...)
		p.waitFor(t, "Continue? [y/N] ")
		text := ansi.ReplaceAllString(strings.ReplaceAll(p.text(), "\r", ""), "")
		plan := text[strings.Index(text, "setup will run:"):]
		// Safety: only nossb may be changed.
		if strings.Count(plan, "zfs set special_small_blocks=16M") != 1 {
			p.send(t, "n\n")
			waitExit(t, cmd)
			t.Fatalf("unexpected plan:\n%s", plan)
		}
		for _, w := range []string{
			"setup will run:\n  zfs set special_small_blocks=16M " + nossb + "\n",
			nossb + ": 1 child filesystem joins its tree (inheriting the new value, their new writes go to the SSD too):\n    " + kid + "\n",
			"WARNING: 1 zvol below " + nossb + " would inherit special_small_blocks=16M",
			"  to keep them on the HDDs, answer N and run first:\n    zfs set special_small_blocks=0 " + vol + "\n",
		} {
			if !strings.Contains(plan, w) {
				t.Errorf("%s: plan lacks %q:\n%s", answer, w, plan)
			}
		}
		p.send(t, answer+"\n")
		code := waitExit(t, cmd)
		v, src := prop(t, nossb, "special_small_blocks")
		if answer == "n" {
			if code != 1 || v != "0" || src != "default" {
				t.Errorf("n: exit %d, special_small_blocks %s (%s)", code, v, src)
			}
			p.waitFor(t, "aborted")
			if _, err := os.Stat(cfg); !os.IsNotExist(err) {
				t.Errorf("config written after n: %v", err)
			}
		} else {
			if code != 0 || v != "16777216" || src != "local" {
				t.Errorf("y: exit %d, special_small_blocks %s (%s)\n%s", code, v, src, p.text())
			}
			p.waitFor(t, "set special_small_blocks=16M on "+nossb)
			if got := inPool(configDatasets(t, cfg), pool); !slices.Equal(got, []string{nossb}) {
				t.Errorf("config datasets %v", got)
			}
			b, _ := os.ReadFile(cfg)
			if !strings.Contains(string(b), "  - name: "+nossb+"\n    enabled: true\n    ssd_value: 16M\n") {
				t.Errorf("config:\n%s", b)
			}
			// Nothing else changed in ZFS: the child and the zvol inherit.
			for _, ds := range []string{kid, vol} {
				if _, src := prop(t, ds, "special_small_blocks"); src != "inherited from "+nossb {
					t.Errorf("%s: special_small_blocks source %s", ds, src)
				}
			}
		}
		expectTermRestored(t, p, before)
	}
}

// recover in human mode: lock held, a closed window, nothing open.
func TestRecoverHuman(t *testing.T) {
	pool := testPool(t, "rec", 12, "h1", "special", "mirror", "s1", "s2")
	ds := mkds(t, pool+"/ds")
	lock := filepath.Join(t.TempDir(), "lock")
	// The config limits recover to the test pool.
	cfg := writeConfig(t, "name: "+ds)
	run(t, "zfs", "set", "zfs-tierd:window=1048576,local", "special_small_blocks=0", ds)

	holder := exec.Command("flock", "-o", lock, "sleep", "60")
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { holder.Process.Kill(); holder.Wait() })
	for i := 0; ; i++ { // wait until flock holds the lock
		if exec.Command("flock", "-n", lock, "true").Run() != nil {
			break
		}
		if i == 100 {
			t.Fatal("flock did not take the lock")
		}
		time.Sleep(50 * time.Millisecond)
	}
	h := human(t, "--config", cfg, "--lock", lock, "recover")
	if h.code != 0 || h.stdout != "mover is running, nothing to do\n" || h.stderr != "" {
		t.Errorf("recover with lock held: %s", h)
	}
	if v, _ := prop(t, ds, "special_small_blocks"); v != "0" {
		t.Fatal("recover touched a window while the lock was held")
	}
	holder.Process.Kill()
	holder.Wait()

	h = human(t, "--config", cfg, "--lock", lock, "recover")
	if h.code != 0 || h.stderr != "" {
		t.Errorf("recover: %s", h)
	}
	expectRows(t, tableRows(t, h.stdout, "DATASET "), ds+" special_small_blocks 1M local")
	if !strings.HasSuffix(h.stdout, "\n\n1 window closed\n") {
		t.Errorf("recover output:\n%s", h.stdout)
	}
	if v, src := prop(t, ds, "special_small_blocks"); v != "1048576" || src != "local" {
		t.Errorf("special_small_blocks after recover: %s %s", v, src)
	}

	h = human(t, "--config", cfg, "--lock", lock, "recover")
	if h.code != 0 || h.stdout != "no open windows\n" || h.stderr != "" {
		t.Errorf("recover without windows: %s", h)
	}
}

// dry-run and run-once in human mode: dataset table, summary, -v file
// table, exit codes.
func TestRunHuman(t *testing.T) {
	t.Parallel()
	pool := testPool(t, "run", 12, "h1", "special", "mirror", "s1", "s2")
	ds := mkds(t, pool+"/ds")
	off := mkds(t, pool+"/off")
	unm := mkds(t, pool+"/unm")
	run(t, "zfs", "unmount", unm)
	mp := "/var/tmp/" + pool + "/mnt/ds"
	writeRandom(t, mp+"/a.bin", 2*MiB)
	writeRandom(t, mp+"/sub/b.bin", 3*MiB)
	writeRandom(t, mp+"/x.tmp", MiB)
	run(t, "zpool", "sync", pool)
	cfg := writeConfig(t, "name: "+ds+"\n    rules:\n      pinned: [\"*.tmp\"]",
		"name: "+off+"\n    enabled: false", "name: "+unm)

	h := human(t, "--config", cfg, "dry-run")
	if h.code != 0 || h.stderr != "" {
		t.Errorf("dry-run: %s", h)
	}
	expectRows(t, tableRows(t, h.stdout, "DATASET "),
		ds+" 2 5.0 MiB - 1 1 ready",
		off+" - - - - - disabled",
		unm+" - - - - - unmounted")
	if !strings.HasSuffix(h.stdout, "\n\nwould move 2 files, 5.0 MiB\n") {
		t.Errorf("dry-run summary:\n%s", h.stdout)
	}

	h = human(t, "--config", cfg, "dry-run", "-v")
	if h.code != 0 {
		t.Errorf("dry-run -v: %s", h)
	}
	expectRows(t, tableRows(t, h.stdout, "ACTION "),
		"move a.bin 2.0 MiB 2.0 MiB -",
		"move sub/b.bin 3.0 MiB 3.0 MiB -",
		"skip x.tmp 1.0 MiB 1.0 MiB pinned")
	if !strings.HasPrefix(h.stdout, ds+"\nACTION ") {
		t.Errorf("dry-run -v: no dataset heading first:\n%s", h.stdout)
	}
	if !strings.HasSuffix(h.stdout, "\n\nwould move 2 files, 5.0 MiB\n") {
		t.Errorf("dry-run -v summary:\n%s", h.stdout)
	}

	// The correction run takes files changed up to ctimeTolerance before
	// a window as written during it: let x.tmp get older (tolerance
	// shortened to 1 s), so it is reported as skipped, not corrected.
	time.Sleep(1100 * time.Millisecond)
	h = humanWith(t, []string{shortCtimeTolerance}, "--config", cfg, "--now", "run-once")
	if h.code != 0 || h.stderr != "" {
		t.Errorf("run-once: %s", h)
	}
	expectRows(t, tableRows(t, h.stdout, "DATASET "),
		ds+" 2 5.0 MiB - 1 * dur 1 done",
		off+" - - - - - - - disabled",
		unm+" - - - - - - - unmounted")
	if !regexp.MustCompile(`\n\nmoved 2 files, 5\.0 MiB in (\d+s|\d+m\d\ds)\n$`).MatchString(h.stdout) {
		t.Errorf("run-once summary:\n%s", h.stdout)
	}
	if rows := tableRows(t, h.stdout, "DATASET "); len(rows) > 0 && len(rows[0]) > 6 && (rows[0][6] == "-" || rows[0][6] == "0") {
		t.Errorf("run-once: no windows counted: %v", rows[0])
	}
	expectPlaces(t, placementPool(t, pool, ds, mp), map[string]place{"a.bin": onHDD, "sub/b.bin": onHDD, "x.tmp": onSSD})

	// Second run: nothing left, -v lists the pinned file only.
	time.Sleep(1100 * time.Millisecond)
	h = human(t, "--config", cfg, "--now", "run-once", "-v")
	if h.code != 0 || h.stderr != "" {
		t.Errorf("run-once -v: %s", h)
	}
	expectRows(t, tableRows(t, h.stdout, "ACTION "), "skip x.tmp 1.0 MiB 1.0 MiB pinned")
	expectRows(t, tableRows(t, h.stdout, "DATASET "),
		ds+" - - - 1 - dur 1 done",
		off+" - - - - - - - disabled",
		unm+" - - - - - - - unmounted")
	if !strings.HasSuffix(h.stdout, "\n\nnothing to move\n") {
		t.Errorf("second run summary:\n%s", h.stdout)
	}

	// A dataset that cannot be planned: status failed, exit 1.
	bad := writeConfig(t, "name: "+pool+"/missing")
	h = human(t, "--config", bad, "dry-run")
	if h.code != 1 {
		t.Errorf("dry-run of a missing dataset: %s", h)
	}
	expectRows(t, tableRows(t, h.stdout, "DATASET "), pool+"/missing - - - - - failed")
}

// A config owned by another user, or a state
// directory anybody can write to, is refused by check and dry-run with
// the fix. No pool needed: nothing gets past loading the config.
func TestUnsafeConfigRefused(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfg, []byte("schedule: \"02:00-06:00\"\ndatasets:\n  - name: tiertest-none/data\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(cfg, 65534, 65534); err != nil { // nobody
		t.Fatal(err)
	}
	for _, cmd := range []string{"check", "dry-run"} {
		r := cli(t, nil, "--config", cfg, cmd)
		l := r.find("cannot load config")
		if r.code != 1 || l == nil || l.str("level") != "ERROR" ||
			l.str("err") != "config file "+cfg+" can be changed by other users than root: "+cfg+" is owned by uid 65534" ||
			l.str("fix") != "chown root:root "+cfg+" && chmod go-w "+cfg {
			t.Errorf("%s: exit %d\n%s", cmd, r.code, r.raw)
		}
	}
	if err := os.Chown(cfg, 0, 0); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(dir, "state")
	if err := os.Mkdir(state, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(state, 0o777); err != nil {
		t.Fatal(err)
	}
	r := cli(t, nil, "--config", cfg, "--state-dir", state, "dry-run")
	if l := r.find("cannot load config"); r.code != 1 || l == nil ||
		l.str("err") != "state directory "+state+" can be changed by other users than root: "+state+" is writable by others" {
		t.Errorf("state directory: exit %d\n%s", r.code, r.raw)
	}
}
