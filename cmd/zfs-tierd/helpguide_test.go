package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"zfs-tierd/guide"
)

// help --guide is the guide page of every command, in the order of the
// command list, without the overview and the install page, rendered as
// text: no Markdown, no generated-block markers.
func TestHelpGuideText(t *testing.T) {
	text, err := guideText(guide.Pages, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(text, "zfs-tierd dataset\n\nSYNOPSIS\n\n        zfs-tierd dataset [FLAGS]\n") {
		t.Errorf("guide does not start with the dataset page:\n%.200s", text)
	}
	last := -1
	for _, c := range commands {
		i := strings.Index(text, "\nzfs-tierd "+c.name+"\n\nSYNOPSIS\n")
		if c.name == "dataset" {
			i = 0
		}
		if i < last {
			t.Errorf("%s page missing or out of order (at %d, previous page at %d)", c.name, i, last)
		}
		last = i
	}
	if n := strings.Count(text, pageRule+"\n"); n != len(commands)-1 {
		t.Errorf("%d page separators, want %d", n, len(commands)-1)
	}
	for _, bad := range []string{"Installing zfs-tierd", "GETTING STARTED", "<!--", "```", "## ", "](", "`", "\b"} {
		if strings.Contains(text, bad) {
			t.Errorf("guide contains %q", bad)
		}
	}
	// For the pager the headings are bold (overstrike).
	paged, err := guideText(guide.Pages, true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(paged, "z\bzf\bfs\bs-\b-") || !strings.Contains(paged, "\nS\bSY\bYN\bNO\bOP\bPS\bSI\bIS\bS\n") {
		t.Errorf("guide for the pager without bold headings:\n%q", paged[:min(len(paged), 200)])
	}
}

// Without a terminal, help --guide prints the text to stdout and never
// starts a pager: a helper process runs the command with stdout on a
// pipe and a PAGER that would mark its output.
func TestHelpGuideNoTerminal(t *testing.T) {
	if os.Getenv("ZFS_TIERD_TEST_GUIDE_HELPER") == "1" {
		os.Exit(run([]string{"help", "--guide"}))
	}
	pager := filepath.Join(t.TempDir(), "pager")
	if err := os.WriteFile(pager, []byte("#!/bin/sh\necho PAGER-RAN\ncat\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelpGuideNoTerminal$")
	cmd.Env = append(os.Environ(), "ZFS_TIERD_TEST_GUIDE_HELPER=1", "PAGER="+pager)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("help --guide: %v\n%s", err, stderr.String())
	}
	want, err := guideText(guide.Pages, false)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != want {
		t.Errorf("help --guide without a terminal: got %d bytes, want the guide text (%d bytes); starts:\n%.200s",
			len(out), len(want), out)
	}
}

// A reader that stops early (help --guide | head) is no failure: exit 0,
// nothing on stderr.
func TestHelpGuideClosedPipe(t *testing.T) {
	if os.Getenv("ZFS_TIERD_TEST_GUIDE_HELPER") == "1" {
		os.Exit(run([]string{"help", "--guide"}))
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	r.Close() // before the start, so that the first write fails
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelpGuideClosedPipe$")
	cmd.Env = append(os.Environ(), "ZFS_TIERD_TEST_GUIDE_HELPER=1")
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = w, &stderr
	err = cmd.Run()
	w.Close()
	if err != nil || stderr.Len() > 0 {
		t.Errorf("help --guide to a closed pipe: %v, stderr %q", err, stderr.String())
	}
}

// On a terminal the text goes to the pager; without a pager that starts,
// to stdout.
func TestHelpGuidePager(t *testing.T) {
	pager := filepath.Join(t.TempDir(), "pager")
	if err := os.WriteFile(pager, []byte("#!/bin/sh\necho PAGER-RAN \"$@\"\ncat\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	want, err := guideText(guide.Pages, true)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := guideText(guide.Pages, false)
	if err != nil {
		t.Fatal(err)
	}
	env := func(v string) string {
		return map[string]string{"PAGER": pager + " -x"}[v]
	}
	var out, errs bytes.Buffer
	if code := showGuide(&out, &errs, true, env, exec.LookPath); code != 0 || out.String() != "PAGER-RAN -x\n"+want {
		t.Errorf("with PAGER: code %d stderr %q, stdout starts:\n%.100s", code, errs.String(), out.String())
	}
	none := func(string) (string, error) { return "", errors.New("not found") }
	out.Reset()
	if code := showGuide(&out, &errs, true, env, none); code != 0 || out.String() != plain {
		t.Errorf("no pager: code %d stderr %q, stdout starts:\n%.100s", code, errs.String(), out.String())
	}
}

// Ctrl-C while the pager runs goes to the pager only: zfs-tierd waits
// for it. A helper process plays the terminal case; its pager sends
// SIGINT to its parent.
func TestHelpGuidePagerInterrupt(t *testing.T) {
	if os.Getenv("ZFS_TIERD_TEST_PAGER_INT_HELPER") == "1" {
		os.Exit(showGuide(os.Stdout, os.Stderr, true, os.Getenv, exec.LookPath))
	}
	pager := filepath.Join(t.TempDir(), "pager")
	if err := os.WriteFile(pager, []byte("#!/bin/sh\nkill -INT $PPID\ncat >/dev/null\necho PAGER-DONE\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelpGuidePagerInterrupt$")
	cmd.Env = append(os.Environ(), "ZFS_TIERD_TEST_PAGER_INT_HELPER=1", "PAGER="+pager)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil || string(out) != "PAGER-DONE\n" {
		t.Errorf("help --guide with SIGINT to zfs-tierd: %v, stdout %q, stderr %q", err, out, stderr.String())
	}
}

// A pager quit with Ctrl-C (dies from SIGINT, like more) is no failure;
// a pager that fails otherwise is.
func TestHelpGuidePagerQuit(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name, script string
		code         int
	}{
		{"sigint", "#!/bin/sh\ncat >/dev/null\nkill -INT $$\n", 0},
		{"sigterm", "#!/bin/sh\ncat >/dev/null\nkill -TERM $$\n", 1},
		{"exit1", "#!/bin/sh\ncat >/dev/null\nexit 1\n", 1},
	} {
		pager := filepath.Join(dir, tc.name)
		if err := os.WriteFile(pager, []byte(tc.script), 0o755); err != nil {
			t.Fatal(err)
		}
		env := func(v string) string { return map[string]string{"PAGER": pager}[v] }
		var out, errs bytes.Buffer
		code := showGuide(&out, &errs, true, env, exec.LookPath)
		if code != tc.code || (tc.code == 0) != (errs.Len() == 0) {
			t.Errorf("%s: code %d (want %d), stderr %q", tc.name, code, tc.code, errs.String())
		}
	}
}

func TestPagers(t *testing.T) {
	for _, tc := range []struct {
		pager string
		found []string // commands lookPath finds
		want  [][]string
	}{
		{"", []string{"less", "more"}, [][]string{{"less", "-FRX"}, {"more"}}},
		{"", []string{"more"}, [][]string{{"more"}}},
		{"", nil, nil},
		{"most", []string{"most", "less", "more"}, [][]string{{"most"}, {"less", "-FRX"}, {"more"}}},
		{"  less  -S -R ", []string{"less"}, [][]string{{"less", "-S", "-R"}, {"less", "-FRX"}}},
		{"nope", []string{"more"}, [][]string{{"more"}}},
		{"   ", []string{"less"}, [][]string{{"less", "-FRX"}}},
	} {
		env := func(v string) string {
			if v == "PAGER" {
				return tc.pager
			}
			return ""
		}
		look := func(name string) (string, error) {
			if slices.Contains(tc.found, name) {
				return "/usr/bin/" + name, nil
			}
			return "", errors.New("not found")
		}
		if got := pagers(env, look); !slices.EqualFunc(got, tc.want, slices.Equal) {
			t.Errorf("PAGER %q, found %v: got %q, want %q", tc.pager, tc.found, got, tc.want)
		}
	}
}

// help and its --guide are in every completion script.
func TestHelpCompletion(t *testing.T) {
	for sh, want := range map[string][]string{
		"bash": {" help\"", "help) words=\"--guide\""},
		"zsh":  {"'help:show this help", "'--guide[show the guide pages"},
		"fish": {"-a help -d", "__zfs_tierd_seen help\" -l guide"},
	} {
		var b bytes.Buffer
		if err := writeCompletion(&b, sh); err != nil {
			t.Fatal(err)
		}
		for _, w := range want {
			if !strings.Contains(b.String(), w) {
				t.Errorf("%s completion lacks %q", sh, w)
			}
		}
	}
}

// help --guide COMMAND shows only that command's page.
func TestHelpGuideOnePage(t *testing.T) {
	var out, errb bytes.Buffer
	noPager := func(string) (string, error) { return "", errors.New("none") }
	if rc := showGuide(&out, &errb, false, os.Getenv, noPager, "move"); rc != 0 {
		t.Fatalf("rc %d: %s", rc, errb.String())
	}
	text := out.String()
	if !strings.HasPrefix(text, "zfs-tierd move\n\nSYNOPSIS\n") || strings.Contains(text, pageRule) ||
		strings.Contains(text, "\nzfs-tierd run-once\n\nSYNOPSIS\n") {
		t.Errorf("help --guide move:\n%.300s", text)
	}
	all, err := guideText(guide.Pages, false)
	if err != nil || !strings.Contains(all, text) {
		t.Errorf("the move page differs from the one in all pages (%v)", err)
	}
}
