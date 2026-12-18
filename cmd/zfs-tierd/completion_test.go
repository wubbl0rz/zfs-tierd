package main

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestCompletion(t *testing.T) {
	for _, sh := range shells {
		var buf bytes.Buffer
		if err := writeCompletion(&buf, sh); err != nil {
			t.Fatal(sh, err)
		}
		for _, c := range allCommands() {
			if !strings.Contains(buf.String(), c.name) {
				t.Errorf("%s: command %s missing", sh, c.name)
			}
		}
		for _, f := range allFlags() {
			if !strings.Contains(buf.String(), f.name) {
				t.Errorf("%s: flag --%s missing", sh, f.name)
			}
		}
		// Syntax check with the shell itself when it is installed.
		if _, err := exec.LookPath(sh); err != nil {
			continue
		}
		p := filepath.Join(t.TempDir(), "c."+sh)
		if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(sh, "-n", p).CombinedOutput(); err != nil {
			t.Errorf("%s -n: %v\n%s", sh, err, out)
		}
	}
	if err := writeCompletion(&bytes.Buffer{}, "tcsh"); err == nil {
		t.Error("tcsh accepted")
	}
}

// fakeZFS puts a zfs into PATH that lists two datasets, for the dataset
// completion of dataset add and remove and of --dataset.
func fakeZFS(t *testing.T) string {
	dir := t.TempDir()
	script := "#!/bin/sh\nprintf 'tank/a\\ntank/b\\n'\n"
	if err := os.WriteFile(filepath.Join(dir, "zfs"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir + ":" + os.Getenv("PATH")
}

func completionFile(t *testing.T, shell string) string {
	var buf bytes.Buffer
	if err := writeCompletion(&buf, shell); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "c."+shell)
	if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// completionCases: command line up to the cursor, expected candidates.
var completionCases = []struct {
	line string
	want string
}{
	{"zfs-tierd ", "dataset config check status daemon run-once move pin unpin pins explain recover completion help"},
	{"zfs-tierd c", "config check completion"},
	{"zfs-tierd d", "dataset daemon"},
	{"zfs-tierd dataset ", "add remove"},
	{"zfs-tierd config ", "edit get set"},
	{"zfs-tierd config set ", "tank/a tank/b " + setKeyWords()},
	{"zfs-tierd config set batch.max_s", "batch.max_seconds"},
	{"zfs-tierd dataset r", "remove"},
	{"zfs-tierd config --", "--json --config --state-dir --log-format --debug --lock --allow-unsafe-paths --version"},
	{"zfs-tierd dataset --", "--json --config --state-dir --log-format --debug --lock --allow-unsafe-paths --version"},
	{"zfs-tierd dataset add --", "--yes --config --state-dir --log-format --debug --lock --allow-unsafe-paths --version"},
	{"zfs-tierd dataset remove --", "--config --state-dir --log-format --debug --lock --allow-unsafe-paths --version"},
	{"zfs-tierd config edit --", "--config --state-dir --log-format --debug --lock --allow-unsafe-paths --version"},
	{"zfs-tierd config edit ", ""},
	{"zfs-tierd dataset add ", "tank/a tank/b"},
	{"zfs-tierd --config /x/c.yaml dataset remove tank/a ", "tank/a tank/b"},
	{"zfs-tierd dataset --yes add t", "tank/a tank/b"},
	{"zfs-tierd h", "help"},
	{"zfs-tierd help --", "--guide --config --state-dir --log-format --debug --lock --allow-unsafe-paths --version"},
	{"zfs-tierd --", "--config --state-dir --log-format --debug --lock --allow-unsafe-paths --version"},
	{"zfs-tierd r", "run-once recover"},
	{"zfs-tierd run-once --", "--now --min-age --emergency --dry-run --verbose --json --lock --config --state-dir --log-format --debug --allow-unsafe-paths --version"},
	{"zfs-tierd --debug run-once --", "--now --min-age --emergency --dry-run --verbose --json --lock --config --state-dir --log-format --debug --allow-unsafe-paths --version"},
	{"zfs-tierd run-once --min-age ", "0 1h 2h 24h 7d"},
	{"zfs-tierd run-once --dry-run --min-age ", "0 1h 2h 24h 7d"},
	{"zfs-tierd --config /x/c.yaml run-once --dry-run --", "--now --min-age --emergency --dry-run --verbose --json --lock --config --state-dir --log-format --debug --allow-unsafe-paths --version"},
	{"zfs-tierd check --", "--full --json --lock --config --state-dir --log-format --debug --allow-unsafe-paths --version"},
	{"zfs-tierd run-once -", "--now --min-age --emergency --dry-run --verbose --json --lock --config --state-dir --log-format --debug --allow-unsafe-paths --version"},
	{"zfs-tierd recover --", "--all --lock --config --state-dir --log-format --debug --allow-unsafe-paths --version"},
	{"zfs-tierd daemon --", "--lock --recover-interval --config --state-dir --log-format --debug --allow-unsafe-paths --version"},
	{"zfs-tierd daemon --recover-interval ", "1m 5m 15m"},
	{"zfs-tierd completion ", "bash zsh fish"},
	{"zfs-tierd explain --", "--verbose --json --lock --config --state-dir --log-format --debug --allow-unsafe-paths --version"},
	{"zfs-tierd --log-format ", "auto pretty text json"},
	{"zfs-tierd run-once --log-format j", "json"},
	{"zfs-tierd move --", "--to --dataset --until --yes --dry-run --verbose --lock --config --state-dir --log-format --debug --allow-unsafe-paths --version"},
	{"zfs-tierd move --to ", "ssd hdd"},
	{"zfs-tierd move --to ssd --until ", "7d 30d 90d"},
	{"zfs-tierd move --to hdd --dataset ", "tank/a tank/b"},
}

func sameSet(got, want string) bool {
	g, w := strings.Fields(got), strings.Fields(want)
	slices.Sort(g)
	slices.Sort(w)
	return slices.Equal(g, w)
}

// TestBashCompletion sources the script and evaluates COMPREPLY.
func TestBashCompletion(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not installed")
	}
	script := completionFile(t, "bash")
	for _, tc := range completionCases {
		words := strings.Split(tc.line, " ") // trailing space: empty current word
		var quoted []string
		for _, w := range words {
			quoted = append(quoted, "'"+w+"'")
		}
		prog := fmt.Sprintf(`source %q
COMP_WORDS=(%s)
COMP_CWORD=%d
_zfs_tierd
echo "${COMPREPLY[*]}"`, script, strings.Join(quoted, " "), len(words)-1)
		cmd := exec.Command("bash", "--norc", "--noprofile", "-c", prog)
		cmd.Env = append(os.Environ(), "PATH="+fakeZFS(t))
		out, err := cmd.CombinedOutput()
		if err != nil || !sameSet(string(out), tc.want) {
			t.Errorf("bash %q: got %q (err %v), want %q", tc.line, out, err, tc.want)
		}
	}
}

// Loading the bash script replaces a fallback that bash-completion left
// on a path to zfs-tierd (a TAB before the script was loaded), and
// leaves other commands alone.
func TestBashCompletionReplacesFallback(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not installed")
	}
	prog := fmt.Sprintf(`complete -F _comp_complete_minimal ./zfs-tierd
complete -o default build/zfs-tierd
complete -F _other other-zfs-tierd-tool
source %q
complete -p ./zfs-tierd build/zfs-tierd other-zfs-tierd-tool zfs-tierd`, completionFile(t, "bash"))
	out, err := exec.Command("bash", "--norc", "--noprofile", "-c", prog).CombinedOutput()
	want := "complete -F _zfs_tierd ./zfs-tierd\n" +
		"complete -F _zfs_tierd build/zfs-tierd\n" +
		"complete -F _other other-zfs-tierd-tool\n" +
		"complete -F _zfs_tierd zfs-tierd\n"
	if err != nil || string(out) != want {
		t.Errorf("got (err %v):\n%s\nwant:\n%s", err, out, want)
	}
}

// TestFishCompletion asks fish for the candidates (complete -C).
func TestFishCompletion(t *testing.T) {
	if _, err := exec.LookPath("fish"); err != nil {
		t.Skip("fish not installed")
	}
	script := completionFile(t, "fish")
	for _, tc := range completionCases {
		cmd := exec.Command("fish", "--no-config", "-c", fmt.Sprintf("source %s; complete -C %s", fishQuote(script), fishQuote(tc.line)))
		cmd.Env = append(os.Environ(), "PATH="+fakeZFS(t))
		out, err := cmd.CombinedOutput()
		var got []string
		for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			if c, _, _ := strings.Cut(l, "\t"); c != "" {
				got = append(got, c)
			}
		}
		// fish also offers -v next to --verbose.
		want := tc.want
		if strings.Contains(want, "--verbose") && strings.HasSuffix(tc.line, " -") {
			want += " -v"
		}
		if err != nil || !sameSet(strings.Join(got, " "), want) {
			t.Errorf("fish %q: got %q (err %v), want %q", tc.line, got, err, want)
		}
	}
}

// TestStateDirCompletion: --state-dir completes directories only.
func TestStateDirCompletion(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"d1", "d2"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "file"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	line := "zfs-tierd --state-dir " + dir + "/"
	if _, err := exec.LookPath("bash"); err == nil {
		prog := fmt.Sprintf(`source %q
COMP_WORDS=(zfs-tierd --state-dir %q)
COMP_CWORD=2
_zfs_tierd
echo "${COMPREPLY[*]}"`, completionFile(t, "bash"), dir+"/")
		out, err := exec.Command("bash", "--norc", "--noprofile", "-c", prog).Output() // compopt complains outside completion
		if want := dir + "/d1 " + dir + "/d2"; err != nil || !sameSet(string(out), want) {
			t.Errorf("bash %q: got %q (err %v), want %q", line, out, err, want)
		}
	}
	if _, err := exec.LookPath("fish"); err == nil {
		out, err := exec.Command("fish", "--no-config", "-c", fmt.Sprintf("source %s; complete -C %s",
			fishQuote(completionFile(t, "fish")), fishQuote(line))).CombinedOutput()
		if err != nil || !strings.Contains(string(out), dir+"/d1/") || strings.Contains(string(out), "file") {
			t.Errorf("fish %q: got %q (err %v)", line, out, err)
		}
	}
}

func TestParseInterleaved(t *testing.T) {
	for _, tc := range []struct {
		args []string
		pos  string
		now  bool
	}{
		{[]string{"run-once", "--now"}, "run-once", true},
		{[]string{"--now", "run-once"}, "run-once", true},
		{[]string{"dataset", "add", "a/b", "--debug", "c/d"}, "dataset add a/b c/d", false},
		{[]string{"dataset", "add", "--", "--odd"}, "dataset add --odd", false},
	} {
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		now := fs.Bool("now", false, "")
		fs.Bool("debug", false, "")
		pos, err := parseInterleaved(fs, tc.args)
		if err != nil || strings.Join(pos, " ") != tc.pos || *now != tc.now {
			t.Errorf("%v: pos=%v now=%v err=%v", tc.args, pos, *now, err)
		}
	}
}

// TestMovePathCompletion: the arguments of move complete paths (files
// and directories).
func TestMovePathCompletion(t *testing.T) {
	dir := t.TempDir()
	os.Mkdir(filepath.Join(dir, "d1"), 0o755)
	os.WriteFile(filepath.Join(dir, "f1"), nil, 0o644)
	line := "zfs-tierd move --to hdd " + dir + "/"
	if _, err := exec.LookPath("bash"); err == nil {
		prog := fmt.Sprintf(`source %q
COMP_WORDS=(zfs-tierd move --to hdd %q)
COMP_CWORD=4
_zfs_tierd
echo "${COMPREPLY[*]}"`, completionFile(t, "bash"), dir+"/")
		out, err := exec.Command("bash", "--norc", "--noprofile", "-c", prog).Output()
		if want := dir + "/d1 " + dir + "/f1"; err != nil || !sameSet(string(out), want) {
			t.Errorf("bash %q: got %q (err %v), want %q", line, out, err, want)
		}
	}
	if _, err := exec.LookPath("fish"); err == nil {
		out, err := exec.Command("fish", "--no-config", "-c", fmt.Sprintf("source %s; complete -C %s",
			fishQuote(completionFile(t, "fish")), fishQuote(line))).CombinedOutput()
		if err != nil || !strings.Contains(string(out), dir+"/d1/") || !strings.Contains(string(out), dir+"/f1") {
			t.Errorf("fish %q: got %q (err %v)", line, out, err)
		}
	}
}

// tableCompletionCases are completion cases made from the command table:
// the flags of every command and subcommand, the values of every flag
// with a word list, the subcommands, and the word-list arguments. A new
// command or flag is covered without a hand-written case.
func tableCompletionCases() []struct{ line, want string } {
	var cs []struct{ line, want string }
	add := func(line, want string) { cs = append(cs, struct{ line, want string }{line, want}) }
	isWords := func(v string) bool {
		return v != "" && !slices.Contains([]string{"file", "dir", "dataset", "setkey"}, v)
	}
	for _, c := range allCommands() {
		cmd := "zfs-tierd " + c.fullName() + " "
		add(cmd+"--", longNames(c.flags)+" "+longNames(globalFlags))
		for _, f := range append(slices.Clone(c.flags), globalFlags...) {
			if isWords(f.values) {
				add(cmd+"--"+f.name+" ", f.values)
			}
		}
		switch {
		case len(c.subs) > 0:
			add(cmd, c.subNames())
		case isWords(c.values):
			add(cmd, c.values)
		case c.values == "dataset":
			add(cmd, "tank/a tank/b")
		case c.values == "setkey":
			add(cmd, "tank/a tank/b "+setKeyWords())
		}
	}
	return cs
}

// TestCompletionFromTable: bash and fish complete every command's flags,
// every flag value and argument of the command table.
func TestCompletionFromTable(t *testing.T) {
	cases := tableCompletionCases()
	if _, err := exec.LookPath("bash"); err == nil {
		script := completionFile(t, "bash")
		for _, tc := range cases {
			words := strings.Split(tc.line, " ")
			var quoted []string
			for _, w := range words {
				quoted = append(quoted, "'"+w+"'")
			}
			prog := fmt.Sprintf("source %q\nCOMP_WORDS=(%s)\nCOMP_CWORD=%d\n_zfs_tierd\necho \"${COMPREPLY[*]}\"",
				script, strings.Join(quoted, " "), len(words)-1)
			cmd := exec.Command("bash", "--norc", "--noprofile", "-c", prog)
			cmd.Env = append(os.Environ(), "PATH="+fakeZFS(t))
			out, err := cmd.CombinedOutput()
			if err != nil || !sameSet(string(out), tc.want) {
				t.Errorf("bash %q: got %q (err %v), want %q", tc.line, out, err, tc.want)
			}
		}
	}
	if _, err := exec.LookPath("fish"); err == nil {
		script := completionFile(t, "fish")
		for _, tc := range cases {
			cmd := exec.Command("fish", "--no-config", "-c", fmt.Sprintf("source %s; complete -C %s", fishQuote(script), fishQuote(tc.line)))
			cmd.Env = append(os.Environ(), "PATH="+fakeZFS(t))
			out, err := cmd.CombinedOutput()
			var got []string
			for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
				if c, _, _ := strings.Cut(l, "\t"); c != "" {
					got = append(got, c)
				}
			}
			if err != nil || !sameSet(strings.Join(got, " "), tc.want) {
				t.Errorf("fish %q: got %q (err %v), want %q", tc.line, got, err, tc.want)
			}
		}
	}
}
