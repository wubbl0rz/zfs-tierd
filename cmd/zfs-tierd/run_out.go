package main

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/ui"
)

// dsRow is the summary of one dataset in run-once, with and without --dry-run.
type dsRow struct {
	Name    string
	Status  string
	Numbers bool // planned or run: the number columns are filled
	Files   int
	Bytes   uint64
	Correct int
	Skipped int
	// Metadata: skipped files whose data lies in the metadata
	// (in_metadata), counted in Skipped.
	Metadata int
	Windows  int
	Duration time.Duration
	// Filesystems is the number of filesystems of the tree the run
	// processed; Skipped members are listed in verbose mode.
	Filesystems    int
	SkippedMembers []mover.SkippedMember
	Outcomes       []mover.FileOutcome // verbose only
}

// report prints the dataset table of run-once: dry run (run=false) or real run.
// Each row appears as soon as its dataset is done; with --verbose the
// file tables come first and the summary table at the end.
type report struct {
	out      *ui.Out
	run      bool
	table    *ui.Table
	deferred [][]string
	files    int
	bytes    uint64
	correct  int
	metadata int
}

func newReport(out *ui.Out, cfg *config.Config, run bool) *report {
	w := 0
	for _, d := range cfg.Datasets {
		w = max(w, len(d.Name))
	}
	cols := []ui.Col{
		{Name: "DATASET", Width: w},
		{Name: "FILES", Width: 5, Right: true},
		{Name: "SIZE", Width: 9, Right: true},
		{Name: "CORRECT", Right: true},
		{Name: "SKIPPED", Right: true},
	}
	if run {
		cols = append(cols, ui.Col{Name: "WINDOWS", Right: true}, ui.Col{Name: "DURATION", Width: 8})
	}
	cols = append(cols, ui.Col{Name: "FILESYSTEMS", Right: true}, ui.Col{Name: "STATUS"})
	return &report{out: out, run: run, table: out.NewTable(cols...)}
}

func count(n int) string {
	if n == 0 {
		return ""
	}
	return strconv.Itoa(n)
}

func size(n uint64) string {
	if n == 0 {
		return ""
	}
	return mover.HumanBytes(n)
}

// showProgress sets the progress line; out may be nil (slog mode).
func showProgress(out *ui.Out, s string) {
	if out != nil {
		out.Progress(s)
	}
}

// add prints (or, with --verbose, keeps) the row of one dataset. A nil
// report (slog mode) does nothing.
func (r *report) add(d dsRow) {
	if r == nil {
		return
	}
	r.out.Progress("")
	cells := []string{d.Name, "", "", "", ""}
	if d.Numbers {
		cells = []string{d.Name, count(d.Files), size(d.Bytes), count(d.Correct), count(d.Skipped)}
		r.files += d.Files
		r.bytes += d.Bytes
		r.correct += d.Correct
		r.metadata += d.Metadata
	}
	if r.run {
		if d.Numbers {
			cells = append(cells, count(d.Windows), compactDuration(d.Duration))
		} else {
			cells = append(cells, "", "")
		}
	}
	cells = append(cells, count(d.Filesystems), d.Status)
	if !r.out.Verbose() {
		r.table.Row(cells...)
		return
	}
	r.deferred = append(r.deferred, cells)
	if d.Numbers {
		r.out.Println(r.out.Bold(d.Name))
		for _, sk := range d.SkippedMembers {
			r.out.Println(r.out.Dim(fmt.Sprintf("member %s skipped: %s", sk.Name, sk.Reason)))
		}
		r.fileTable(d.Outcomes)
		r.out.Println("")
	}
}

var actionOrder = map[mover.Action]int{
	mover.ActMove: 0, mover.ActMoved: 0, mover.ActFailed: 1, mover.ActCorrect: 2, mover.ActCorrected: 2, mover.ActSkip: 3,
}

func (r *report) fileTable(list []mover.FileOutcome) {
	if len(list) == 0 {
		r.out.Println(r.out.Dim("no files with blocks on the SSD"))
		return
	}
	list = append([]mover.FileOutcome(nil), list...)
	sort.SliceStable(list, func(i, j int) bool {
		if a, b := actionOrder[list[i].Action], actionOrder[list[j].Action]; a != b {
			return a < b
		}
		return list[i].Rel < list[j].Rel
	})
	// The mover lists each file once (Result.Files).
	rows := make([][]string, 0, len(list))
	for _, o := range list {
		rows = append(rows, []string{string(o.Action), o.Rel, mover.HumanBytes(uint64(o.Size)), size(o.SSD), o.Reason})
	}
	r.out.NewTable(
		ui.Col{Name: "ACTION"}, ui.Col{Name: "FILE"}, ui.Col{Name: "SIZE", Right: true},
		ui.Col{Name: "SSD", Right: true}, ui.Col{Name: "REASON"},
	).Rows(rows)
}

// finish prints the deferred rows (verbose) and the closing line.
func (r *report) finish(elapsed time.Duration) {
	if r == nil {
		return
	}
	r.out.Progress("")
	for _, c := range r.deferred {
		r.table.Row(c...)
	}
	r.out.Println("")
	r.out.Println(r.summary(elapsed))
	if r.metadata > 0 {
		r.out.Println(metadataNote(r.metadata))
	}
}

// metadataNote explains the files skipped as in_metadata: without it a
// dataset of tiny files looks like one the mover overlooked.
func metadataNote(n int) string {
	verb := "stay"
	if n == 1 {
		verb = "stays"
	}
	return fmt.Sprintf("%s %s on the SSD: too small to move (data stored in metadata)", ui.Plural(n, "file"), verb)
}

func (r *report) summary(elapsed time.Duration) string {
	if !r.run {
		switch {
		case r.files > 0 && r.correct > 0:
			return fmt.Sprintf("would move %s, %s, correct %s", ui.Plural(r.files, "file"), mover.HumanBytes(r.bytes), ui.Plural(r.correct, "file"))
		case r.files > 0:
			return fmt.Sprintf("would move %s, %s", ui.Plural(r.files, "file"), mover.HumanBytes(r.bytes))
		case r.correct > 0:
			return "nothing to move, would correct " + ui.Plural(r.correct, "file")
		}
		return "nothing to move"
	}
	s := "nothing to move"
	if r.files > 0 {
		s = fmt.Sprintf("moved %s, %s in %s", ui.Plural(r.files, "file"), mover.HumanBytes(r.bytes), compactDuration(elapsed))
	}
	if r.correct > 0 {
		s += ", corrected " + ui.Plural(r.correct, "file")
	}
	return s
}

// compactDuration formats d as "41s", "2m04s" or "1h02m".
func compactDuration(d time.Duration) string {
	d = d.Round(time.Second)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	}
	return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
}

// progressLine is the live line while a dataset is moved, e.g.
// "tiertest/data  412.0 MiB / 1.5 GiB  27%  window 12  eta 0:29".
func progressLine(name string, p mover.Progress, elapsed time.Duration) string {
	s := fmt.Sprintf("%s  %s / %s", name, mover.HumanBytes(p.Done), mover.HumanBytes(p.Total))
	if p.Total > 0 {
		s += fmt.Sprintf("  %d%%", min(p.Done*100/p.Total, 100))
	}
	if p.Windows > 0 {
		s += fmt.Sprintf("  window %d", p.Windows)
	}
	if p.Done > 0 && p.Done < p.Total && elapsed > 0 {
		rest := time.Duration(float64(elapsed) * float64(p.Total-p.Done) / float64(p.Done))
		s += "  eta " + clock(rest)
	}
	return s
}

// clock formats d as "0:29" or "1:02:03".
func clock(d time.Duration) string {
	sec := int(d.Round(time.Second).Seconds())
	if sec >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", sec/3600, sec/60%60, sec%60)
	}
	return fmt.Sprintf("%d:%02d", sec/60, sec%60)
}

// minLevel drops records below min; used to hide warnings that the human
// output reports itself.
type minLevel struct {
	slog.Handler
	min slog.Level
}

func (h minLevel) Enabled(ctx context.Context, l slog.Level) bool {
	return l >= h.min && h.Handler.Enabled(ctx, l)
}

func (h minLevel) WithAttrs(as []slog.Attr) slog.Handler {
	return minLevel{h.Handler.WithAttrs(as), h.min}
}

func (h minLevel) WithGroup(name string) slog.Handler {
	return minLevel{h.Handler.WithGroup(name), h.min}
}
