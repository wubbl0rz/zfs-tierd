package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"zfs-tierd/internal/logx"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/zfs"
)

func parse(args ...string) (o opts, code int, done bool, stdout, stderr string) {
	var out, errb bytes.Buffer
	o, code, done = parseCLI(args, &out, &errb)
	return o, code, done, out.String(), errb.String()
}

func TestGeneralHelp(t *testing.T) {
	for _, args := range [][]string{{"--help"}, {"-h"}, {"help"}, {"--debug", "--help"}} {
		_, code, done, out, errs := parse(args...)
		if !done || code != 0 || out != usageText() || errs != "" {
			t.Errorf("%v: code %d done %v stderr %q", args, code, done, errs)
		}
	}
	u := usageText()
	for _, want := range []string{"Usage: zfs-tierd [FLAGS] COMMAND\nStart with \"zfs-tierd dataset\". More: zfs-tierd COMMAND --help, help --guide\n\nSet up:\n  dataset     ",
		"\n  check       check pools and datasets, print the fixes\n\nDay to day:\n  status      ",
		"\n  move        move paths or a dataset now, ignoring the schedule and min_age\n  pin         ",
		"\n  pins        list pinned and kept paths and where their files are\n\nOther:\n  daemon      ",
		"  run-once    run the nightly mover now (all datasets, by the rules)", "--log-format FORMAT", "\n  help        show this help, a command's help or the guide pages\n\nFlags (before or after the command):\n",
		"  --lock PATH           mover lock file (default: /run/zfs-tierd.lock)\n", "  --version             show the version of zfs-tierd and OpenZFS\n"} {
		if !strings.Contains(u, want) {
			t.Errorf("general help lacks %q:\n%s", want, u)
		}
	}
	for _, f := range []string{"--now", "--all", "--verbose"} {
		if regexp.MustCompile(regexp.QuoteMeta(f) + `\b[^-]`).MatchString(u) {
			t.Errorf("general help lists command flag %s", f)
		}
	}
}

func TestCommandHelp(t *testing.T) {
	for _, c := range commands {
		for _, args := range [][]string{{c.name, "--help"}, {"-h", c.name}, {c.name, "extra", "--help"}} {
			_, code, done, out, errs := parse(args...)
			if !done || code != 0 || out != c.helpText() || errs != "" {
				t.Errorf("%v: code %d done %v stdout %q stderr %q", args, code, done, out, errs)
			}
		}
	}
	h := findCommand("run-once").helpText()
	for _, want := range []string{"Usage: zfs-tierd run-once [FLAGS]\n",
		"  -v, --verbose       list every file or path\n",
		"  zfs-tierd run-once --now --min-age 2h", "Global flags: zfs-tierd --help. More: zfs-tierd help --guide\n"} {
		if !strings.Contains(h, want) {
			t.Errorf("run-once help lacks %q:\n%s", want, h)
		}
	}
	if h := findCommand("dataset").helpText(); !strings.HasPrefix(h, "Usage: zfs-tierd dataset [FLAGS]\n"+
		"       zfs-tierd dataset add [FLAGS] DATASET ...\n       zfs-tierd dataset remove DATASET ...\n\n") ||
		!strings.Contains(h, "\nSubcommands:\n  add     add datasets, create the config if missing\n") ||
		!strings.HasSuffix(h, "More: zfs-tierd help --guide\n") {
		t.Errorf("dataset help:\n%s", h)
	}
	if h := findCommand("dataset").sub("remove").helpText(); !strings.HasPrefix(h, "Usage: zfs-tierd dataset remove DATASET ...\n\n") ||
		!strings.HasSuffix(h, "More: zfs-tierd help --guide\n") {
		t.Errorf("dataset remove help:\n%s", h)
	}
	if h := findCommand("config").helpText(); !strings.HasPrefix(h, "Usage: zfs-tierd config [FLAGS]\n"+
		"       zfs-tierd config edit\n       zfs-tierd config get [DATASET] KEY\n       zfs-tierd config set [DATASET] KEY VALUE ...\n\n") ||
		!strings.Contains(h, "\nSubcommands:\n  edit  ") {
		t.Errorf("config help:\n%s", h)
	}
	if h := findCommand("check").helpText(); !strings.HasPrefix(h, "Usage: zfs-tierd check [FLAGS]\n") {
		t.Errorf("check help:\n%s", h)
	}
	if h := findCommand("dataset").sub("add").helpText(); !strings.HasPrefix(h, "Usage: zfs-tierd dataset add [FLAGS] DATASET ...\n") ||
		!strings.Contains(h, "\nFlags:\n  --yes  do not ask\n") {
		t.Errorf("dataset add help:\n%s", h)
	}
}

// help COMMAND prints what COMMAND --help prints, subcommands too.
func TestHelpCommand(t *testing.T) {
	for _, c := range allCommands() {
		_, code, done, out, errs := parse(append([]string{"help"}, strings.Fields(c.fullName())...)...)
		if !done || code != 0 || out != c.helpText() || errs != "" {
			t.Errorf("help %s: code %d done %v stderr %q\n%s", c.fullName(), code, done, errs, out)
		}
	}
	if _, _, _, out, _ := parse("--debug", "help", "dataset", "add"); out != findCommand("dataset").sub("add").helpText() {
		t.Errorf("help dataset add:\n%s", out)
	}
}

func TestUsageErrors(t *testing.T) {
	for _, tc := range []struct {
		args      []string
		msg, help string // help: command name, "" = general help
	}{
		{[]string{}, "", ""},
		{[]string{"--debug"}, "zfs-tierd: no command given", ""},
		{[]string{"frob"}, `zfs-tierd: unknown command "frob"`, ""},
		{[]string{"statsu"}, `zfs-tierd: unknown command "statsu"; did you mean status?`, ""},
		{[]string{"comp", "bash"}, `zfs-tierd: unknown command "comp"; did you mean completion?`, ""},
		{[]string{"dataset", "ad", "a/b"}, `zfs-tierd: unknown subcommand "ad" of dataset; did you mean add?`, "dataset"},
		{[]string{"check", "--ful"}, "zfs-tierd: unknown flag --ful; did you mean --full?", "check"},
		{[]string{"check", "--verbos"}, "zfs-tierd: unknown flag --verbos", "check"},
		{[]string{"--verbos"}, "zfs-tierd: unknown flag --verbos; did you mean --verbose?", ""},
		{[]string{"run-once", "--dryrun"}, "zfs-tierd: unknown flag --dryrun; did you mean --dry-run?", "run-once"},
		{[]string{"help", "frob"}, `zfs-tierd: unknown command "frob"`, "help"},
		{[]string{"help", "chek"}, `zfs-tierd: unknown command "chek"; did you mean check?`, "help"},
		{[]string{"help", "--guide", "frob"}, `zfs-tierd: unknown command "frob"`, "help"},
		{[]string{"help", "dataset", "frob"}, `zfs-tierd: unknown subcommand "frob" of dataset (add, remove)`, "help"},
		{[]string{"help", "check", "extra"}, `zfs-tierd: check has no subcommands (got "extra")`, "help"},
		{[]string{"help", "dataset", "add", "x"}, `zfs-tierd: help takes one command (got "dataset add x")`, "help"},
		{[]string{"config", "get"}, "zfs-tierd: config get needs [DATASET] KEY", "config get"},
		{[]string{"config", "get", "schedul"}, `zfs-tierd: unknown key "schedul"; did you mean schedule?`, "config get"},
		{[]string{"config", "get", "rules.min_age"}, "zfs-tierd: rules.min_age is a dataset key: give DATASET first", "config get"},
		{[]string{"config", "get", "tank/a", "schedule"}, "zfs-tierd: schedule is a global key: leave out DATASET", "config get"},
		{[]string{"config", "get", "tank/a", "rules.min_age", "x"}, `zfs-tierd: config get takes [DATASET] KEY (got "tank/a rules.min_age x")`, "config get"},
		{[]string{"check", "help"}, `zfs-tierd: check takes no arguments (got "help")`, "check"},
		{[]string{"help", "--now"}, "zfs-tierd: flag --now is not valid for help", "help"},
		{[]string{"check", "--now"}, "zfs-tierd: flag --now is not valid for check", "check"},
		{[]string{"--now", "check"}, "zfs-tierd: flag --now is not valid for check", "check"},
		{[]string{"recover", "-v"}, "zfs-tierd: flag -v is not valid for recover", "recover"},
		{[]string{"dry-run"}, `zfs-tierd: unknown command "dry-run"`, ""},
		{[]string{"run-once", "--dry-run", "--all"}, "zfs-tierd: flag --all is not valid for run-once", "run-once"},
		{[]string{"config", "--force"}, "zfs-tierd: unknown flag --force", "config"},
		{[]string{"dataset", "add", "--force"}, "zfs-tierd: unknown flag --force", "dataset add"},
		{[]string{"config", "--yes"}, "zfs-tierd: flag --yes is not valid for config", "config"},
		{[]string{"dataset", "remove", "--yes", "a/b"}, "zfs-tierd: flag --yes is not valid for dataset remove", "dataset remove"},
		{[]string{"config", "frob"}, `zfs-tierd: unknown subcommand "frob" of config (edit, get, set)`, "config"},
		{[]string{"config", "add", "a/b"}, `zfs-tierd: unknown subcommand "add" of config (edit, get, set)`, "config"},
		{[]string{"config", "remove", "a/b"}, `zfs-tierd: unknown subcommand "remove" of config (edit, get, set)`, "config"},
		{[]string{"dataset", "frob"}, `zfs-tierd: unknown subcommand "frob" of dataset (add, remove)`, "dataset"},
		{[]string{"dataset", "--yes"}, "zfs-tierd: flag --yes is not valid for dataset", "dataset"},
		{[]string{"config", "set", "schedule"}, "zfs-tierd: config set needs [DATASET] KEY VALUE ...", "config set"},
		{[]string{"config", "set", "batch.max_secs", "5"}, `zfs-tierd: unknown key "batch.max_secs"; did you mean batch.max_seconds?`, "config set"},
		{[]string{"config", "set", "tank/a", "min_age", "7d"}, `zfs-tierd: unknown key "min_age"; did you mean emergency.min_age, rules.min_age?`, "config set"},
		{[]string{"config", "set", "frob", "1"}, `zfs-tierd: unknown key "frob"; global keys: schedule, batch.max_bytes, batch.max_seconds, ` +
			"batch.max_open_ratio, emergency.enabled, emergency.start_at, emergency.stop_at, emergency.min_age, emergency.cooldown, " +
			"rewrite_flags.physical, rewrite_flags.skip_cloned, hooks.before, hooks.after, hooks.timeout, metrics.listen; dataset keys: enabled, ssd_value, rules.min_age, rules.min_size, " +
			"rules.max_size, rules.pinned, rules.snapshot_shared", "config set"},
		{[]string{"config", "set", "schedule", "a", "b"}, "zfs-tierd: schedule takes one value", "config set"},
		{[]string{"config", "set", "tank/a", "enabled"}, "zfs-tierd: enabled takes one value", "config set"},
		{[]string{"dataset", "add"}, "zfs-tierd: dataset add needs DATASET ...", "dataset add"},
		{[]string{"--yes", "dataset", "remove"}, "zfs-tierd: flag --yes is not valid for dataset remove", "dataset remove"},
		{[]string{"run-once", "--recover-interval", "1m"}, "zfs-tierd: flag --recover-interval is not valid for run-once", "run-once"},
		{[]string{"run-once", "--all"}, "zfs-tierd: flag --all is not valid for run-once", "run-once"},
		{[]string{"daemon", "--now"}, "zfs-tierd: flag --now is not valid for daemon", "daemon"},
		{[]string{"daemon", "--recover-interval", "10ms"}, "zfs-tierd: --recover-interval must be at least 1s", "daemon"},
		{[]string{"daemon", "x"}, `zfs-tierd: daemon takes no arguments (got "x")`, "daemon"},
		{[]string{"completion", "--debug", "--verbose", "bash"}, "zfs-tierd: flag --verbose is not valid for completion", "completion"},
		{[]string{"check", "--bogus"}, "zfs-tierd: unknown flag --bogus", "check"},
		{[]string{"--dry-run", "run-once", "--full"}, "zfs-tierd: flag --full is not valid for run-once", "run-once"},
		{[]string{"check", "--dry-run"}, "zfs-tierd: flag --dry-run is not valid for check", "check"},
		{[]string{"--full", "run-once"}, "zfs-tierd: flag --full is not valid for run-once", "run-once"},
		{[]string{"recover", "--full"}, "zfs-tierd: flag --full is not valid for recover", "recover"},
		{[]string{"--bogus"}, "zfs-tierd: unknown flag --bogus", ""},
		{[]string{"check", "extra"}, `zfs-tierd: check takes no arguments (got "extra")`, "check"},
		{[]string{"completion"}, "zfs-tierd: completion needs one shell: bash, zsh, fish", "completion"},
		{[]string{"completion", "tcsh"}, `zfs-tierd: unknown shell "tcsh" (bash, zsh, fish)`, "completion"},
		{[]string{"daemon", "--recover-interval", "x"}, `zfs-tierd: invalid value "x" for --recover-interval DURATION`, "daemon"},
		{[]string{"run-once", "--now=maybe"}, `zfs-tierd: invalid boolean value "maybe" for --now`, "run-once"},
		{[]string{"recover", "--lock"}, "zfs-tierd: flag --lock needs a value: --lock PATH", "recover"},
		{[]string{"move", "--to", "hdd", "--yes", "--dry-run", "/a"}, "zfs-tierd: --yes and --dry-run exclude each other: drop one", "move"},
		{[]string{"run-once", "--json"}, "zfs-tierd: --json needs --dry-run: zfs-tierd run-once --dry-run --json", "run-once"},
		{[]string{"run-once", "--dry-run", "--emergency", "--json"}, "zfs-tierd: --json and --emergency exclude each other: drop one", "run-once"},
		{[]string{"dataset", "add", "--json", "a/b"}, "zfs-tierd: flag --json is not valid for dataset add", "dataset add"},
		{[]string{"--json", "dataset", "remove", "a/b"}, "zfs-tierd: flag --json is not valid for dataset remove", "dataset remove"},
		{[]string{"config", "edit", "--json"}, "zfs-tierd: flag --json is not valid for config edit", "config edit"},
		{[]string{"config", "get", "--json", "schedule"}, "zfs-tierd: flag --json is not valid for config get", "config get"},
		{[]string{"config", "set", "--json", "schedule", "01:00-05:00"}, "zfs-tierd: flag --json is not valid for config set", "config set"},
		{[]string{"move", "--json", "--to", "hdd", "/a"}, "zfs-tierd: flag --json is not valid for move", "move"},
	} {
		_, code, done, out, errs := parse(tc.args...)
		want := usageText()
		if tc.msg != "" {
			want = tc.msg + "\nCommands: dataset config check status explain run-once move pin unpin pins daemon recover completion help\nRun \"zfs-tierd --help\" for more.\n"
			name, sub, _ := strings.Cut(tc.help, " ")
			if c := findCommand(name); c != nil {
				if sub != "" {
					c = c.sub(sub)
				}
				want = tc.msg + "\n" + c.usageBlock() + "Run \"zfs-tierd " + tc.help + " --help\" for more.\n"
			}
		}
		if !done || code != 2 || out != "" || errs != want {
			t.Errorf("%v: code %d done %v stdout %q\nstderr:\n%s\nwant:\n%s", tc.args, code, done, out, errs, want)
		}
	}
}

func TestValidInvocations(t *testing.T) {
	for _, tc := range []struct {
		args []string
		cmd  string
		rest string
	}{
		{[]string{"--config", "c.yaml", "run-once", "--now", "-v", "--lock", "/l"}, "run-once", ""},
		{[]string{"--now", "--lock", "/l", "run-once"}, "run-once", ""},
		{[]string{"dataset", "add", "a/b", "--debug", "c/d"}, "dataset add", "a/b c/d"},
		{[]string{"dataset", "remove", "--", "--odd"}, "dataset remove", "--odd"},
		{[]string{"--yes", "dataset", "add", "a/b"}, "dataset add", "a/b"},
		{[]string{"dataset"}, "dataset", ""},
		{[]string{"config"}, "config", ""},
		{[]string{"dataset", "--json"}, "dataset", ""},
		{[]string{"--json", "config"}, "config", ""},
		{[]string{"check", "--full", "--json"}, "check", ""},
		{[]string{"run-once", "--dry-run", "--verbose", "--log-format", "json"}, "run-once", ""},
		{[]string{"run-once", "--dry-run", "--now", "--emergency", "--min-age", "0"}, "run-once", ""},
		{[]string{"config", "set", "batch.max_seconds", "9"}, "config set", "batch.max_seconds 9"},
		{[]string{"config", "set", "tank/a", "rules.pinned"}, "config set", "tank/a rules.pinned"},
		{[]string{"config", "set", "tank/a", "rules.pinned", "a", "--", "-b"}, "config set", "tank/a rules.pinned a -b"},
		{[]string{"--lock", "/l", "recover"}, "recover", ""},
		{[]string{"recover", "--all"}, "recover", ""},
		{[]string{"daemon", "--lock", "/l", "--recover-interval", "2s"}, "daemon", ""},
		{[]string{"completion", "fish"}, "completion", "fish"},
		{[]string{"check", "--full"}, "check", ""},
		{[]string{"--full", "--state-dir", "/s", "check"}, "check", ""},
		{[]string{"run-once", "--state-dir", "/s"}, "run-once", ""},
		{[]string{"--state-dir", "/s", "daemon"}, "daemon", ""},
		{[]string{"help", "--guide"}, "help", ""},
		{[]string{"--guide", "--debug", "help"}, "help", ""},
		{[]string{"help", "--guide", "move"}, "help", "move"},
		{[]string{"help", "--guide", "dataset", "add"}, "help", "dataset"},
		{[]string{"status", "--json", "--days", "7"}, "status", ""},
		{[]string{"--json", "explain", "/a", "/b"}, "explain", "/a /b"},
		{[]string{"run-once", "--dry-run", "--json", "-v", "--min-age", "2h"}, "run-once", ""},
		{[]string{"config", "get", "schedule"}, "config get", "schedule"},
		{[]string{"config", "get", "/tank/a", "rules.pinned"}, "config get", "/tank/a rules.pinned"},
	} {
		o, code, done, out, errs := parse(tc.args...)
		if done || code != 0 || out != "" || errs != "" || o.cmd.fullName() != tc.cmd || strings.Join(o.args, " ") != tc.rest {
			t.Errorf("%v: done %v code %d cmd %v args %v stderr %q", tc.args, done, code, o.cmd, o.args, errs)
		}
	}
	o, _, _, _, _ := parse("--config", "c.yaml", "run-once", "--now", "-v", "--lock", "/l")
	if o.config != "c.yaml" || !o.now || !o.verbose || o.lock != "/l" {
		t.Errorf("flags not parsed: %+v", o)
	}
	if o, _, _, _, _ := parse("help", "--guide"); !o.guide {
		t.Errorf("--guide not parsed: %+v", o)
	}
	o, _, _, _, _ = parse("check", "--state-dir", "/s", "--full")
	if o.stateDir != "/s" || !o.full {
		t.Errorf("flags not parsed: %+v", o)
	}
}

// SIGTERM cancels the command's context with the signal as its cause
// (stopSignalOf: exit 128 + 15), an interruption for the mover; a second
// signal does not kill the process.
func TestSignalContext(t *testing.T) {
	ctx, stop := signalContext()
	defer stop()
	if _, ok := stopSignalOf(ctx); ok {
		t.Fatal("stopped before any signal")
	}
	for range 2 {
		if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("not cancelled")
	}
	sig, ok := stopSignalOf(ctx)
	if !ok || sig != syscall.SIGTERM || !mover.Interrupted(ctx) || signalName(sig) != "SIGTERM" {
		t.Errorf("signal %v %v, interrupted %v", sig, ok, mover.Interrupted(ctx))
	}
	if !stoppedBy(ctx, errors.New("zdb: signal: terminated")) || stoppedBy(ctx, fmt.Errorf("x: %w", mover.ErrCloseWindow)) ||
		stoppedBy(ctx, &zfs.CmdError{Cmd: "zdb", Err: &zfs.KilledError{Tool: "zdb"}}) ||
		stoppedBy(ctx, &mover.PoolStopError{Pool: "tank", Reason: "I/O error", Failed: true}) {
		t.Error("stoppedBy")
	}
	time.Sleep(100 * time.Millisecond) // the second SIGTERM was caught too
}

// SIGHUP (the SSH connection of run-once/move dropped) stops a command
// like SIGTERM, with a closed window (exit 129); SIGPIPE (a write to a
// closed stdout or stderr) is caught and the write fails with EPIPE
// (see also TestClosedStdout).
func TestSignalContextHangup(t *testing.T) {
	ctx, stop := signalContext()
	defer stop()
	for range 2 {
		if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("not cancelled")
	}
	if sig, ok := stopSignalOf(ctx); !ok || sig != syscall.SIGHUP || signalName(sig) != "SIGHUP" || stoppedExit(ctx, slog.New(slog.DiscardHandler), "run-once", 0) != 129 {
		t.Errorf("signal %v %v", sig, ok)
	}
	time.Sleep(100 * time.Millisecond) // the second SIGHUP was caught too
}

// A write to a closed stdout fails with EPIPE instead of killing the
// process with SIGPIPE: a helper process writes to a pipe without
// reader.
func TestClosedStdout(t *testing.T) {
	if os.Getenv("ZFS_TIERD_TEST_SIGPIPE_HELPER") == "1" {
		ignoreSIGPIPE()
		_, err := fmt.Println("x")
		if errors.Is(err, syscall.EPIPE) {
			os.Exit(7)
		}
		os.Exit(8)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestClosedStdout$")
	cmd.Env = append(os.Environ(), "ZFS_TIERD_TEST_SIGPIPE_HELPER=1")
	cmd.Stdout = w
	err = cmd.Run()
	w.Close()
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 7 {
		t.Fatalf("helper: %v (want exit 7: EPIPE, not killed by SIGPIPE)", err)
	}
}

// A command stopped by a signal exits 128 + the signal, also after it
// logged an ERROR or returned 1: a wrapper tells "stopped" from
// "failed" by the code alone. Without a stop the code stays.
func TestStoppedExit(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	if got := stoppedExit(context.Background(), log, "run-once", 1); got != 1 || logs.Len() != 0 {
		t.Errorf("not stopped: %d\n%s", got, logs.String())
	}
	for _, tc := range []struct {
		code int
		sig  syscall.Signal
		want int
	}{
		{0, syscall.SIGTERM, 143},
		{1, syscall.SIGINT, 130}, // e.g. "stopped before planning", or after an ERROR
		{2, syscall.SIGTERM, 143},
		{1, syscall.SIGHUP, 129},
	} {
		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(stopSignal{tc.sig})
		logs.Reset()
		log.Error("special vdev mirror-2 is DEGRADED")
		if got := stoppedExit(ctx, log, "run-once", tc.code); got != tc.want ||
			!strings.Contains(logs.String(), fmt.Sprintf(`level=WARN msg="stopped by signal" command=run-once signal=%s exit_code=%d`, signalName(tc.sig), tc.want)) {
			t.Errorf("code %d, %v: %d, want %d\n%s", tc.code, tc.sig, got, tc.want, logs.String())
		}
	}
}

// --lock is a global flag: before or after any command, listed only in
// the general help.
func TestLockGlobal(t *testing.T) {
	for _, args := range [][]string{
		{"--lock", "/l", "check"}, {"status", "--lock", "/l"}, {"--lock=/l", "daemon"},
		{"run-once", "--dry-run", "--lock", "/l"}, {"move", "--to", "hdd", "--lock", "/l", "/a"},
		{"explain", "--lock", "/l", "/a"}, {"recover", "--lock", "/l"}, {"--lock", "/l", "dataset"},
	} {
		o, code, done, _, errs := parse(args...)
		if done || code != 0 || o.lock != "/l" {
			t.Errorf("%v: done %v code %d lock %q stderr %q", args, done, code, o.lock, errs)
		}
	}
	if o, _, _, _, _ := parse("check"); o.lock != "/run/zfs-tierd.lock" {
		t.Errorf("default lock %q", o.lock)
	}
	for _, c := range allCommands() {
		if strings.Contains(c.helpText(), "--lock") {
			t.Errorf("%s help lists --lock:\n%s", c.fullName(), c.helpText())
		}
	}
}

// Without root the error names the command and the fix repeats the
// user's own command line under sudo, shell-quoted.
func TestNotRoot(t *testing.T) {
	var b bytes.Buffer
	logNotRoot(slog.New(logx.NewPretty(&b, slog.LevelWarn, false)), "explain", []string{"explain", "/tank/data/my file"})
	want := "error: explain needs root\n  sudo zfs-tierd explain '/tank/data/my file'\n"
	if b.String() != want {
		t.Errorf("got\n%s\nwant\n%s", b.String(), want)
	}
}

// Every flag the command table lists for a command (help, guide page,
// completions) is one the parser takes for it, with a value of its
// completion where it has one.
func TestTableFlagsParse(t *testing.T) {
	sample := map[string]string{"file": "/x", "dir": "/x", "dataset": "tank/a"}
	for _, c := range allCommands() {
		for _, f := range append(slices.Clone(c.flags), globalFlags...) {
			if f.name == "version" {
				continue // prints the version, see TestVersionFlag
			}
			var spellings []string
			for _, s := range []string{"--" + f.name, "-" + f.short} {
				if s == "-" {
					continue
				}
				if f.arg != "" {
					v, ok := sample[f.values]
					if !ok {
						v = strings.Fields(f.values + " X")[0]
					}
					s += "=" + v
				}
				spellings = append(spellings, s)
			}
			for _, s := range spellings {
				args := append(strings.Fields(c.fullName()), s)
				_, _, _, _, errs := parse(args...)
				for _, bad := range []string{"unknown flag", "not valid for", "invalid value", "needs a value", "invalid boolean"} {
					if strings.Contains(errs, bad) {
						t.Errorf("%v: %s", args, strings.SplitN(errs, "\n", 2)[0])
					}
				}
			}
		}
	}
}
