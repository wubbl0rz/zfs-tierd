package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/logx"
	"zfs-tierd/internal/ui"
)

// fakeEditor makes VISUAL a shell script that runs body with the file
// as $1 and $N the number of the call (1, 2, ...); answers are the
// replies to the questions. It returns the file counting the calls.
func fakeEditor(t *testing.T, body, answers string) string {
	t.Helper()
	dir := t.TempDir()
	count := filepath.Join(dir, "calls")
	script := filepath.Join(dir, "editor")
	text := "#!/bin/sh\nN=$(( $(cat " + count + " 2>/dev/null || echo 0) + 1 ))\necho $N > " + count + "\n" + body + "\n"
	if err := os.WriteFile(script, []byte(text), 0o755); err != nil {
		t.Fatal(err)
	}
	editTerminal = func() bool { return true }
	editGetenv = func(k string) string {
		if k == "VISUAL" {
			return "/bin/sh " + script
		}
		return ""
	}
	confirmInput = strings.NewReader(answers)
	t.Cleanup(func() {
		editTerminal = func() bool { return isTerminal(os.Stdin) && isTerminal(os.Stdout) }
		editGetenv = os.Getenv
		confirmInput = os.Stdin
	})
	return count
}

func editorCalls(t *testing.T, count string) int {
	t.Helper()
	b, err := os.ReadFile(count)
	if os.IsNotExist(err) {
		return 0
	}
	n := 0
	for _, c := range strings.TrimSpace(string(b)) {
		n = n*10 + int(c-'0')
	}
	return n
}

func runEdit(t *testing.T, path string) (rc int, stdout, stderr string) {
	t.Helper()
	var o, e bytes.Buffer
	out := ui.New(&o, &e, false, false, false)
	log := slog.New(logx.NewPretty(&e, slog.LevelWarn, false))
	rc = cmdConfigEdit(context.Background(), log, out, path)
	return rc, o.String(), e.String()
}

// dirFiles lists the files next to the config: no copy or lock file is
// left behind.
func dirFiles(t *testing.T, path string) []string {
	t.Helper()
	es, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	var ns []string
	for _, e := range es {
		ns = append(ns, e.Name())
	}
	return ns
}

const validEdit = `sed -i 's/max_seconds: 3/max_seconds: 7/' "$1"`

// The editor changes nothing: nothing is written.
func TestConfigEditUnchanged(t *testing.T) {
	path := writeConfigFile(t, existing, 0o600)
	before, _ := os.Stat(path)
	count := fakeEditor(t, "true", "")
	rc, stdout, stderr := runEdit(t, path)
	after, _ := os.Stat(path)
	if rc != 0 || stdout != "no changes, nothing written\n" || !os.SameFile(before, after) || editorCalls(t, count) != 1 {
		t.Errorf("rc %d same %v\n%s\n%s", rc, os.SameFile(before, after), stdout, stderr)
	}
	if fs := dirFiles(t, path); !slices.Equal(fs, []string{"config.yaml"}) {
		t.Errorf("files left: %v", fs)
	}
}

// A valid edit replaces the config and keeps its mode.
func TestConfigEditValid(t *testing.T) {
	path := writeConfigFile(t, existing, 0o640)
	fakeEditor(t, validEdit, "")
	rc, stdout, stderr := runEdit(t, path)
	want := strings.Replace(existing, "max_seconds: 3", "max_seconds: 7", 1)
	if b, _ := os.ReadFile(path); rc != 0 || string(b) != want {
		t.Fatalf("rc %d\n%s\n%s\n%s", rc, b, stdout, stderr)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o640 {
		t.Errorf("mode %v", fi.Mode())
	}
	if w := "saved " + path + "; next: zfs-tierd check, then systemctl reload zfs-tierd\n"; stdout != w {
		t.Errorf("got %q, want %q", stdout, w)
	}
	if fs := dirFiles(t, path); !slices.Equal(fs, []string{"config.yaml"}) {
		t.Errorf("files left: %v", fs)
	}
}

// An invalid edit asks; edit again (the default) and quit leave the
// config as it was. Every reason the daemon refuses a config counts.
func TestConfigEditInvalid(t *testing.T) {
	for _, bad := range []string{
		`echo "bogus: 1" >> "$1"`,                                   // unknown key
		`sed -i 's/max_seconds: 3/max_seconds: -1/' "$1"`,           // invalid value
		`sed -i 's|name: tiertest/gone|name: /tiertest/gone|' "$1"`, // invalid dataset name
		`echo "datasets: [" > "$1"`,                                 // no YAML
	} {
		path := writeConfigFile(t, existing, 0o600)
		count := fakeEditor(t, bad, "\nq\n")
		rc, stdout, stderr := runEdit(t, path)
		if b, _ := os.ReadFile(path); rc != 1 || string(b) != existing {
			t.Errorf("%s: rc %d\n%s", bad, rc, b)
		}
		const q = "What now? (e)dit again, (q)uit without saving [e]: "
		if n := editorCalls(t, count); n != 2 || strings.Count(stdout, q) != 2 ||
			!strings.HasSuffix(stdout, "nothing written\n") || !strings.Contains(stderr, "invalid config") {
			t.Errorf("%s: %d editor calls\n%s\n%s", bad, n, stdout, stderr)
		}
		if fs := dirFiles(t, path); !slices.Equal(fs, []string{"config.yaml"}) {
			t.Errorf("files left: %v", fs)
		}
		// One line per error, not a quoted multi-line text.
		if strings.Contains(stderr, `\n`) {
			t.Errorf("%s: multi-line error:\n%s", bad, stderr)
		}
	}
}

// After an invalid edit the next one can fix it; end of input quits.
func TestConfigEditFixedOrEOF(t *testing.T) {
	path := writeConfigFile(t, existing, 0o600)
	fakeEditor(t, `if [ $N = 1 ]; then echo "bogus: 1" >> "$1"; else sed -i '$d' "$1"; `+validEdit+`; fi`, "e\n")
	rc, stdout, stderr := runEdit(t, path)
	if b, _ := os.ReadFile(path); rc != 0 || !strings.Contains(string(b), "max_seconds: 7") || strings.Contains(string(b), "bogus") {
		t.Errorf("rc %d\n%s\n%s\n%s", rc, b, stdout, stderr)
	}

	path = writeConfigFile(t, existing, 0o600)
	count := fakeEditor(t, `echo "bogus: 1" >> "$1"`, "")
	rc, _, _ = runEdit(t, path)
	if b, _ := os.ReadFile(path); rc != 1 || string(b) != existing || editorCalls(t, count) != 1 {
		t.Errorf("EOF: rc %d\n%s", rc, b)
	}
}

// The config changed on disk while the editor was open (dataset add):
// it is not overwritten, the edited copy is kept and named.
func TestConfigEditChangedMeanwhile(t *testing.T) {
	path := writeConfigFile(t, existing, 0o600)
	fakeEditor(t, validEdit+`; echo "# added" >> `+path, "")
	rc, stdout, stderr := runEdit(t, path)
	if b, _ := os.ReadFile(path); rc != 1 || string(b) != existing+"# added\n" {
		t.Fatalf("rc %d\n%s\n%s", rc, b, stdout)
	}
	var copyPath string
	for _, f := range dirFiles(t, path) {
		if strings.HasPrefix(f, "config.edit-") {
			copyPath = filepath.Join(filepath.Dir(path), f)
		}
	}
	b, _ := os.ReadFile(copyPath)
	if copyPath == "" || !strings.Contains(string(b), "max_seconds: 7") ||
		!strings.Contains(stderr, path+" changed while editing, not saved; your copy: "+copyPath) {
		t.Errorf("copy %q\n%s\n%s", copyPath, b, stderr)
	}
	if fi, err := os.Stat(copyPath); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("copy mode: %v %v", fi, err)
	}
}

// A second config edit while one runs is refused; the editor does not
// start.
func TestConfigEditLocked(t *testing.T) {
	path := writeConfigFile(t, existing, 0o600)
	unlock, err := lockEdit(filepath.Join(filepath.Dir(path), ".config.yaml.edit.lock"))
	if err != nil {
		t.Fatal(err)
	}
	count := fakeEditor(t, validEdit, "")
	rc, _, stderr := runEdit(t, path)
	if b, _ := os.ReadFile(path); rc != 1 || string(b) != existing || editorCalls(t, count) != 0 ||
		!strings.Contains(stderr, "config edit already running on "+path) {
		t.Errorf("rc %d\n%s\n%s", rc, b, stderr)
	}
	unlock()
	if rc, _, stderr := runEdit(t, path); rc != 0 {
		t.Errorf("after unlock: rc %d\n%s", rc, stderr)
	}
}

// Without a terminal the error says what to do instead (exit 2).
func TestConfigEditNoTerminal(t *testing.T) {
	path := writeConfigFile(t, existing, 0o600)
	count := fakeEditor(t, validEdit, "")
	editTerminal = func() bool { return false }
	rc, _, stderr := runEdit(t, path)
	if b, _ := os.ReadFile(path); rc != 2 || string(b) != existing || editorCalls(t, count) != 0 ||
		stderr != "error: config edit needs a terminal\n  zfs-tierd config set KEY VALUE\n" {
		t.Errorf("rc %d\n%s", rc, stderr)
	}
}

// Without an editor the fix names EDITOR (exit 1).
func TestConfigEditNoEditor(t *testing.T) {
	path := writeConfigFile(t, existing, 0o600)
	fakeEditor(t, validEdit, "")
	editGetenv = func(string) string { return "" }
	editLookPath = func(string) (string, error) { return "", exec.ErrNotFound }
	t.Cleanup(func() { editLookPath = exec.LookPath })
	rc, _, stderr := runEdit(t, path)
	if b, _ := os.ReadFile(path); rc != 1 || string(b) != existing ||
		stderr != "error: no editor found\n  EDITOR=vim zfs-tierd config edit\n" {
		t.Errorf("rc %d\n%s", rc, stderr)
	}
}

// Without a config the editor starts from the template; an unchanged
// template writes nothing.
func TestConfigEditMissing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	count := fakeEditor(t, `cp "$1" `+path+`.seen; sed -i 's|^datasets: \[\]|datasets:\n  - name: tank/data|' "$1"`, "")
	rc, stdout, stderr := runEdit(t, path)
	seen, _ := os.ReadFile(path + ".seen")
	if rc != 0 || string(seen) != config.Template(nil) || editorCalls(t, count) != 1 {
		t.Fatalf("rc %d\n%s\n%s\n%s", rc, seen, stdout, stderr)
	}
	if got := configNames(t, path); !slices.Equal(got, []string{"tank/data"}) {
		t.Errorf("datasets %v", got)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o644 {
		t.Errorf("mode %v", fi.Mode())
	}

	path = filepath.Join(t.TempDir(), "config.yaml")
	fakeEditor(t, "true", "")
	if rc, stdout, _ := runEdit(t, path); rc != 0 || !strings.Contains(stdout, "no changes") {
		t.Errorf("rc %d %s", rc, stdout)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("config written: %v", err)
	}
}

// An unsafe config is refused before the editor starts, like other
// config writes; --allow-unsafe-paths only warns.
func TestConfigEditUnsafe(t *testing.T) {
	path := writeConfigFile(t, existing, 0o666)
	if err := os.Chmod(path, 0o666); err != nil {
		t.Fatal(err)
	}
	count := fakeEditor(t, validEdit, "")
	rc, _, stderr := runEdit(t, path)
	if b, _ := os.ReadFile(path); rc != 1 || string(b) != existing || editorCalls(t, count) != 0 ||
		!strings.Contains(stderr, "config file "+path+" is writable by others") {
		t.Errorf("rc %d\n%s", rc, stderr)
	}
	allowUnsafePaths = true
	defer func() { allowUnsafePaths = false }()
	if rc, _, stderr := runEdit(t, path); rc != 0 {
		t.Errorf("allowed: rc %d\n%s", rc, stderr)
	}
}

func TestEditorCommand(t *testing.T) {
	found := func(names ...string) func(string) (string, error) {
		return func(n string) (string, error) {
			if slices.Contains(names, n) {
				return "/usr/bin/" + n, nil
			}
			return "", os.ErrNotExist
		}
	}
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	for _, tc := range []struct {
		env   map[string]string
		found []string
		want  string
	}{
		{map[string]string{"SUDO_EDITOR": "vim", "VISUAL": "code --wait"}, nil, "vim"},
		{map[string]string{"VISUAL": "code --wait", "EDITOR": "vi"}, nil, "code --wait"},
		{map[string]string{"VISUAL": " ", "EDITOR": "emacs -nw"}, nil, "emacs -nw"},
		{nil, []string{"nano", "vi"}, "nano"},
		{nil, []string{"editor", "vi"}, "editor"},
		{nil, []string{"vi"}, "vi"},
		{nil, nil, ""},
	} {
		got, ok := editorCommand(env(tc.env), found(tc.found...))
		if strings.Join(got, " ") != tc.want || ok != (tc.want != "") {
			t.Errorf("%v %v: %q %v", tc.env, tc.found, got, ok)
		}
	}
}
