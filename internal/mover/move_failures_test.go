package mover

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"zfs-tierd/internal/rewrite"
	"zfs-tierd/internal/zfs"
)

// The JSON record of the plan has every key once: a group named "time"
// duplicated the record's timestamp, and most JSON tools keep only the
// last one.
func TestLogPlanJSONKeysUnique(t *testing.T) {
	p := scriptPlan(t, 4096, 2, t.TempDir())
	var buf bytes.Buffer
	env, _ := scriptEnv(&scriptRunner{})
	env.Log = slog.New(slog.NewJSONHandler(&buf, nil))
	env.LogPlan(context.Background(), p)
	found := false
	for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
		var rec map[string]json.RawMessage
		if err := json.Unmarshal(line, &rec); err != nil {
			t.Fatalf("%s: %v", line, err)
		}
		if string(rec["msg"]) != `"plan"` {
			continue
		}
		found = true
		if dup := duplicateKey(t, line); dup != "" {
			t.Errorf("key %q twice in %s", dup, line)
		}
		if _, ok := rec["durations"]; !ok {
			t.Errorf("no durations group: %s", line)
		}
	}
	if !found {
		t.Fatalf("no plan record:\n%s", buf.String())
	}
}

// duplicateKey returns a top-level key of the JSON object line that
// appears twice, "" if none.
func duplicateKey(t *testing.T, line []byte) string {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(line))
	if _, err := dec.Token(); err != nil { // {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			t.Fatal(err)
		}
		k := tok.(string)
		if seen[k] {
			return k
		}
		seen[k] = true
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			t.Fatal(err)
		}
	}
	return ""
}

// dyingRewriter rewrites the first done files of every request, then
// dies with err like a child killed from outside.
type dyingRewriter struct {
	done   int
	err    error
	before func() // if set, called first (e.g. a SIGTERM arriving)
}

func (d dyingRewriter) Run(_ context.Context, req rewrite.Request) ([]rewrite.Outcome, error) {
	if d.before != nil {
		d.before()
	}
	out := make([]rewrite.Outcome, len(req.Files))
	for i := range out {
		if i < d.done {
			out[i] = rewrite.Outcome{I: i, Done: true}
		}
	}
	return out, d.err
}

// A rewrite child killed from outside (kill -9, not the OOM killer): an
// ERROR without the out-of-memory claim, the file in flight fails with
// the kill as cause (not a synthetic "root: no child processes"), the
// files after it are not reached, the dataset fails, and moved counts
// only the file rewritten before.
func TestMoveChildKilled(t *testing.T) {
	r := &scriptRunner{zdb: zdbAll(0)}
	p := scriptPlan(t, 4096, 4, t.TempDir())
	env, logs := scriptEnv(r)
	killed := &zfs.KilledError{Tool: "the rewrite child", Err: errors.New("signal: killed"), OOM: zfs.OOMNo}
	env.Rewriter = dyingRewriter{done: 1, err: fmt.Errorf("rewrite child: %w: ", killed)}
	res, err := env.Move(context.Background(), p, scriptOpt(64<<20))
	if err != nil {
		t.Fatal(err)
	}
	if res.ChildFailed != 1 || res.MoveFailed.Files != 1 || res.FailedFiles() != 1 || res.Moved.Files != 1 || res.Moved.Bytes != 4096 {
		t.Fatalf("child failed %d, failed %+v, moved %+v", res.ChildFailed, res.MoveFailed, res.Moved)
	}
	for i, want := range []Action{ActMoved, ActFailed, ActSkip, ActSkip} {
		if res.Files[i].Action != want {
			t.Errorf("file %d: %+v, want %s", i, res.Files[i], want)
		}
	}
	l := logs.String()
	for _, want := range []string{
		`level=ERROR msg="the rewrite child was killed by SIGKILL from outside (not the OOM killer`,
		`level=WARN msg="zfs rewrite failed" dataset=tank/d files=1 first="[f1.bin: not finished: the rewrite child was killed by SIGKILL from outside`,
		`msg="mover done" dataset=tank/d moved.files=1 `,
	} {
		if !strings.Contains(l, want) {
			t.Errorf("log lacks %q:\n%s", want, l)
		}
	}
	for _, bad := range []string{"no child processes", "root:", "most likely out of memory", "hint="} {
		if strings.Contains(l, bad) {
			t.Errorf("log has %q:\n%s", bad, l)
		}
	}
}

// ENOSPC on the HDDs stops the pool for the night: no further window
// after the batch that hit it, the rest of that batch is not tried, the
// run fails.
func TestMoveNoSpaceStopsPool(t *testing.T) {
	r := &scriptRunner{zdb: zdbAll(0), rewrite: func(args []string) error {
		return &zfs.CmdError{Cmd: "zfs rewrite", Err: errors.New("exit status 28"), Stderr: "failed to rewrite " + args[len(args)-1] + ": No space left on device"}
	}}
	p := scriptPlan(t, 1<<20, 6, t.TempDir())
	env, logs := scriptEnv(r)
	res, err := env.Move(context.Background(), p, scriptOpt(2<<20)) // 2 files per batch
	var ps *PoolStopError
	if !errors.As(err, &ps) || !ps.Failed || ps.Reason != ReasonNoSpace || res.Stopped != ReasonNoSpace {
		t.Fatalf("err %v stopped %q", err, res.Stopped)
	}
	if rw := r.cmds("zfs rewrite"); len(rw) != 1 || len(res.Windows) != 1 {
		t.Fatalf("rewrites %q windows %d", rw, len(res.Windows))
	}
	if res.MoveFailed.Files != 1 || res.FailedFiles() != 1 || res.Moved.Files != 0 || res.Corrected.Files != 0 {
		t.Fatalf("failed %+v moved %+v", res.MoveFailed, res.Moved)
	}
	if !strings.Contains(logs.String(), `level=ERROR msg="the pool is full (zfs rewrite: no space left on device), no more work on this pool tonight" dataset=tank/d err="f0.bin: no space left on device"`) {
		t.Errorf("log:\n%s", logs.String())
	}
	if last := r.calls[len(r.calls)-1]; last != "zfs inherit zfs-tierd:window tank/d" {
		t.Fatalf("window not closed last: %q", r.calls)
	}
}

// A run stopped by SIGTERM while the child rewrites: no ERROR, the file
// in flight is neither moved nor failed.
func TestMoveInterruptedNoError(t *testing.T) {
	r := &scriptRunner{zdb: zdbAll(0)}
	p := scriptPlan(t, 4096, 3, t.TempDir())
	env, logs := scriptEnv(r)
	ctx, cancel := context.WithCancelCause(context.Background())
	r.rewrite = func([]string) error {
		cancel(errors.New("terminated signal received"))
		return nil
	}
	res, err := env.Move(ctx, p, scriptOpt(64<<20))
	if err != nil {
		t.Fatal(err)
	}
	if res.Stopped != "interrupted" || res.FailedFiles() != 0 || res.ChildFailed != 0 || res.Failed != 0 {
		t.Fatalf("stopped %q failed %d child %d", res.Stopped, res.FailedFiles(), res.ChildFailed)
	}
	l := logs.String()
	if strings.Contains(l, "level=ERROR") || strings.Contains(l, "level=WARN") {
		t.Errorf("interruption logged as a problem:\n%s", l)
	}
	if !strings.Contains(l, `level=INFO msg="zfs rewrite stopped: run interrupted" reason="terminated signal received"`) {
		t.Errorf("log:\n%s", l)
	}
}

// An OOM kill stays an ERROR when the run is being stopped at the same
// time (systemd's OOMPolicy=stop sends SIGTERM right after the kill).
func TestMoveChildKilledWhileStopping(t *testing.T) {
	r := &scriptRunner{zdb: zdbAll(0)}
	p := scriptPlan(t, 4096, 2, t.TempDir())
	env, logs := scriptEnv(r)
	killed := &zfs.KilledError{Tool: "the rewrite child", Err: errors.New("signal: killed"), OOM: zfs.OOMYes}
	ctx, cancel := context.WithCancelCause(context.Background())
	env.Rewriter = dyingRewriter{err: fmt.Errorf("rewrite child: %w: ", killed),
		before: func() { cancel(errors.New("terminated signal received")) }}
	res, _ := env.Move(ctx, p, scriptOpt(64<<20))
	if res.ChildFailed != 1 || res.FailedFiles() != 1 {
		t.Errorf("child failed %d, failed files %d", res.ChildFailed, res.FailedFiles())
	}
	if !strings.Contains(logs.String(), `level=ERROR msg="the rewrite child was killed by the OOM killer`) {
		t.Errorf("log:\n%s", logs.String())
	}
}
