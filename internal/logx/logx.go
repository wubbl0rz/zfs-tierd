// Package logx sets up log/slog for the three places zfs-tierd writes to:
// a terminal (readable, colored), journald (text without timestamps,
// journald adds its own) and everything else (plain text or JSON).
package logx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"zfs-tierd/internal/ui"
)

// Formats for --log-format.
const (
	Auto   = "auto"
	Pretty = "pretty"
	Text   = "text"
	JSON   = "json"
)

// Layouts of the times in log attributes. They carry the zone offset,
// so a time in the hour a DST change repeats reads unambiguously.
const (
	// Minute is for schedule times: next run, window end.
	Minute = "2006-01-02 15:04-07:00"
	// Second is for times something happened.
	Second = "2006-01-02 15:04:05-07:00"
)

// Human reports whether the commands should print human output (tables)
// instead of logging: --log-format pretty, or auto when stderr is not
// connected to journald. Unknown formats are an error.
func Human(stderr *os.File, format string) (bool, error) {
	switch format {
	case Pretty:
		return true, nil
	case Auto:
		return !Journald(stderr), nil
	case Text, JSON:
		return false, nil
	}
	return false, fmt.Errorf("unknown log format %q (auto, pretty, text, json)", format)
}

// Journald reports whether f is the journald stream systemd connected:
// JOURNAL_STREAM is "<dev>:<inode>" of that stream. The variable alone is
// not enough, terminals started by a systemd user session inherit it.
func Journald(f *os.File) bool {
	var dev, ino uint64
	if _, err := fmt.Sscanf(os.Getenv("JOURNAL_STREAM"), "%d:%d", &dev, &ino); err != nil {
		return false
	}
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return false
	}
	return uint64(st.Dev) == dev && st.Ino == ino
}

// IsTerminal reports whether f is a terminal.
func IsTerminal(f *os.File) bool { return isTerminal(f) }

// New returns a logger writing to f in the given format (not for human
// output: see Human and NewPretty). Under journald timestamps are dropped,
// journald adds its own.
func New(f *os.File, format string, level slog.Level) (*slog.Logger, error) {
	opts := &slog.HandlerOptions{Level: level}
	switch format {
	case Auto:
		if Journald(f) {
			opts.ReplaceAttr = dropTime
		}
		return slog.New(detailHandler{slog.NewTextHandler(f, opts)}), nil
	case Pretty:
		return slog.New(NewPretty(f, level, isTerminal(f) && os.Getenv("NO_COLOR") == "")), nil
	case Text:
		return slog.New(detailHandler{slog.NewTextHandler(f, opts)}), nil
	case JSON:
		return slog.New(detailHandler{slog.NewJSONHandler(f, opts)}), nil
	}
	return nil, fmt.Errorf("unknown log format %q (auto, pretty, text, json)", format)
}

// Detailer is an error with details for debugging, such as the command
// line and exit status of a failed tool. They are logged as attributes
// next to the error, at debug level only: the error's text stays short.
type Detailer interface {
	LogDetails() []slog.Attr
}

// details returns r with the details of its error attributes added when
// debug is on: key "err" gets them as they are, "open_err" as
// "open_command", any other key K as "K_command".
func details(r slog.Record, debug bool) slog.Record {
	if !debug {
		return r
	}
	var add []slog.Attr
	r.Attrs(func(a slog.Attr) bool {
		v := a.Value.Resolve()
		if v.Kind() != slog.KindAny {
			return true
		}
		err, ok := v.Any().(error)
		var d Detailer
		if !ok || !errors.As(err, &d) {
			return true
		}
		prefix := strings.TrimSuffix(a.Key, "err")
		if prefix == a.Key {
			prefix += "_"
		}
		for _, x := range d.LogDetails() {
			x.Key = prefix + x.Key
			add = append(add, x)
		}
		return true
	})
	if len(add) == 0 {
		return r
	}
	r = r.Clone()
	r.AddAttrs(add...)
	return r
}

// detailHandler adds the details of errors (details) to the records of
// a text or JSON handler.
type detailHandler struct{ slog.Handler }

func (h detailHandler) Handle(ctx context.Context, r slog.Record) error {
	return h.Handler.Handle(ctx, details(r, h.Enabled(ctx, slog.LevelDebug)))
}

func (h detailHandler) WithAttrs(as []slog.Attr) slog.Handler {
	return detailHandler{h.Handler.WithAttrs(as)}
}

func (h detailHandler) WithGroup(name string) slog.Handler {
	return detailHandler{h.Handler.WithGroup(name)}
}

func isTerminal(f *os.File) bool {
	_, err := unix.IoctlGetTermios(int(f.Fd()), unix.TCGETS)
	return err == nil
}

func dropTime(groups []string, a slog.Attr) slog.Attr {
	if len(groups) == 0 && a.Key == slog.TimeKey {
		return slog.Attr{}
	}
	return a
}

// RunKey is the attribute that ties a line to its run: run=night,
// emergency, manual, move or dry-run (the kinds of package runlog).
const RunKey = "run"

// Keys with a special place in the pretty output.
var (
	scopeKeys = map[string]bool{"scope": true, "dataset": true}
	fixKey    = "fix"
)

// PrettyHandler renders log records for humans, next to the tables of
// package ui (in human mode only warnings and errors are logged):
//
//	ZFS version ok  userland=zfs-2.4.4
//	warning: tiertest/enc: dataset is locked
//	error: tiertest/x: dataset does not exist
//	  zfs set special_small_blocks=1M tiertest/data
//
// Group attributes (slog.Group) get an indented line of their own.
type PrettyHandler struct {
	mu    *sync.Mutex
	w     io.Writer
	level slog.Level
	color bool
	attrs []slog.Attr
	group string
	time  string // layout of a leading timestamp, "" for none
}

// NewPretty returns a PrettyHandler.
func NewPretty(w io.Writer, level slog.Level, color bool) *PrettyHandler {
	return &PrettyHandler{mu: &sync.Mutex{}, w: w, level: level, color: color}
}

// WithTime returns a handler that starts every line with the record time
// in the given layout (e.g. time.TimeOnly), for long-running output such
// as the daemon's.
func (h *PrettyHandler) WithTime(layout string) *PrettyHandler {
	h2 := *h
	h2.time = layout
	return &h2
}

func (h *PrettyHandler) Enabled(_ context.Context, l slog.Level) bool { return l >= h.level }

func (h *PrettyHandler) WithAttrs(as []slog.Attr) slog.Handler {
	h2 := *h
	h2.attrs = append(append([]slog.Attr{}, h.attrs...), h.qualify(as)...)
	return &h2
}

func (h *PrettyHandler) WithGroup(name string) slog.Handler {
	h2 := *h
	if h.group != "" {
		name = h.group + "." + name
	}
	h2.group = name
	return &h2
}

func (h *PrettyHandler) qualify(as []slog.Attr) []slog.Attr {
	if h.group == "" {
		return as
	}
	out := make([]slog.Attr, len(as))
	for i, a := range as {
		out[i] = slog.Attr{Key: h.group + "." + a.Key, Value: a.Value}
	}
	return out
}

const (
	reset  = "\x1b[0m"
	bold   = "\x1b[1m"
	dim    = "\x1b[2m"
	red    = "\x1b[31m"
	yellow = "\x1b[33m"
)

func (h *PrettyHandler) paint(code, s string) string {
	if !h.color || s == "" {
		return s
	}
	return code + s + reset
}

func (h *PrettyHandler) Handle(_ context.Context, r slog.Record) error {
	r = details(r, h.level <= slog.LevelDebug)
	attrs := append([]slog.Attr{}, h.attrs...)
	var own []slog.Attr
	r.Attrs(func(a slog.Attr) bool { own = append(own, a); return true })
	attrs = append(attrs, h.qualify(own)...)

	var scope []string
	var fixes []string
	var rest []string
	type group struct{ name, attrs string }
	var groups []group
	for _, a := range attrs {
		a.Value = a.Value.Resolve()
		switch {
		case a.Equal(slog.Attr{}):
		case a.Key == RunKey && h.time == "":
			// A command's own output: the user knows what they ran.
			// The daemon's (with a time) interleaves runs and keeps it.
		case scopeKeys[a.Key]:
			scope = append(scope, ui.Escape(a.Value.String()))
		case a.Key == fixKey:
			fixes = append(fixes, ui.Escape(a.Value.String()))
		case a.Value.Kind() == slog.KindGroup:
			if flat := flatten("", a.Value.Group()); len(flat) > 0 {
				groups = append(groups, group{a.Key, strings.Join(flat, " ")})
			}
		default:
			rest = append(rest, a.Key+"="+quote(a.Value.String()))
		}
	}

	var b strings.Builder
	if h.time != "" && !r.Time.IsZero() {
		b.WriteString(h.paint(dim, r.Time.Format(h.time)))
		b.WriteByte(' ')
	}
	b.WriteString(h.prefix(r.Level))
	if len(scope) > 0 {
		b.WriteString(h.paint(bold, strings.Join(scope, " ")))
		b.WriteString(": ")
	}
	// The message may carry a file name or a hook's output.
	b.WriteString(ui.Escape(r.Message))
	if len(rest) > 0 {
		b.WriteString("  ")
		b.WriteString(h.paint(dim, strings.Join(rest, " ")))
	}
	b.WriteByte('\n')
	width := 0
	for _, g := range groups {
		width = max(width, len(g.name))
	}
	for _, g := range groups {
		fmt.Fprintf(&b, "  %-*s  %s\n", width, g.name, h.paint(dim, g.attrs))
	}
	for _, f := range fixes {
		b.WriteString("  ")
		b.WriteString(f)
		b.WriteByte('\n')
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	_, err := io.WriteString(h.w, b.String())
	return err
}

func (h *PrettyHandler) prefix(l slog.Level) string {
	switch {
	case l >= slog.LevelError:
		return h.paint(red+bold, "error:") + " "
	case l >= slog.LevelWarn:
		return h.paint(yellow+bold, "warning:") + " "
	case l < slog.LevelInfo:
		return h.paint(dim, "debug:") + " "
	}
	return ""
}

func quote(s string) string {
	// Control characters (a newline in a file name) would split or fake
	// log lines.
	if s == "" || strings.ContainsAny(s, " \t\"=") || !utf8.ValidString(s) || strings.ContainsFunc(s, unicode.IsControl) {
		return fmt.Sprintf("%q", s)
	}
	return s
}

// flatten renders group members as key=value, nested groups as a.b=value.
func flatten(prefix string, as []slog.Attr) []string {
	var out []string
	for _, a := range as {
		a.Value = a.Value.Resolve()
		if a.Equal(slog.Attr{}) {
			continue
		}
		if a.Value.Kind() == slog.KindGroup {
			out = append(out, flatten(prefix+a.Key+".", a.Value.Group())...)
			continue
		}
		out = append(out, prefix+a.Key+"="+quote(a.Value.String()))
	}
	return out
}
