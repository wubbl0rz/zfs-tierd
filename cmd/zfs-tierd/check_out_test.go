package main

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"zfs-tierd/internal/check"
	"zfs-tierd/internal/ui"
	"zfs-tierd/internal/zfs"
)

func TestPrintCheck(t *testing.T) {
	useP := true
	r := &check.Report{
		Userland: "2.4.4", Kmod: "2.4.4", RewriteP: &useP,
		Rows: []check.Row{
			{Name: "tiertest", Type: "pool", Special: "mirror", Fill: "2.04M of 2.91G (0%)", Status: "ok"},
			{Name: "tiertest/data", Type: "dataset", SSB: "512K", Filesystems: 2, Status: "warning"},
			{Name: "tiertest/enc", Type: "dataset", SSB: "1M", Status: "warning"},
		},
		Findings: []check.Finding{
			{Level: slog.LevelInfo, Msg: "ZFS version ok"},
			{Level: slog.LevelInfo, Scope: "tiertest", Msg: "note: in a RAIDZ pool the special vdev can never be removed again", Note: true},
			{Level: slog.LevelWarn, Scope: "tiertest/data", Msg: "special_small_blocks is 512K, config says 1M",
				Fix: []string{"zfs set special_small_blocks=1M tiertest/data"}},
			{Level: slog.LevelWarn, Scope: "tiertest/enc", Msg: "locked, skipped",
				Fix: []string{"zfs mount -l tiertest/enc"}},
		},
	}
	var buf bytes.Buffer
	printCheck(ui.New(&buf, &buf, false, false, false), r)
	want := `OpenZFS 2.4.4, zfs rewrite -P

NAME           TYPE     SPECIAL  SSD FILL             SMALL BLOCKS  FILESYSTEMS  STATUS
tiertest       pool     mirror   2.04M of 2.91G (0%)  -                       -  ok
tiertest/data  dataset  -        -                    512K                    2  warning
tiertest/enc   dataset  -        -                    1M                      -  warning

tiertest: note: in a RAIDZ pool the special vdev can never be removed again
tiertest/data: special_small_blocks is 512K, config says 1M
  zfs set special_small_blocks=1M tiertest/data
tiertest/enc: locked, skipped
  zfs mount -l tiertest/enc

2 warnings
files not scanned
  zfs-tierd check --full
`
	if buf.String() != want {
		t.Errorf("got:\n%s\nwant:\n%s", buf.String(), want)
	}
}

// A finding may carry a path or a tool's output: no control character
// reaches the terminal raw, in the text, the scope or a fix.
func TestPrintCheckEscapes(t *testing.T) {
	evil := "d\x1b[2J\r\nerror: fake"
	r := &check.Report{Findings: []check.Finding{
		{Level: slog.LevelWarn, Scope: "tank/" + evil, Msg: "cannot read " + evil, Attrs: []any{"err", evil},
			Fix: []string{"ls " + evil}},
	}}
	var buf bytes.Buffer
	printCheck(ui.New(&buf, &buf, false, false, false), r)
	want := `tank/d\x1b[2J\r\nerror: fake: cannot read d\x1b[2J\r\nerror: fake: d\x1b[2J\r\nerror: fake
  ls d\x1b[2J\r\nerror: fake
`
	if !strings.Contains(buf.String(), want) || strings.ContainsAny(buf.String(), "\x1b\r") {
		t.Errorf("got:\n%q", buf.String())
	}
}

func TestPrintCheckEarlyError(t *testing.T) {
	r := &check.Report{Findings: []check.Finding{
		{Level: slog.LevelError, Msg: "cannot determine ZFS version", Attrs: []any{"err", "exec: zfs not found"}},
	}}
	var buf bytes.Buffer
	printCheck(ui.New(&buf, &buf, false, false, false), r)
	want := "error: cannot determine ZFS version: exec: zfs not found\n\n1 error\n"
	if buf.String() != want {
		t.Errorf("got:\n%q\nwant:\n%q", buf.String(), want)
	}
}

func TestPrintCheckClean(t *testing.T) {
	r := &check.Report{Userland: "2.4.4", Kmod: "2.4.3", FilesScanned: true,
		Rows: []check.Row{{Name: "tank", Type: "pool", Special: "mirror", Fill: "12%", Status: "ok"}}}
	var buf bytes.Buffer
	printCheck(ui.New(&buf, &buf, false, false, false), r)
	want := "OpenZFS 2.4.4 (kernel module 2.4.3)\n\nNAME  TYPE  SPECIAL  SSD FILL  SMALL BLOCKS  FILESYSTEMS  STATUS\ntank  pool  mirror   12%       -                       -  ok\n\neverything ok\n"
	if buf.String() != want {
		t.Errorf("got:\n%q\nwant:\n%q", buf.String(), want)
	}
}

func TestPrintRecovered(t *testing.T) {
	var buf bytes.Buffer
	printRecovered(ui.New(&buf, &buf, false, false, false), []zfs.Recovered{
		{Dataset: "tiertest/data", Journal: zfs.Journal{Value: 1 << 20, Source: zfs.SourceLocal}},
	}, nil, false)
	want := "DATASET        PROPERTY              VALUE  SOURCE\ntiertest/data  special_small_blocks  1M     local\n\n1 window closed\n"
	if buf.String() != want {
		t.Errorf("got:\n%q\nwant:\n%q", buf.String(), want)
	}
	buf.Reset()
	printRecovered(ui.New(&buf, &buf, false, false, false), nil, nil, false)
	if buf.String() != "no open windows\n" {
		t.Errorf("got %q", buf.String())
	}
	buf.Reset()
	// Windows left open: never "no open windows" (chaos 2026-12-18).
	us := []zfs.Unclosed{{OpenWindow: zfs.OpenWindow{Dataset: "tank2/a"}, OtherPool: true, Ours: true},
		{OpenWindow: zfs.OpenWindow{Dataset: "tank/data-r"}, Ours: true},
		{OpenWindow: zfs.OpenWindow{Dataset: "tank/x"}}}
	printRecovered(ui.New(&buf, &buf, false, false, false), nil, us, false)
	if want := "left 2 open windows outside the configured trees\n  zfs-tierd recover --all\nignored 1 window journal\n"; buf.String() != want {
		t.Errorf("got %q", buf.String())
	}
	// An unreadable journal on a configured dataset is an error, not ignored.
	buf.Reset()
	us = []zfs.Unclosed{{OpenWindow: zfs.OpenWindow{Dataset: "tank/data", Raw: "garbage"}, Inside: true, Root: true}}
	printRecovered(ui.New(&buf, &buf, false, false, false), nil, us, false)
	if want := "left 1 open window with an unreadable journal: see the fixes above\n"; buf.String() != want {
		t.Errorf("got %q", buf.String())
	}
	// A value changed while the window was open is kept.
	buf.Reset()
	printRecovered(ui.New(&buf, &buf, false, false, false), []zfs.Recovered{
		{Dataset: "tiertest/data", Journal: zfs.Journal{Value: 1 << 20, Source: zfs.SourceLocal}, Kept: &zfs.Prop{Value: "131072", Source: "local"}},
	}, nil, false)
	if want := "DATASET        PROPERTY              VALUE  SOURCE\ntiertest/data  special_small_blocks  128K   local (kept)\n\n1 window closed\n"; buf.String() != want {
		t.Errorf("got:\n%q\nwant:\n%q", buf.String(), want)
	}
	// A suspended or missing pool: the answer covers the other pools only.
	buf.Reset()
	printRecovered(ui.New(&buf, &buf, false, false, false), nil, nil, true)
	if buf.String() != "no open windows on the readable pools\n" {
		t.Errorf("got %q", buf.String())
	}
}

func TestPrintCheckFlags(t *testing.T) {
	yes, no := true, false
	for _, tc := range []struct {
		p, c *bool
		want string
	}{
		{&yes, &yes, "OpenZFS 2.4.5, zfs rewrite -P -C\n"},
		{&no, &yes, "OpenZFS 2.4.5, zfs rewrite -C\n"},
		{&yes, nil, "OpenZFS 2.4.5, zfs rewrite -P\n"},
		{&no, &no, "OpenZFS 2.4.5, zfs rewrite without -P\n"},
	} {
		var buf bytes.Buffer
		printCheck(ui.New(&buf, &buf, false, false, false), &check.Report{Userland: "2.4.5", Kmod: "2.4.5", RewriteP: tc.p, RewriteC: tc.c})
		if !strings.HasPrefix(buf.String(), tc.want) {
			t.Errorf("got %q, want prefix %q", buf.String(), tc.want)
		}
	}
}
