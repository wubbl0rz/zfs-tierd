package logx

import (
	"bytes"
	"log/slog"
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

// A file name with a newline must not split or fake a log line.
func TestPrettyQuotesControl(t *testing.T) {
	var buf bytes.Buffer
	slog.New(NewPretty(&buf, slog.LevelInfo, false)).Warn("skip", "file", "a\nINFO fake", "files", []string{"b\nc"})
	if got := buf.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, `file="a\nINFO fake"`) {
		t.Errorf("got %q", got)
	}
}
