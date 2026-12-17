package zfs

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"zfs-tierd/internal/logx"
)

// A failed tool reads as "TOOL: STDERR"; the command line and exit
// status are details for --debug. Without stderr, or killed, the text
// keeps the command and the cause.
func TestCmdErrorText(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name, script string
		ctx          context.Context
		want         string
		exit         string
	}{
		{"stderr", `echo "cannot open 'tank/x': dataset does not exist" >&2; exit 1`, nil,
			"sh: cannot open 'tank/x': dataset does not exist", "1"},
		{"multi-line", `printf 'first\n\n  second  \n' >&2; exit 2`, nil,
			"sh: first; second", "2"},
		{"names itself", `echo "sh: no such pool" >&2; exit 1`, nil,
			"sh: no such pool", "1"},
		{"no stderr", `exit 3`, nil,
			"sh -c exit 3: exit status 3", "3"},
		{"signalled", `echo dying >&2; kill -TERM $$`, nil,
			"sh -c echo dying >&2; kill -TERM $$: signal: terminated: dying", "signal: terminated"},
		{"not started", `exit 0`, cancelled,
			"sh -c exit 0: context canceled", "context canceled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tc.ctx
			if ctx == nil {
				ctx = context.Background()
			}
			_, err := ExecRunner{}.Run(ctx, "sh", "-c", tc.script)
			var ce *CmdError
			if !errors.As(err, &ce) {
				t.Fatalf("not a CmdError: %T %v", err, err)
			}
			if err.Error() != tc.want {
				t.Errorf("text %q, want %q", err.Error(), tc.want)
			}
			d := ce.LogDetails()
			if len(d) != 2 || d[0].String() != "command=sh -c "+tc.script || d[1].String() != "exit="+tc.exit {
				t.Errorf("details %v", d)
			}
		})
	}
}

// Wrapped in an error attribute, a CmdError's command and exit status
// are logged at debug level only.
func TestCmdErrorLogged(t *testing.T) {
	var _ logx.Detailer = (*CmdError)(nil)
	ce := &CmdError{Cmd: "zfs get -j tank/x", Err: errors.New("exit status 1"), Stderr: "cannot open 'tank/x': dataset does not exist"}
	for _, debug := range []bool{false, true} {
		var buf bytes.Buffer
		lvl := slog.LevelWarn
		if debug {
			lvl = slog.LevelDebug
		}
		slog.New(logx.NewPretty(&buf, lvl, false)).Error("dataset cannot be planned", "dataset", "tank/x", "err", ce)
		want := `error: tank/x: dataset cannot be planned  err="zfs: cannot open 'tank/x': dataset does not exist"`
		if debug {
			want += ` command="zfs get -j tank/x" exit=1`
		}
		if got := strings.TrimSuffix(buf.String(), "\n"); got != want {
			t.Errorf("debug %v:\n got %s\nwant %s", debug, got, want)
		}
	}
}
