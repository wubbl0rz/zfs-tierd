package main

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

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
	// Skips splits Skipped by reason (mover.Reason.Word).
	Skips    map[string]int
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
	skips    map[string]int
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
		for why, n := range d.Skips {
			if r.skips == nil {
				r.skips = map[string]int{}
			}
			r.skips[why] += n
		}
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
	if s := skipsNote(r.skips); s != "" {
		r.out.Println(s)
	}
}

// skipsNote groups the skipped files by reason, most first, e.g.
// "skipped: 101 young, 2 in metadata (too small to move)": without it a
// dataset of tiny files looks like one the mover overlooked. "" if none.
func skipsNote(skips map[string]int) string {
	whys := make([]string, 0, len(skips))
	for why, n := range skips {
		if n > 0 {
			whys = append(whys, why)
		}
	}
	if len(whys) == 0 {
		return ""
	}
	sort.Slice(whys, func(i, j int) bool {
		if a, b := skips[whys[i]], skips[whys[j]]; a != b {
			return a > b
		}
		return whys[i] < whys[j]
	})
	parts := make([]string, len(whys))
	for i, why := range whys {
		parts[i] = fmt.Sprintf("%d %s", skips[why], why)
		if why == mover.SkipInMetadata.Word() {
			parts[i] += " (too small to move)"
		}
	}
	return "skipped: " + strings.Join(parts, ", ")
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

// runTotal is the progress of a whole run over its datasets, in order:
// per dataset an estimate (approx), its plan's total while it moves, and
// what it moved once done. nil (a run of one dataset, the emergency run)
// shows only the dataset's own progress.
type runTotal struct {
	names  []string
	bytes  []uint64
	approx []bool
	moved  uint64    // by the datasets done
	start  time.Time // the first dataset began moving
}

// newRunTotal returns the total of a run over names; nil for fewer than
// two datasets.
func newRunTotal(names []string) *runTotal {
	if len(names) < 2 {
		return nil
	}
	return &runTotal{names: names, bytes: make([]uint64, len(names)), approx: make([]bool, len(names))}
}

func (t *runTotal) index(name string) int {
	if t == nil {
		return -1
	}
	for i, n := range t.names {
		if n == name {
			return i
		}
	}
	return -1
}

// set sets the bytes of dataset name; approx marks an estimate.
func (t *runTotal) set(name string, b uint64, approx bool) {
	if i := t.index(name); i >= 0 {
		t.bytes[i], t.approx[i] = b, approx
	}
}

// begin marks dataset name as moving total bytes from now.
func (t *runTotal) begin(name string, total uint64, now time.Time) {
	if i := t.index(name); i >= 0 {
		t.set(name, total, false)
		if t.start.IsZero() {
			t.start = now
		}
	}
}

// end records what dataset name moved (0: not moved at all).
func (t *runTotal) end(name string, moved uint64) {
	if i := t.index(name); i >= 0 {
		t.bytes[i], t.approx[i] = moved, false
		t.moved += moved
	}
}

// runPos is where a run stands while dataset I of N moves.
type runPos struct {
	I, N        int
	Done, Total uint64
	Approx      bool // Total holds estimates
	Elapsed     time.Duration
}

// pos returns the position while dataset name has moved done bytes; nil
// without a total.
func (t *runTotal) pos(name string, done uint64, now time.Time) *runPos {
	i := t.index(name)
	if i < 0 {
		return nil
	}
	p := &runPos{I: i + 1, N: len(t.names), Done: t.moved + done}
	for j, b := range t.bytes {
		p.Total += b
		p.Approx = p.Approx || t.approx[j]
	}
	if !t.start.IsZero() {
		p.Elapsed = now.Sub(t.start)
	}
	return p
}

// prefix is "[2/5] " for dataset name, "" without a total.
func (t *runTotal) prefix(name string) string {
	if i := t.index(name); i >= 0 {
		return fmt.Sprintf("[%d/%d] ", i+1, len(t.names))
	}
	return ""
}

// pair formats "1.2 / 5.0 GiB" (one unit if both share it); approx
// marks the total as an estimate ("~5.0 GiB").
func pair(done, total uint64, approx bool) string {
	d, t := mover.HumanBytes(done), mover.HumanBytes(total)
	if du, tu := d[strings.LastIndexByte(d, ' '):], t[strings.LastIndexByte(t, ' '):]; du == tu {
		d = strings.TrimSuffix(d, du)
	}
	if approx {
		t = "~" + t
	}
	return d + " / " + t
}

// eta is the time left at the rate so far, "" if unknown.
func eta(done, total uint64, elapsed time.Duration, approx bool) string {
	if done == 0 || done >= total || elapsed <= 0 {
		return ""
	}
	s := clock(time.Duration(float64(elapsed) * float64(total-done) / float64(done)))
	if approx {
		s = "~" + s
	}
	return "  eta " + s
}

// minName is the fewest runes progressLine shortens a dataset name to.
const minName = 12

// progressLine is the live line while a dataset is moved, e.g.
// "tiertest/data  412.0 MiB / 1.5 GiB  27%  window 12  eta 0:29", or
// with the run's position (pos, nil without)
// "[2/5] tank/data  1.2 / 5.0 GiB · total 3.4 / ~12.0 GiB  28%  window 3  eta ~4:10"
// (the percentage and eta of the run; ~ marks an estimate). elapsed is
// the dataset's time so far. A line wider than width (0: unknown) drops
// the window count, then shortens the dataset name from the left, then
// drops the dataset's own bytes.
func progressLine(name string, p mover.Progress, elapsed time.Duration, pos *runPos, width int) string {
	head, ds, tot, pct, win, rest := "", "  "+pair(p.Done, p.Total, false), "", "", "", ""
	if p.Windows > 0 {
		win = fmt.Sprintf("  window %d", p.Windows)
	}
	if pos == nil {
		if p.Total > 0 {
			pct = fmt.Sprintf("  %d%%", min(p.Done*100/p.Total, 100))
		}
		rest = eta(p.Done, p.Total, elapsed, false)
	} else {
		head = fmt.Sprintf("[%d/%d] ", pos.I, pos.N)
		tot = " · total " + pair(pos.Done, pos.Total, pos.Approx)
		if pos.Total > 0 {
			pct = fmt.Sprintf("  %d%%", min(pos.Done*100/pos.Total, 100))
		}
		rest = eta(pos.Done, pos.Total, pos.Elapsed, pos.Approx)
	}
	full := name
	line := func() string { return head + name + ds + tot + pct + win + rest }
	limit := width - 1 // a line as wide as the terminal may wrap
	over := func() int { return utf8.RuneCountInString(line()) - limit }
	// Shorten the name from the left, down to minName runes.
	shorten := func() {
		name = full
		r := []rune(name)
		if keep := max(len(r)-over()-1, minName-1); keep < len(r)-1 {
			name = "…" + string(r[len(r)-keep:])
		}
	}
	if width <= 0 || over() <= 0 {
		return line()
	}
	// Narrower and narrower: without the window count, with a shorter
	// name, without the dataset's own bytes (the run's total stays).
	for _, step := range []func(){func() { win = "" }, shorten, func() {
		if pos != nil {
			ds = ""
			shorten()
		}
	}} {
		step()
		if over() <= 0 {
			break
		}
	}
	return ui.Cut(line(), limit)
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
