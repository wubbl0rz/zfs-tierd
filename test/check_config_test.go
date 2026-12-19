//go:build integration

// Integration tests of the human output and the pool checks on throwaway
// pools: check (layout and dataset findings), config (without a terminal
// and through a real pty), recover, dry run and run-once. Every test creates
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
	c := "schedule: \"02:00-06:00\"\nbatch:\n  max_bytes: 32M\n  max_seconds: 5\ndatasets:\n"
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
	// A lock of its own for the commands that take the lock; a --lock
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
			// A fill cell "101M of 2.91G (3%)" is one cell.
			r = fillCell.ReplaceAllString(r, "$1\x00of\x00$2\x00$3")
			cells := strings.Fields(r)
			for j, c := range cells {
				cells[j] = strings.ReplaceAll(c, "\x00", " ")
			}
			rows = append(rows, cells)
		}
		return rows
	}
	t.Fatalf("no table %q in:\n%s", head, out)
	return nil
}

// fillCell matches a fill cell, "101M of 2.91G (3%)".
var fillCell = regexp.MustCompile(`(\S+) of (\S+) (\(\d+%\))`)

// expectRows compares table rows with want ("a b c" per row). A "*"
// cell matches anything, "%" a percentage or a fill cell, "dur" a
// compact duration.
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
				ok = ok && regexp.MustCompile(`^(\d+%|\S+ of \S+ \(\d+%\))$`).MatchString(got[i][j])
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
	if s, ok := strings.CutSuffix(summary, "\nfiles not scanned\n  zfs-tierd check --full"); ok {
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
					{"WARN", "ashift differs (data 9, special 12): no vdev can be removed", ""},
					{"WARN", "ashift 9 on " + dir + "/h1: slow on 4K disks", ""},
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
					{"WARN", "ashift 9 on " + dir + "/h1, mirror-1: slow on 4K disks", ""},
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
					{"WARN", "special vdev survives fewer disk failures than the data vdevs",
						"zpool attach " + pool + " " + dir + "/s1 NEW_SSD"},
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
				return []finding{{"ERROR", "special vdev " + dir + "/s1 (file) has no redundancy: if it fails, the WHOLE POOL is lost",
					"zpool attach " + pool + " " + dir + "/s1 NEW_SSD"}}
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
				return []finding{{"ERROR", "no special vdev: tiering needs one",
					"zpool add " + pool + " special mirror SSD1 SSD2"}}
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
		{"INFO", rs, "recordsize 128K: slower inventory", ""},
		{"WARN", enc, "locked, skipped", "zfs mount -l " + enc},
		// Encrypted filesystems never get -P: a note.
		{"INFO", enc, "encrypted, moved without -P: " + enc, ""},
		{"WARN", unm, "not mounted, skipped", "zfs mount " + unm},
		{"WARN", win, "window open: new writes go to the HDDs", "zfs-tierd recover"},
		{"ERROR", missing, "dataset does not exist", ""},
	}

	r := cli(t, nil, "--config", cfg, "check")
	if r.code != 1 {
		t.Errorf("json: exit %d\n%s", r.code, r.raw)
	}
	for _, f := range want {
		expectRecord(t, r, f.msg, f.level, f.scope, f.fix)
	}
	expectRecord(t, r, "disabled in the config", "INFO", off, "")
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

// inPool keeps the names in pool (config looks at every pool with a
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

// configPool creates a pool with two ready datasets (one nested) and two
// that are not ready but can be set up (special_small_blocks unset, or
// below the recordsize of a child).
func configPool(t *testing.T, name string) (pool string, ready, notReady []string) {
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

// addable returns the lines of the CAN BE ADDED list of an overview that
// name a dataset of pool, without the indentation.
func addable(out, pool string) []string {
	_, list, _ := strings.Cut(out, "\nCAN BE ADDED\n")
	list, _, _ = strings.Cut(list, "\n\n")
	var lines []string
	name := false
	for _, l := range strings.Split(list, "\n") {
		t := strings.TrimSpace(l)
		if strings.HasPrefix(l, "  "+pool+"/") {
			lines, name = append(lines, t), true
		} else if name && strings.HasPrefix(l, "    ") {
			lines = append(lines, t) // fix line of the dataset above
		} else {
			name = false
		}
	}
	return lines
}

// Parallel config writers: six dataset add and three config set at once
// all apply, none is lost.
func TestConfigParallelWriters(t *testing.T) {
	t.Parallel()
	pool := itPool(t)
	var names []string
	for i := range 6 {
		ds := fmt.Sprintf("%s/par%d", pool, i)
		run(t, "zfs", "create", "-o", "special_small_blocks=1M", ds)
		names = append(names, ds)
	}
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	if h := human(t, "--config", cfg, "dataset", "add", names[0]); h.code != 0 {
		t.Fatalf("dataset add: %s", h)
	}
	keys := []string{"batch.max_seconds", "hooks.timeout", "schedule"}
	values := []string{"6", "7m", "01:00-05:00"}
	var wg sync.WaitGroup
	res := make([]humanResult, len(names)+len(keys))
	for i, n := range names[1:] {
		wg.Go(func() { res[i] = human(t, "--config", cfg, "dataset", "add", n) })
	}
	for i, k := range keys {
		wg.Go(func() { res[len(names)+i] = human(t, "--config", cfg, "config", "set", k, values[i]) })
	}
	wg.Wait()
	for _, h := range res {
		if h.code != 0 {
			t.Errorf("parallel writer: %s", h)
		}
	}
	for i, k := range keys {
		if h := human(t, "--config", cfg, "config", "get", k); h.code != 0 || strings.TrimSpace(h.stdout) != values[i] {
			t.Errorf("%s: %s, want %s", k, h, values[i])
		}
	}
	text, _ := os.ReadFile(cfg)
	for _, n := range names {
		if !strings.Contains(string(text), "  - name: "+n+"\n") {
			t.Errorf("%s lost:\n%s", n, text)
		}
	}
}

// The config commands without a terminal: the overview without and with
// a config, add (ready ones, refused without --yes), remove, the log
// records.
func TestConfigCommands(t *testing.T) {
	pool, ready, notReady := configPool(t, "config")
	nossb, big := notReady[0], notReady[1]
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	spaces := regexp.MustCompile(` {2,}`)
	norm := func(ls []string) []string {
		for i, l := range ls {
			ls[i] = spaces.ReplaceAllString(l, " | ")
		}
		return ls
	}

	h := human(t, "--config", cfg, "dataset")
	if h.code != 0 || !strings.HasPrefix(h.stdout, "no config yet: "+cfg+"\n  zfs-tierd dataset add DATASET\n") {
		t.Fatalf("dataset without a config: %s", h)
	}
	wantAddable := []string{
		ready[0] + " | ready, 2 filesystems",
		ready[1] + " | ready",
		big + " | ready, sets special_small_blocks",
		nossb + " | ready, sets special_small_blocks",
	}
	if got := norm(addable(h.stdout, pool)); !slices.Equal(got, wantAddable) {
		t.Errorf("CAN BE ADDED:\n%s\nwant:\n%s\n%s", strings.Join(got, "\n"), strings.Join(wantAddable, "\n"), h.stdout)
	}
	if _, err := os.Stat(cfg); err == nil {
		t.Fatal("the overview wrote a config")
	}

	// A new config with one dataset.
	h = human(t, "--config", cfg, "dataset", "add", ready[0])
	if h.code != 0 || !strings.HasPrefix(h.stdout, "wrote "+cfg+" (1 dataset)\n") {
		t.Fatalf("dataset add: %s", h)
	}
	text, _ := os.ReadFile(cfg)
	if !strings.Contains(string(text), "  # tree when added: 2 filesystems ("+ready[0]+", "+ready[0]+"/kid); "+
		"new inheriting children join\n  - name: "+ready[0]+"\n    enabled: true\n    ssd_value: 1M\n") {
		t.Errorf("config without tree comment or ssd_value:\n%s", text)
	}

	// A dataset that needs special_small_blocks: without a terminal and
	// without --yes nothing is written and ZFS stays.
	h = human(t, "--config", cfg, "dataset", "add", nossb, ready[1])
	if h.code != 2 || !strings.Contains(h.stderr, nossb+" needs special_small_blocks=16M, no terminal to ask\n  zfs-tierd dataset add --yes "+nossb+" "+ready[1]+"\n") {
		t.Errorf("dataset add without --yes: %s", h)
	}
	if after, _ := os.ReadFile(cfg); !bytes.Equal(after, text) {
		t.Error("config changed without --yes")
	}
	if v, src := prop(t, nossb, "special_small_blocks"); v != "0" || src != "default" {
		t.Errorf("%s special_small_blocks %s (%s)", nossb, v, src)
	}

	// A dataset that is not a tree root is refused with the reason.
	h = human(t, "--config", cfg, "dataset", "add", ready[0]+"/kid", ready[1], pool+"/", pool+"/nope")
	for _, w := range []string{
		ready[0] + "/kid: part of the tree of " + ready[0] + ": already tiered\n",
		pool + ": pool root without special_small_blocks: add a dataset below it\n",
		pool + "/nope: no such dataset\n",
	} {
		if h.code != 1 || !strings.Contains(h.stderr, w) {
			t.Errorf("dataset add of a member, the pool root, a missing dataset: lacks %q: %s", w, h)
		}
	}
	if after, _ := os.ReadFile(cfg); !bytes.Equal(after, text) {
		t.Error("config changed although a dataset was refused")
	}

	// By its mountpoint, with a trailing "/".
	mp, _ := prop(t, ready[1], "mountpoint")
	h = human(t, "--config", cfg, "dataset", "add", mp, ready[0]+"/")
	if h.code != 0 || !strings.Contains(h.stdout, ready[0]+": already configured\n") ||
		!strings.Contains(h.stdout, "added "+ready[1]+" to "+cfg+" (2 datasets)\n") {
		t.Errorf("dataset add to the config: %s", h)
	}
	if after, _ := os.ReadFile(cfg); !bytes.HasPrefix(after, text) {
		t.Errorf("existing part changed:\n%s", after)
	}

	// The config overview: the global options, no datasets.
	h = human(t, "--config", cfg, "config")
	if h.code != 0 || !strings.HasPrefix(h.stdout, "config: "+cfg+"\n  schedule       02:00-06:00\n"+
		"  batch          512M / 5s, open 50%\n  emergency      yes, 90% → 75%, min_age 1h, cooldown 2h\n") ||
		!strings.HasSuffix(h.stdout, "\n  datasets       2: "+ready[0]+", "+ready[1]+"\n") ||
		strings.Contains(h.stdout, "DATASET") {
		t.Fatalf("config: %s", h)
	}

	// The dataset overview: the datasets, what is left to add.
	h = human(t, "--config", cfg, "dataset")
	if h.code != 0 || !strings.HasPrefix(h.stdout, "DATASET ") ||
		!strings.HasSuffix(h.stdout, "\nchange: zfs-tierd dataset add|remove DATASET\n") {
		t.Fatalf("dataset: %s", h)
	}
	expectRows(t, tableRows(t, h.stdout, "DATASET"),
		ready[0]+" yes 1M 24h any *.tmp *.part move move 2 filesystems",
		ready[1]+" yes 1M 24h any *.tmp *.part move move 1 filesystem")
	if got := norm(addable(h.stdout, pool)); !slices.Equal(got, wantAddable[2:]) {
		t.Errorf("CAN BE ADDED:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(wantAddable[2:], "\n"))
	}

	// Log mode: the same as records.
	r := cli(t, nil, "--config", cfg, "dataset")
	if r.code != 0 {
		t.Fatalf("dataset (json): %s", r.raw)
	}
	var got []string
	for _, rec := range r.logs {
		switch {
		case !strings.HasPrefix(rec.str("dataset"), pool+"/"):
		case rec.msg() == "configured dataset":
			got = append(got, "configured "+rec.str("dataset")+" "+rec.str("ssd_value"))
		case rec.msg() == "dataset not ready for tiering":
			got = append(got, "not ready "+rec.str("dataset")+": "+rec.str("reason")+" | "+rec.str("fix"))
		}
	}
	want := []string{
		"configured " + ready[0] + " 1M",
		"configured " + ready[1] + " 1M",
		"not ready " + big + ": recordsize 4M of " + big + "/c is above special_small_blocks 1M | zfs-tierd dataset add " + big,
		"not ready " + nossb + ": special_small_blocks not set | zfs-tierd dataset add " + nossb,
	}
	if !slices.Equal(got, want) {
		t.Errorf("json records:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// remove: the entry goes, ZFS stays, the undo hint.
	h = human(t, "--config", cfg, "dataset", "remove", ready[0])
	if h.code != 0 || !strings.Contains(h.stdout, "removed "+ready[0]+" from "+cfg+" (1 dataset)\n"+
		ready[0]+" still writes to the SSD\n  zfs inherit special_small_blocks "+ready[0]+"\n") {
		t.Errorf("dataset remove: %s", h)
	}
	if got := configDatasets(t, cfg); !slices.Equal(got, []string{ready[1]}) {
		t.Errorf("config datasets: %v", got)
	}
	if v, src := prop(t, ready[0], "special_small_blocks"); v != "1048576" || src != "local" {
		t.Errorf("%s special_small_blocks %s (%s)", ready[0], v, src)
	}
	before, _ := os.ReadFile(cfg)
	h = human(t, "--config", cfg, "dataset", "remove", pool+"/nope")
	if h.code != 1 || !strings.Contains(h.stderr, pool+"/nope: not in the config") {
		t.Errorf("dataset remove of an unknown dataset: %s", h)
	}
	if after, _ := os.ReadFile(cfg); !bytes.Equal(before, after) {
		t.Error("config changed by a refused remove")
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

// text is the output so far, without carriage returns and escape
// sequences.
func (p *pty) text() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return ansi.ReplaceAllString(strings.ReplaceAll(p.out.String(), "\r", ""), "")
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

func (p *pty) send(t *testing.T, s string) {
	t.Helper()
	if _, err := p.master.Write([]byte(s)); err != nil {
		t.Fatal(err)
	}
}

var ansi = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)

// startOnPty runs zfs-tierd on the pty as its controlling terminal.
func startOnPty(t *testing.T, p *pty, args ...string) *exec.Cmd {
	t.Helper()
	cmd := tierd(t, args...)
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
		t.Fatal(cmd.Args[1:], " did not exit")
	}
	return -1
}

// An existing, heavily commented config: add and remove change only the
// datasets list.
func TestConfigEdit(t *testing.T) {
	pool, ready, _ := configPool(t, "edit")
	gone := pool + "/gone"
	orig := `# hand-written config
# with comments everywhere

schedule: "01:00-05:00"     # short nights
batch:                      # tuned by hand
  max_bytes: 64M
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
	h := human(t, "--config", cfg, "dataset")
	expectRows(t, tableRows(t, h.stdout, "DATASET"),
		ready[0]+" yes 1M 7d any *.iso move move 2 filesystems",
		gone+" no 16M 24h any - move move no such dataset")
	h = human(t, "--config", cfg, "dataset", "remove", gone)
	if h.code != 0 || !strings.Contains(h.stdout, "removed "+gone+" from "+cfg+" (1 dataset)\n") {
		t.Errorf("dataset remove: %s", h)
	}
	h = human(t, "--config", cfg, "dataset", "add", ready[1])
	if h.code != 0 || !strings.Contains(h.stdout, "added "+ready[1]+" to "+cfg+" (2 datasets)\n") {
		t.Errorf("dataset add: %s", h)
	}
	got, _ := os.ReadFile(cfg)
	// Expected: gone's entry with its comment and the blank line above
	// it removed, the new entry appended to the list.
	head := orig[:strings.Index(orig, "\n  # destroyed last week")]
	tail := "\nrewrite_flags:\n  physical: auto            # keep -P\n"
	if !strings.HasPrefix(string(got), head+"  # tree when added: 1 filesystem ("+ready[1]+"); ") ||
		!strings.HasSuffix(string(got), tail) {
		t.Errorf("config not edited in place:\n%s", got)
	}
	added := strings.TrimSuffix(strings.TrimPrefix(string(got), head), tail)
	if strings.Count(added, "  - name: ") != 1 || !strings.Contains(added, "  - name: "+ready[1]+"\n    enabled: true\n    ssd_value: 1M\n") {
		t.Errorf("added entry:\n%s", added)
	}
	if fi, _ := os.Stat(cfg); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode())
	}
}

// A dataset without special_small_blocks: dataset add shows the command,
// the child joining the tree and a zvol below it, and asks on the
// terminal. n changes nothing; y sets special_small_blocks=16M and
// writes the config; --yes does the same without asking.
func TestConfigAddSSB(t *testing.T) {
	pool := testPool(t, "confssb", 12, "h1", "special", "mirror", "s1", "s2")
	nossb := mkds(t, pool+"/nossb", "special_small_blocks=")
	kid := mkds(t, nossb+"/kid", "special_small_blocks=")
	vol := nossb + "/vol"
	run(t, "zfs", "create", "-V", "16M", vol)
	plan := []string{
		"dataset add will run:\n  zfs set special_small_blocks=16M " + nossb + "\n",
		nossb + ": 1 child filesystem joins its tree:\n    " + kid + "\n",
		"warning: 1 zvol below " + nossb + " would stay on the SSD:\n    zfs set special_small_blocks=0 " + vol + "\n",
	}
	expectSet := func(cfg string) {
		t.Helper()
		if v, src := prop(t, nossb, "special_small_blocks"); v != "16777216" || src != "local" {
			t.Errorf("special_small_blocks %s (%s)", v, src)
		}
		if got := configDatasets(t, cfg); !slices.Equal(got, []string{nossb}) {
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

	for _, answer := range []string{"n", "y"} {
		cfg := filepath.Join(t.TempDir(), "config.yaml")
		p := openPty(t, 50, 200)
		cmd := startOnPty(t, p, "--config", cfg, "dataset", "add", nossb)
		p.waitFor(t, "Set special_small_blocks and add 1 dataset? [y/N] ")
		text := p.text()
		// Safety: only nossb may be changed.
		if strings.Count(text, "zfs set special_small_blocks=16M") != 1 {
			p.send(t, "n\n")
			waitExit(t, cmd)
			t.Fatalf("unexpected plan:\n%s", text)
		}
		for _, w := range plan {
			if !strings.Contains(text, w) {
				t.Errorf("%s: plan lacks %q:\n%s", answer, w, text)
			}
		}
		p.send(t, answer+"\n")
		code := waitExit(t, cmd)
		if answer == "n" {
			if v, src := prop(t, nossb, "special_small_blocks"); code != 1 || v != "0" || src != "default" {
				t.Errorf("n: exit %d, special_small_blocks %s (%s)", code, v, src)
			}
			p.waitFor(t, "aborted")
			if _, err := os.Stat(cfg); !os.IsNotExist(err) {
				t.Errorf("config written after n: %v", err)
			}
			continue
		}
		if code != 0 {
			t.Errorf("y: exit %d\n%s", code, p.text())
		}
		p.waitFor(t, "set special_small_blocks=16M on "+nossb)
		expectSet(cfg)
	}

	// --yes without a terminal: the same plan, no question.
	run(t, "zfs", "inherit", "special_small_blocks", nossb)
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	h := human(t, "--config", cfg, "dataset", "add", "--yes", nossb)
	if h.code != 0 || strings.Contains(h.stdout, "[y/N]") {
		t.Errorf("dataset add --yes: %s", h)
	}
	for _, w := range plan {
		if !strings.Contains(h.stdout, w) {
			t.Errorf("--yes: plan lacks %q:\n%s", w, h.stdout)
		}
	}
	expectSet(cfg)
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
	if h.code != 0 || h.stdout != "a zfs-tierd run is in progress: recover skipped\n" || h.stderr != "" {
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

// dry run and run-once in human mode: dataset table, summary, -v file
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

	h := human(t, "--config", cfg, "run-once", "--dry-run")
	if h.code != 0 || h.stderr != "" {
		t.Errorf("dry run: %s", h)
	}
	expectRows(t, tableRows(t, h.stdout, "DATASET "),
		ds+" 2 5M - 1 1 ready",
		off+" - - - - - disabled",
		unm+" - - - - - unmounted")
	if !strings.HasSuffix(h.stdout, "\n\nwould move 2 files, 5M\nskipped: 1 pinned\n") {
		t.Errorf("dry run summary:\n%s", h.stdout)
	}

	h = human(t, "--config", cfg, "run-once", "--dry-run", "-v")
	if h.code != 0 {
		t.Errorf("--dry-run -v: %s", h)
	}
	expectRows(t, tableRows(t, h.stdout, "ACTION "),
		"move a.bin 2M 2M -",
		"move sub/b.bin 3M 3M -",
		"skip x.tmp 1M 1M pinned")
	if !strings.HasPrefix(h.stdout, ds+"\nACTION ") {
		t.Errorf("--dry-run -v: no dataset heading first:\n%s", h.stdout)
	}
	if !strings.HasSuffix(h.stdout, "\n\nwould move 2 files, 5M\nskipped: 1 pinned\n") {
		t.Errorf("--dry-run -v summary:\n%s", h.stdout)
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
		ds+" 2 5M - 1 * dur 1 done",
		off+" - - - - - - - disabled",
		unm+" - - - - - - - unmounted")
	if !regexp.MustCompile(`\n\nmoved 2 files, 5M in (\d+s|\d+m\d\ds)\nskipped: 1 pinned\n$`).MatchString(h.stdout) {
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
	expectRows(t, tableRows(t, h.stdout, "ACTION "), "skip x.tmp 1M 1M pinned")
	expectRows(t, tableRows(t, h.stdout, "DATASET "),
		ds+" - - - 1 - dur 1 done",
		off+" - - - - - - - disabled",
		unm+" - - - - - - - unmounted")
	if !strings.HasSuffix(h.stdout, "\n\nnothing to move\nskipped: 1 pinned\n") {
		t.Errorf("second run summary:\n%s", h.stdout)
	}

	// A dataset that cannot be planned: status failed, exit 1.
	bad := writeConfig(t, "name: "+pool+"/missing")
	h = human(t, "--config", bad, "run-once", "--dry-run")
	if h.code != 1 {
		t.Errorf("dry run of a missing dataset: %s", h)
	}
	expectRows(t, tableRows(t, h.stdout, "DATASET "), pool+"/missing - - - - - failed")
}

// A config owned by another user, or a state
// directory anybody can write to, is refused by check and dry run with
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
	for _, cmd := range [][]string{{"check"}, {"run-once", "--dry-run"}} {
		r := cli(t, nil, append([]string{"--config", cfg}, cmd...)...)
		l := r.find("config file " + cfg + " is owned by uid 65534")
		if r.code != 1 || l == nil || l.str("level") != "ERROR" ||
			l.str("fix") != "for tests: --allow-unsafe-paths" {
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
	r := cli(t, nil, "--config", cfg, "--state-dir", state, "run-once", "--dry-run")
	if l := r.find("state directory " + state + " is writable by others"); r.code != 1 || l == nil {
		t.Errorf("state directory: exit %d\n%s", r.code, r.raw)
	}
}
