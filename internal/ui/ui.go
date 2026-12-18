// Package ui renders the human output of zfs-tierd on a terminal or pipe:
// tables with single-word headers, a status column, short notes and a
// progress line. Under journald or with --log-format text|json the
// commands log via slog instead and do not use this package.
package ui

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

// Out is the human output stream (stdout). It owns the terminal so that
// a progress line and log lines (stderr) do not garble each other.
type Out struct {
	mu       sync.Mutex
	w        io.Writer
	errw     io.Writer
	color    bool
	tty      bool
	verbose  bool
	progress string
	width    func() int
}

// New returns an Out writing tables to w and log lines to errw. tty
// enables the progress line, color the ANSI colors.
func New(w, errw io.Writer, tty, color, verbose bool) *Out {
	return &Out{w: w, errw: errw, tty: tty, color: color, verbose: verbose}
}

// SetWidth sets how the terminal width is read (TermWidth); without it
// the progress line is not cut.
func (o *Out) SetWidth(f func() int) { o.width = f }

// Width returns the terminal width, 0 if unknown.
func (o *Out) Width() int {
	if o.width == nil {
		return 0
	}
	return o.width()
}

// TermWidth returns the width of the terminal f, 0 if it is none.
func TermWidth(f *os.File) int {
	ws, err := unix.IoctlGetWinsize(int(f.Fd()), unix.TIOCGWINSZ)
	if err != nil {
		return 0
	}
	return int(ws.Col)
}

// Cut shortens s to at most width runes (width <= 0: unchanged).
func Cut(s string, width int) string {
	if width <= 0 || utf8.RuneCountInString(s) <= width {
		return s
	}
	return string([]rune(s)[:width])
}

// Verbose reports whether --verbose was given.
func (o *Out) Verbose() bool { return o.verbose }

// Color reports whether colors are used.
func (o *Out) Color() bool { return o.color }

func (o *Out) clearProgress() {
	if o.progress != "" {
		fmt.Fprint(o.w, "\r\x1b[K")
	}
}

func (o *Out) redrawProgress() {
	if o.progress != "" {
		fmt.Fprint(o.w, o.progress)
	}
}

// Printf prints a line (or several) above the progress line.
func (o *Out) Printf(format string, args ...any) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.clearProgress()
	fmt.Fprintf(o.w, format, args...)
	o.redrawProgress()
}

// Println prints s and a newline.
func (o *Out) Println(s string) { o.Printf("%s\n", s) }

// Progress shows s as the live progress line (terminal only); "" clears
// it. It is never part of the final output. A line wider than the
// terminal is cut: a wrapped one could not be cleared.
func (o *Out) Progress(s string) {
	if !o.tty {
		return
	}
	if w := o.Width(); w > 1 {
		s = Cut(s, w-1)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.clearProgress()
	o.progress = s
	o.redrawProgress()
}

// LogWriter returns the writer for the slog handler: it clears the
// progress line, writes to stderr and redraws it.
func (o *Out) LogWriter() io.Writer { return logWriter{o} }

type logWriter struct{ o *Out }

func (l logWriter) Write(p []byte) (int, error) {
	l.o.mu.Lock()
	defer l.o.mu.Unlock()
	l.o.clearProgress()
	n, err := l.o.errw.Write(p)
	l.o.redrawProgress()
	return n, err
}

// ANSI codes.
const (
	reset  = "\x1b[0m"
	bold   = "\x1b[1m"
	dim    = "\x1b[2m"
	red    = "\x1b[31m"
	green  = "\x1b[32m"
	yellow = "\x1b[33m"
)

func (o *Out) paint(code, s string) string {
	if !o.color || s == "" {
		return s
	}
	return code + s + reset
}

// Bold, Dim, Red, Yellow color s when colors are on.
func (o *Out) Bold(s string) string   { return o.paint(bold, s) }
func (o *Out) Dim(s string) string    { return o.paint(dim, s) }
func (o *Out) Red(s string) string    { return o.paint(red, s) }
func (o *Out) Yellow(s string) string { return o.paint(yellow, s) }

// Status colors a status word: errors red, warnings and skips yellow,
// everything else plain.
func (o *Out) Status(s string) string {
	switch s {
	case "error", "failed":
		return o.paint(red, s)
	case "warning", "locked", "unmounted", "skipped", "stopped", "open":
		return o.paint(yellow, s)
	}
	return s
}

// Col is a table column. Width is the minimum width; Right aligns right.
type Col struct {
	Name  string
	Width int
	Right bool
}

// Table prints rows one by one, each as soon as it is known. Column
// widths come from the header and Col.Width; a longer cell widens only
// its own row. The last column is never padded. A column named STATUS
// is colored with Out.Status.
type Table struct {
	o    *Out
	cols []Col
	head bool
}

// Safe returns s, or s quoted Go-style if it contains control characters
// or invalid UTF-8: file names may contain newlines or escape sequences,
// which must neither break a table nor reach the terminal.
func Safe(s string) string {
	if !utf8.ValidString(s) || strings.ContainsFunc(s, unicode.IsControl) {
		return strconv.Quote(s)
	}
	return s
}

// Escape returns s with control characters (C0 but tab, DEL, C1) and
// invalid UTF-8 written as Go escapes (\x1b, \n), without quotes: for text
// that must stay readable, such as a log message, but may carry a file
// name or a tool's output that must not reach the terminal raw.
func Escape(s string) string {
	if utf8.ValidString(s) && !strings.ContainsFunc(s, escaped) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && n == 1:
			fmt.Fprintf(&b, `\x%02x`, s[i])
		case escaped(r):
			q := strconv.QuoteRune(r)
			b.WriteString(q[1 : len(q)-1])
		default:
			b.WriteString(s[i : i+n])
		}
		i += n
	}
	return b.String()
}

// escaped: Escape writes r as an escape. A tab does no harm.
func escaped(r rune) bool { return r != '\t' && unicode.IsControl(r) }

// NewTable returns a table on o.
func (o *Out) NewTable(cols ...Col) *Table {
	cs := make([]Col, len(cols))
	for i, c := range cols {
		c.Width = max(c.Width, utf8.RuneCountInString(c.Name))
		cs[i] = c
	}
	return &Table{o: o, cols: cs}
}

// Fit widens the columns so all rows fit, for tables printed at once.
func (t *Table) Fit(rows [][]string) *Table {
	for _, r := range rows {
		for i, c := range r {
			if i < len(t.cols) {
				t.cols[i].Width = max(t.cols[i].Width, utf8.RuneCountInString(Safe(c)))
			}
		}
	}
	return t
}

// Row prints one row (the header first, once). Empty cells print "-".
func (t *Table) Row(cells ...string) {
	if !t.head {
		t.head = true
		names := make([]string, len(t.cols))
		for i, c := range t.cols {
			names[i] = c.Name
		}
		t.o.Println(t.line(names, false))
	}
	t.o.Println(t.line(cells, true))
}

// Rows prints all rows after fitting the widths to them.
func (t *Table) Rows(rows [][]string) {
	t.Fit(rows)
	for _, r := range rows {
		t.Row(r...)
	}
}

func (t *Table) line(cells []string, body bool) string {
	var b strings.Builder
	for i, c := range t.cols {
		cell := ""
		if i < len(cells) {
			cell = Safe(cells[i])
		}
		if body && cell == "" {
			cell = "-"
		}
		pad := max(c.Width-utf8.RuneCountInString(cell), 0)
		shown := cell
		if body && c.Name == "STATUS" {
			shown = t.o.Status(cell)
		}
		if i > 0 {
			b.WriteString("  ")
		}
		last := i == len(t.cols)-1
		switch {
		case c.Right:
			b.WriteString(strings.Repeat(" ", pad))
			b.WriteString(shown)
		case last:
			b.WriteString(shown)
		default:
			b.WriteString(shown)
			b.WriteString(strings.Repeat(" ", pad))
		}
	}
	return strings.TrimRight(b.String(), " ")
}

// Plural returns "1 file" / "3 files".
func Plural(n int, word string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, word)
	}
	return fmt.Sprintf("%d %ss", n, word)
}

// When formats a time for human output: "Thu 17 Dec 02:00", with the
// year when it is not the current one: "Fri 7 Jan 2028 02:00". Log
// attributes use logx.Minute and logx.Second instead.
func When(t time.Time) string { return WhenAt(t, time.Now()) }

// WhenAt is When with now as the current time.
func WhenAt(t, now time.Time) string {
	if t.Year() != now.In(t.Location()).Year() {
		return t.Format("Mon 2 Jan 2006 15:04")
	}
	return t.Format("Mon 2 Jan 15:04")
}

// Through returns the last day before t, "Thu 31 Dec" (the year when
// it is not the current one), if t is a midnight in its location: an
// expiry at the end of a day reads as the day the user named. ok is
// false for any other time.
func Through(t, now time.Time) (day string, ok bool) {
	if t.Hour() != 0 || t.Minute() != 0 || t.Second() != 0 || t.Nanosecond() != 0 {
		return "", false
	}
	last := t.Add(-time.Nanosecond)
	if last.Year() != now.In(t.Location()).Year() {
		return last.Format("Mon 2 Jan 2006"), true
	}
	return last.Format("Mon 2 Jan"), true
}

// Until says how long something lasts that ends at t: "through Thu 31
// Dec" when t is a midnight (see Through), else "until Thu 17 Dec 14:00".
func Until(t, now time.Time) string {
	if day, ok := Through(t, now); ok {
		return "through " + day
	}
	return "until " + WhenAt(t, now)
}

// Duration formats a measured duration for human output: "41s", "2m04s",
// "1h12m", "3d04h". Config values keep the form they are written in
// (config.Duration.String).
func Duration(d time.Duration) string {
	d = d.Round(time.Second)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	case d < 48*time.Hour:
		d = d.Round(time.Minute)
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	}
	d = d.Round(time.Hour)
	return fmt.Sprintf("%dd%02dh", int(d.Hours())/24, int(d.Hours())%24)
}

// YesNo is how a switch shows in tables and overviews; the config file
// keeps true and false.
func YesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}
