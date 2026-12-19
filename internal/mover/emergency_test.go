package mover

import (
	"context"
	"reflect"
	"testing"
	"time"
)

// The emergency run takes the oldest files (scan.File.Age) first up to
// its budget, which the plans of the run share; the rest is skipped with
// emergency_budget, and pinned corrections from the inventory are left
// out.
func TestEmergencyCut(t *testing.T) {
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	mk := func(ino uint64, ageDays int, bytes uint64) Candidate {
		c := Candidate{Ino: ino, Rel: "f", Bytes: bytes, OnSSD: bytes}
		// ctime order is the reverse of the age order (mv, chmod): the
		// cut must sort by age.
		c.SetTimes(base.Add(-time.Duration(ageDays)*24*time.Hour), base.Add(time.Duration(ageDays)*24*time.Hour))
		return c
	}
	p := &Plan{Selection: Selection{Skipped: map[Reason]*Tally{},
		Move:    []Candidate{mk(1, 1, 10*M), mk(2, 5, 10*M), mk(3, 3, 10*M), mk(4, 4, 10*M)},
		Correct: []Candidate{{Ino: 9, Why: SkipPinned}}}}
	em := &Emergency{Budget: 25 * M}
	p.emergencyCut(em, true)
	var got []uint64
	for _, c := range p.Selection.Move {
		got = append(got, c.Ino)
	}
	// Oldest first: 2 (5 days), 4, 3 – the third crosses the budget and
	// is still taken; 1 is cut.
	if !reflect.DeepEqual(got, []uint64{2, 4, 3}) || em.Budget != 0 {
		t.Fatalf("kept %v budget %d", got, em.Budget)
	}
	if p.Selection.Correct != nil {
		t.Errorf("corrections kept: %+v", p.Selection.Correct)
	}
	if tl := p.Selection.SkippedTally(SkipBudget); tl.Files != 1 || tl.Bytes != 10*M ||
		len(p.Selection.SkippedFiles) != 1 || p.Selection.SkippedFiles[0].Reason != "budget" {
		t.Errorf("skipped %+v %+v", tl, p.Selection.SkippedFiles)
	}
	// The next plan of the run gets what is left: nothing.
	p2 := &Plan{Selection: Selection{Skipped: map[Reason]*Tally{}, Move: []Candidate{mk(5, 9, M)}}}
	p2.emergencyCut(em, false)
	if len(p2.Selection.Move) != 0 {
		t.Errorf("budget used up: %+v", p2.Selection.Move)
	}
}

// Options.Enough ends the batches early; the correction run still runs.
func TestMoveEnough(t *testing.T) {
	r := &scriptRunner{zdb: zdbAll(0)}
	p := scriptPlan(t, 4096, 6, t.TempDir())
	env, _ := scriptEnv(r)
	opt := scriptOpt(8192) // two files per batch
	var calls []uint64
	opt.Enough = func(_ context.Context, pr Progress) string {
		calls = append(calls, pr.Done)
		if len(calls) == 2 {
			return "fill below stop_at"
		}
		return ""
	}
	res, err := env.Move(context.Background(), p, opt)
	if err != nil {
		t.Fatal(err)
	}
	if res.Enough != "fill below stop_at" || res.Stopped != "" || res.Moved.Files != 4 || len(res.Windows) != 2 ||
		!reflect.DeepEqual(calls, []uint64{8192, 16384}) {
		t.Fatalf("enough %q stopped %q moved %+v windows %d calls %v", res.Enough, res.Stopped, res.Moved, len(res.Windows), calls)
	}
	// Not called after the last batch.
	calls = nil
	p = scriptPlan(t, 4096, 2, t.TempDir())
	opt.Enough = func(_ context.Context, pr Progress) string { calls = append(calls, pr.Done); return "" }
	if res, err := env.Move(context.Background(), p, opt); err != nil || res.Moved.Files != 2 || len(calls) != 0 {
		t.Fatalf("one batch: moved %+v calls %v err %v", res.Moved, calls, err)
	}
}
