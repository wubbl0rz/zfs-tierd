package logx

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestPretty(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(NewPretty(&buf, slog.LevelInfo, false))
	log.Info("ZFS version ok", "userland", "zfs-2.4.4", "kmod", "zfs-kmod-2.4.4")
	log.With("dataset", "tank/a").Warn("dataset is locked", "note", "two words")
	log.Error("special_small_blocks differs", "scope", "tank/b", "fix", "zfs set special_small_blocks=1048576 tank/b")
	log.Debug("hidden")
	log.WithGroup("g").Info("grouped", "k", 1)
	want := `ZFS version ok  userland=zfs-2.4.4 kmod=zfs-kmod-2.4.4
warning: tank/a: dataset is locked  note="two words"
error: tank/b: special_small_blocks differs
  zfs set special_small_blocks=1048576 tank/b
grouped  g.k=1
`
	if buf.String() != want {
		t.Fatalf("got\n%s\nwant\n%s", buf.String(), want)
	}
}

func TestPrettyColor(t *testing.T) {
	var buf bytes.Buffer
	slog.New(NewPretty(&buf, slog.LevelDebug, true)).Error("boom")
	if !strings.Contains(buf.String(), "\x1b[31m") {
		t.Fatalf("no color: %q", buf.String())
	}
}

func TestUnknownFormat(t *testing.T) {
	if _, err := New(nil, "fancy", slog.LevelInfo); err == nil {
		t.Fatal("accepted")
	}
}

func TestPrettyGroups(t *testing.T) {
	var buf bytes.Buffer
	slog.New(NewPretty(&buf, slog.LevelInfo, false)).Info("plan", "dataset", "tank/a", "already_on_hdd", 1,
		slog.Group("move", "files", 4, "bytes", "309.0 MiB"),
		slog.Group("skipped"), // empty: no line
		slog.Group("durations", "inventory", "1s", slog.Group("inner", "x", 1)))
	want := `tank/a: plan  already_on_hdd=1
  move       files=4 bytes="309.0 MiB"
  durations  inventory=1s inner.x=1
`
	if buf.String() != want {
		t.Fatalf("got\n%s\nwant\n%s", buf.String(), want)
	}
}

func TestPrettyWithTime(t *testing.T) {
	var b strings.Builder
	log := slog.New(NewPretty(&b, slog.LevelInfo, false).WithTime(time.TimeOnly))
	log.Info("run finished", "failed_datasets", 0)
	if !regexp.MustCompile(`^\d\d:\d\d:\d\d run finished  failed_datasets=0\n$`).MatchString(b.String()) {
		t.Errorf("got %q", b.String())
	}
}

// run= is left out of a command's output (the user knows what they ran)
// and kept in the daemon's, which has a time and several kinds of runs.
func TestPrettyRunKey(t *testing.T) {
	var b strings.Builder
	slog.New(NewPretty(&b, slog.LevelInfo, false)).With(RunKey, "manual").Warn("careful", "dataset", "tank/a", "n", 1)
	if b.String() != "warning: tank/a: careful  n=1\n" {
		t.Errorf("command: got %q", b.String())
	}
	b.Reset()
	slog.New(NewPretty(&b, slog.LevelInfo, false).WithTime(time.TimeOnly)).With(RunKey, "emergency").Warn("careful", "n", 1)
	if !regexp.MustCompile(`^\d\d:\d\d:\d\d warning: careful  run=emergency n=1\n$`).MatchString(b.String()) {
		t.Errorf("daemon: got %q", b.String())
	}
}

// A file name with a newline must not split or fake a log line.
func TestPrettyQuotesControl(t *testing.T) {
	var buf bytes.Buffer
	slog.New(NewPretty(&buf, slog.LevelInfo, false)).Warn("skip", "file", "a\nINFO fake", "files", []string{"b\nc"})
	if got := buf.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, `file="a\nINFO fake"`) {
		t.Errorf("got %q", got)
	}
}

// Untrusted text in the message, the scope or a fix (a symlink target,
// a hook's output) must not reach the terminal raw: no escape sequence,
// no carriage return, no forged line. The text and JSON handlers
// (journald, --log-format) escape it themselves.
func TestPrettyEscapesMessage(t *testing.T) {
	evil := "x\x1b[2J\x1b]0;owned\a\r\u009b31m\x7f\nerror: fake line"
	var buf bytes.Buffer
	slog.New(NewPretty(&buf, slog.LevelInfo, false)).Error("symlink to "+evil, "dataset", "tank/"+evil, "fix", "rm "+evil)
	got := buf.String()
	if strings.ContainsFunc(strings.TrimSuffix(strings.ReplaceAll(got, "\n  ", ""), "\n"), func(r rune) bool { return r < ' ' || r >= 0x7f && r <= 0x9f }) ||
		strings.Count(got, "\n") != 2 || !strings.Contains(got, `symlink to x\x1b[2J\x1b]0;owned\a\r\u009b31m\x7f\nerror: fake line`) {
		t.Errorf("pretty: %q", got)
	}
	for _, format := range []string{Text, JSON} {
		f, err := os.CreateTemp(t.TempDir(), "log")
		if err != nil {
			t.Fatal(err)
		}
		log, err := New(f, format, slog.LevelInfo)
		if err != nil {
			t.Fatal(err)
		}
		log.Error("symlink to "+evil, "dataset", "tank/"+evil, "fix", "rm "+evil)
		b, _ := os.ReadFile(f.Name())
		if strings.ContainsAny(strings.TrimSuffix(string(b), "\n"), "\x1b\r\a\n") {
			t.Errorf("%s: %q", format, b)
		}
	}
}

type detailedErr struct{}

func (detailedErr) Error() string { return "zfs: no such pool" }
func (detailedErr) LogDetails() []slog.Attr {
	return []slog.Attr{slog.String("command", "zpool sync tank"), slog.String("exit", "1")}
}

// The details of an error attribute, wrapped or not, are logged at
// debug level only, in every format; "open_err" gets "open_command",
// "cause" "cause_command".
func TestErrorDetails(t *testing.T) {
	err := fmt.Errorf("sync: %w", detailedErr{})
	for _, tc := range []struct {
		name  string
		h     func(*bytes.Buffer, slog.Level) slog.Handler
		quiet string
		debug string
	}{
		{"pretty", func(b *bytes.Buffer, l slog.Level) slog.Handler { return NewPretty(b, l, false) },
			`warning: failed  err="sync: zfs: no such pool" open_err="zfs: no such pool" cause="zfs: no such pool"`,
			`warning: failed  err="sync: zfs: no such pool" open_err="zfs: no such pool" cause="zfs: no such pool" command="zpool sync tank" exit=1 open_command="zpool sync tank" open_exit=1 cause_command="zpool sync tank" cause_exit=1`},
		{"text", func(b *bytes.Buffer, l slog.Level) slog.Handler {
			return detailHandler{slog.NewTextHandler(b, &slog.HandlerOptions{Level: l, ReplaceAttr: dropTime})}
		},
			`level=WARN msg=failed err="sync: zfs: no such pool" open_err="zfs: no such pool" cause="zfs: no such pool"`,
			`level=WARN msg=failed err="sync: zfs: no such pool" open_err="zfs: no such pool" cause="zfs: no such pool" command="zpool sync tank" exit=1 open_command="zpool sync tank" open_exit=1 cause_command="zpool sync tank" cause_exit=1`},
		{"json", func(b *bytes.Buffer, l slog.Level) slog.Handler {
			return detailHandler{slog.NewJSONHandler(b, &slog.HandlerOptions{Level: l, ReplaceAttr: dropTime})}
		},
			`{"level":"WARN","msg":"failed","err":"sync: zfs: no such pool","open_err":"zfs: no such pool","cause":"zfs: no such pool"}`,
			`{"level":"WARN","msg":"failed","err":"sync: zfs: no such pool","open_err":"zfs: no such pool","cause":"zfs: no such pool","command":"zpool sync tank","exit":"1","open_command":"zpool sync tank","open_exit":"1","cause_command":"zpool sync tank","cause_exit":"1"}`},
	} {
		for _, l := range []slog.Level{slog.LevelInfo, slog.LevelDebug} {
			var buf bytes.Buffer
			slog.New(tc.h(&buf, l)).Warn("failed", "err", err, "open_err", detailedErr{}, "cause", detailedErr{})
			want := tc.quiet
			if l == slog.LevelDebug {
				want = tc.debug
			}
			if got := strings.TrimSuffix(buf.String(), "\n"); got != want {
				t.Errorf("%s at %v:\n got %s\nwant %s", tc.name, l, got, want)
			}
		}
	}
}

// New adds the details in the text and JSON formats.
func TestNewErrorDetails(t *testing.T) {
	for _, format := range []string{Auto, Text, JSON} {
		f, err := os.CreateTemp(t.TempDir(), "log")
		if err != nil {
			t.Fatal(err)
		}
		log, err := New(f, format, slog.LevelDebug)
		if err != nil {
			t.Fatal(err)
		}
		log.Warn("failed", "err", detailedErr{})
		f.Close()
		if b, _ := os.ReadFile(f.Name()); !strings.Contains(string(b), "zpool sync tank") {
			t.Errorf("%s: no details: %s", format, b)
		}
	}
}
