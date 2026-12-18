package mover

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"zfs-tierd/internal/rewrite"
	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/zfs"
)

// A failed file does not fail the others of the batch: each file has its
// own errno (one running program, ETXTBSY, must not fail a whole zfs
// rewrite call of 256 files; ETXTBSY is a skip as open, see
// TestMoveRefusedIsNoFailure).
func TestMovePartialCallFailure(t *testing.T) {
	r := &scriptRunner{zdb: zdbAll(0)}
	p := scriptPlan(t, 4096, 3, t.TempDir())
	busy := p.Abs(&p.Selection.Move[1])
	r.rewrite = func(args []string) error {
		if args[len(args)-1] != busy {
			return nil
		}
		return &zfs.CmdError{Cmd: "zfs rewrite", Err: errors.New("exit status 22"),
			Stderr: "failed to rewrite " + busy + ": Invalid argument"}
	}
	env, _ := scriptEnv(r)
	res, err := env.Move(context.Background(), p, scriptOpt(64<<20))
	if err != nil {
		t.Fatal(err)
	}
	if rw := r.cmds("zfs rewrite"); len(rw) != 3 {
		t.Fatalf("rewrites %q", rw)
	}
	// Moved counts the two good files only.
	if res.Failed != 1 || res.Moved.Files != 2 || res.Moved.Bytes != 8192 || res.MoveFailed.Files != 1 || res.MoveFailed.Bytes != 4096 || res.FailedFiles() != 1 {
		t.Fatalf("moved %+v failed %+v", res.Moved, res.MoveFailed)
	}
	for i, want := range []Action{ActMoved, ActFailed, ActMoved} {
		if res.Files[i].Action != want {
			t.Errorf("file %d: %+v, want %s", i, res.Files[i], want)
		}
	}
}

// A file deleted while the batch runs is skipped (changed), not failed:
// here it is deleted during the rewrite of the
// first file, its own open fails (ENOENT).
func TestMoveVanishedIsNoFailure(t *testing.T) {
	r := &scriptRunner{zdb: zdbAll(0)}
	p := scriptPlan(t, 4096, 3, t.TempDir())
	gone := p.Abs(&p.Selection.Move[2])
	r.rewrite = func(args []string) error {
		if args[len(args)-1] == p.Abs(&p.Selection.Move[0]) {
			if err := os.Remove(gone); err != nil {
				t.Fatal(err)
			}
		}
		return nil
	}
	env, _ := scriptEnv(r)
	res, err := env.Move(context.Background(), p, scriptOpt(64<<20))
	if err != nil {
		t.Fatal(err)
	}
	if res.Failed != 0 || res.FailedFiles() != 0 || res.SkippedChanged != 1 || res.Skipped != 1 {
		t.Fatalf("failed calls %d files %d, changed %d skipped %d", res.Failed, res.FailedFiles(), res.SkippedChanged, res.Skipped)
	}
	if res.Files[2].Action != ActSkip || res.Files[2].Reason != "changed" || res.Files[0].Action != ActMoved {
		t.Fatalf("files %+v", res.Files)
	}
}

// Files zfs rewrite can never process (EDQUOT, EPERM, EACCES, EROFS) are skipped
// with a reason, not failed: the run does not fail every night; a running
// program (ETXTBSY) is skipped as open. One warning per reason; the bytes
// do not count as moved.
func TestMoveRefusedIsNoFailure(t *testing.T) {
	r := &scriptRunner{zdb: zdbAll(0)}
	p := scriptPlan(t, 4096, 7, t.TempDir())
	errs := map[string]string{}
	for i, msg := range []string{"Disk quota exceeded", "Operation not permitted", "Read-only file system", "Text file busy"} {
		errs[p.Abs(&p.Selection.Move[i])] = msg
	}
	errs[p.Abs(&p.Selection.Move[4])] = "Disk quota exceeded"
	errs[p.Abs(&p.Selection.Move[5])] = "Permission denied"
	r.rewrite = func(args []string) error {
		f := args[len(args)-1]
		if msg, ok := errs[f]; ok {
			return &zfs.CmdError{Cmd: "zfs rewrite", Err: errors.New("exit status 1"), Stderr: "failed to rewrite " + f + ": " + msg}
		}
		return nil
	}
	env, logs := scriptEnv(r)
	res, err := env.Move(context.Background(), p, scriptOpt(64<<20))
	if err != nil {
		t.Fatal(err)
	}
	if res.Failed != 0 || res.FailedFiles() != 0 || res.Skipped != 6 || res.Moved.Files != 1 || res.Moved.Bytes != 4096 {
		t.Fatalf("failed %d/%d skipped %d moved %+v", res.Failed, res.FailedFiles(), res.Skipped, res.Moved)
	}
	// The skips by reason word, for the summary of run-once: permission
	// and access_denied are one group.
	if want := map[string]int{"quota full": 2, "no access": 2, "read-only": 1, "open": 1}; !maps.Equal(res.SkippedBy, want) {
		t.Errorf("skipped by %v, want %v", res.SkippedBy, want)
	}
	var got []string
	for _, f := range res.Files {
		got = append(got, string(f.Action)+" "+f.Reason)
	}
	want := []string{"skip quota full", "skip no access", "skip read-only", "skip open", "skip quota full", "skip no access", "moved "}
	if !slices.Equal(got, want) {
		t.Errorf("files %q", got)
	}
	for why, n := range map[Reason]int{SkipQuota: 1, SkipPermission: 1, SkipAccess: 1, SkipReadOnly: 1} {
		if c := strings.Count(logs.String(), refusedMsgs[why]); c != n {
			t.Errorf("%s: %d warnings\n%s", why, c, logs.String())
		}
	}
	if !strings.Contains(logs.String(), "reason=quota_exceeded files=2") {
		t.Errorf("quota warning:\n%s", logs.String())
	}
}

// killedRewriter reports the first file done, then stops like a child
// killed by SIGTERM (the rest is not reached).
type killedRewriter struct{}

func (killedRewriter) Run(_ context.Context, req rewrite.Request) ([]rewrite.Outcome, error) {
	out := make([]rewrite.Outcome, len(req.Files))
	out[0] = rewrite.Outcome{I: 0, Done: true}
	return out, rewrite.ErrKilled
}

// Units the child never reached are neither moved nor failed: they stay
// "stopped" in the file list and out of the moved bytes and the
// decoupled block clones.
func TestMoveCountsOnlyReachedUnits(t *testing.T) {
	r := &scriptRunner{zdb: zdbAll(0)}
	p := scriptPlan(t, 4096, 3, t.TempDir())
	for i := range p.Selection.Move {
		p.Selection.Move[i].Cloned = 4096
	}
	env, _ := scriptEnv(r)
	env.Rewriter = killedRewriter{}
	res, err := env.Move(context.Background(), p, scriptOpt(64<<20))
	if err != nil {
		t.Fatal(err)
	}
	if res.Moved != (Tally{Files: 1, Bytes: 4096}) || res.FailedFiles() != 0 || res.Decoupled != 4096 {
		t.Fatalf("moved %+v failed %d decoupled %d", res.Moved, res.FailedFiles(), res.Decoupled)
	}
	for i, want := range []Action{ActMoved, ActSkip, ActSkip} {
		if res.Files[i].Action != want || i > 0 && res.Files[i].Reason != WhyStopped {
			t.Errorf("file %d: %+v, want %s", i, res.Files[i], want)
		}
	}
}

// A batch whose open-file check is blind (file leases unavailable) is
// not dropped silently: its files are skipped ("unchecked") and the
// dataset fails.
func TestMoveBlindBatchCounts(t *testing.T) {
	r := &scriptRunner{zdb: zdbAll(0)}
	p := scriptPlan(t, 4096, 2, t.TempDir())
	env, _ := scriptEnv(r)
	env.OpenProbe = func(*Plan, map[key]bool) (map[key]bool, error) {
		return nil, &scan.BlindError{Cause: "file leases are not available (x.bin)"}
	}
	res, err := env.Move(context.Background(), p, scriptOpt(64<<20))
	if err != nil {
		t.Fatal(err)
	}
	if res.Blind != 1 || res.Skipped != 2 || res.Moved.Files != 0 || len(r.cmds("zfs rewrite")) != 0 {
		t.Fatalf("blind %d skipped %d moved %+v", res.Blind, res.Skipped, res.Moved)
	}
	for _, o := range res.Files {
		if o.Action != ActSkip || o.Reason != WhyUnchecked {
			t.Errorf("%+v", o)
		}
	}
}

// leasedRewriter is the child for files another process holds a lease
// on (in leased by path): their open fails with EAGAIN, the others are
// rewritten.
type leasedRewriter struct{ leased map[string]bool }

func (l leasedRewriter) Run(_ context.Context, req rewrite.Request) ([]rewrite.Outcome, error) {
	out := make([]rewrite.Outcome, len(req.Files))
	for i, f := range req.Files {
		out[i] = rewrite.Outcome{I: i, Done: true}
		if l.leased[filepath.Join(req.Members[f.Member].Path, f.Rel)] {
			out[i].Op, out[i].Errno = rewrite.OpOpen, syscall.EAGAIN
		}
	}
	return out, nil
}

// A file whose open meets another process's lease (EAGAIN) is skipped as
// open, like a writer, not failed or changed: the run goes on and the
// other files move.
func TestMoveLeasedIsOpen(t *testing.T) {
	r := &scriptRunner{zdb: zdbAll(0)}
	p := scriptPlan(t, 4096, 4, t.TempDir())
	env, _ := scriptEnv(r)
	env.Rewriter = leasedRewriter{map[string]bool{p.Abs(&p.Selection.Move[0]): true, p.Abs(&p.Selection.Move[2]): true}}
	res, err := env.Move(context.Background(), p, scriptOpt(64<<20))
	if err != nil {
		t.Fatal(err)
	}
	if res.Failed != 0 || res.FailedFiles() != 0 || res.SkippedOpen != 2 || res.SkippedChanged != 0 || res.Moved.Files != 2 {
		t.Fatalf("failed %d/%d open %d changed %d moved %+v", res.Failed, res.FailedFiles(), res.SkippedOpen, res.SkippedChanged, res.Moved)
	}
	if want := map[string]int{"open": 2}; !maps.Equal(res.SkippedBy, want) {
		t.Errorf("skipped by %v, want %v", res.SkippedBy, want)
	}
	var got []string
	for _, f := range res.Files {
		got = append(got, string(f.Action)+" "+f.Reason)
	}
	if want := []string{"skip open", "moved ", "skip open", "moved "}; !slices.Equal(got, want) {
		t.Errorf("files %q", got)
	}
}
