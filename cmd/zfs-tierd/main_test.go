package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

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
	for _, want := range []string{"Usage: zfs-tierd [FLAGS] COMMAND\n", "  run-once    move files to the HDDs now", "--log-format FORMAT",
		"zfs-tierd COMMAND --help"} {
		if !strings.Contains(u, want) {
			t.Errorf("general help lacks %q:\n%s", want, u)
		}
	}
	for _, f := range []string{"--now", "--all", "--lock", "--verbose"} {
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
		"  -v, --verbose       list every file\n", "  --lock PATH         mover lock file (default: /run/zfs-tierd.lock)\n",
		"  zfs-tierd run-once --now --min-age 2h", "Global flags: zfs-tierd --help. More: man zfs-tierd-run-once\n"} {
		if !strings.Contains(h, want) {
			t.Errorf("run-once help lacks %q:\n%s", want, h)
		}
	}
	if h := findCommand("setup").helpText(); !strings.HasPrefix(h, "Usage: zfs-tierd setup [FLAGS] [DATASET ...]\n") {
		t.Errorf("setup help:\n%s", h)
	}
	if h := findCommand("check").helpText(); !strings.HasPrefix(h, "Usage: zfs-tierd check [FLAGS]\n") {
		t.Errorf("check help:\n%s", h)
	}
	if h := findCommand("setup").helpText(); !strings.Contains(h, "\nFlags:\n  --yes  do not ask\n") {
		t.Errorf("setup help lacks --yes:\n%s", h)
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
		{[]string{"help", "frob"}, `zfs-tierd: help takes no arguments (got "frob")`, "help"},
		{[]string{"help", "move"}, `zfs-tierd: help takes no command: run "zfs-tierd move --help"`, "help"},
		{[]string{"help", "--guide", "check"}, `zfs-tierd: help takes no command: run "zfs-tierd check --help"`, "help"},
		{[]string{"check", "help"}, `zfs-tierd: check takes no arguments (got "help")`, "check"},
		{[]string{"help", "--now"}, "zfs-tierd: flag --now is not valid for help", "help"},
		{[]string{"check", "--now"}, "zfs-tierd: flag --now is not valid for check", "check"},
		{[]string{"--now", "check"}, "zfs-tierd: flag --now is not valid for check", "check"},
		{[]string{"recover", "-v"}, "zfs-tierd: flag -v is not valid for recover", "recover"},
		{[]string{"dry-run", "--all"}, "zfs-tierd: flag --all is not valid for dry-run", "dry-run"},
		{[]string{"setup", "--force"}, "zfs-tierd: unknown flag --force", "setup"},
		{[]string{"run-once", "--recover-interval", "1m"}, "zfs-tierd: flag --recover-interval is not valid for run-once", "run-once"},
		{[]string{"run-once", "--all"}, "zfs-tierd: flag --all is not valid for run-once", "run-once"},
		{[]string{"daemon", "--now"}, "zfs-tierd: flag --now is not valid for daemon", "daemon"},
		{[]string{"daemon", "--recover-interval", "10ms"}, "zfs-tierd: --recover-interval must be at least 1s", "daemon"},
		{[]string{"daemon", "x"}, `zfs-tierd: daemon takes no arguments (got "x")`, "daemon"},
		{[]string{"completion", "--debug", "--verbose", "bash"}, "zfs-tierd: flag --verbose is not valid for completion", "completion"},
		{[]string{"check", "--bogus"}, "zfs-tierd: unknown flag --bogus", "check"},
		{[]string{"dry-run", "--full"}, "zfs-tierd: flag --full is not valid for dry-run", "dry-run"},
		{[]string{"--full", "run-once"}, "zfs-tierd: flag --full is not valid for run-once", "run-once"},
		{[]string{"recover", "--full"}, "zfs-tierd: flag --full is not valid for recover", "recover"},
		{[]string{"--bogus"}, "zfs-tierd: unknown flag --bogus", ""},
		{[]string{"check", "extra"}, `zfs-tierd: check takes no arguments (got "extra")`, "check"},
		{[]string{"completion"}, "zfs-tierd: completion needs one shell: bash, zsh, fish", "completion"},
		{[]string{"completion", "tcsh"}, `zfs-tierd: unknown shell "tcsh" (bash, zsh, fish)`, "completion"},
		{[]string{"daemon", "--recover-interval", "x"}, `zfs-tierd: invalid value "x" for --recover-interval DURATION`, "daemon"},
		{[]string{"run-once", "--now=maybe"}, `zfs-tierd: invalid boolean value "maybe" for --now`, "run-once"},
		{[]string{"recover", "--lock"}, "zfs-tierd: flag --lock needs a value: --lock PATH", "recover"},
		{[]string{"move", "--target", "hdd", "--yes", "--dry-run", "/a"}, "zfs-tierd: --yes and --dry-run exclude each other: drop one", "move"},
	} {
		_, code, done, out, errs := parse(tc.args...)
		want := usageText()
		if tc.msg != "" {
			want = tc.msg + "\nCommands: setup check dry-run daemon run-once move recover completion help\nRun \"zfs-tierd --help\" for more.\n"
			if c := findCommand(tc.help); c != nil {
				want = tc.msg + "\n" + c.usageBlock() + "Run \"zfs-tierd " + c.name + " --help\" for more.\n"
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
		{[]string{"setup", "a/b", "--debug", "c/d"}, "setup", "a/b c/d"},
		{[]string{"setup", "--", "--odd"}, "setup", "--odd"},
		{[]string{"dry-run", "--verbose", "--log-format", "json"}, "dry-run", ""},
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
	} {
		o, code, done, out, errs := parse(tc.args...)
		if done || code != 0 || out != "" || errs != "" || o.cmd.name != tc.cmd || strings.Join(o.args, " ") != tc.rest {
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
	if sig, ok := stopSignalOf(ctx); !ok || sig != syscall.SIGHUP || signalName(sig) != "SIGHUP" || stopExitCode(0, sig, false) != 129 {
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

// A real failure wins over a stop: an ERROR logged during the command
// keeps its exit code (at least 1); without one the stop exits 128 +
// the signal.
func TestStopExitCode(t *testing.T) {
	for _, tc := range []struct {
		code   int
		sig    syscall.Signal
		failed bool
		want   int
	}{
		{0, syscall.SIGTERM, false, 143},
		{1, syscall.SIGINT, false, 130}, // e.g. "stopped before planning"
		{0, syscall.SIGTERM, true, 1},
		{1, syscall.SIGINT, true, 1},
		{2, syscall.SIGTERM, true, 2},
	} {
		if got := stopExitCode(tc.code, tc.sig, tc.failed); got != tc.want {
			t.Errorf("stopExitCode(%d, %v, %v) = %d, want %d", tc.code, tc.sig, tc.failed, got, tc.want)
		}
	}

	seen := &atomic.Bool{}
	log := slog.New(errorSeen{slog.NewTextHandler(io.Discard, nil), seen}).With("a", 1).WithGroup("g")
	log.Warn("w")
	log.Info("i")
	if seen.Load() {
		t.Fatal("ERROR seen without one")
	}
	log.Error("e")
	if !seen.Load() {
		t.Fatal("ERROR not seen")
	}
}
