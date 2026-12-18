package zfs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"

	"zfs-tierd/internal/shell"
)

// Property names used for tiering windows.
const (
	PropSpecialSmallBlocks = "special_small_blocks"
	PropWindow             = "zfs-tierd:window"
)

// Source is where a property value comes from, as far as restoring it is
// concerned.
type Source string

const (
	SourceLocal     Source = "local"
	SourceInherited Source = "inherited"
	SourceDefault   Source = "default"
	SourceReceived  Source = "received"
)

// ParseSource maps the SOURCE column of `zfs get` to a Source.
func ParseSource(s string) (Source, error) {
	switch {
	case s == "local":
		return SourceLocal, nil
	case s == "default":
		return SourceDefault, nil
	case s == "received":
		return SourceReceived, nil
	case strings.HasPrefix(s, "inherited from "):
		return SourceInherited, nil
	}
	return "", fmt.Errorf("unsupported property source %q", s)
}

// Journal is the crash journal stored in the zfs-tierd:window user
// property while a window is open: the original special_small_blocks
// value and its source.
type Journal struct {
	Value  uint64
	Source Source
}

func (j Journal) String() string {
	return strconv.FormatUint(j.Value, 10) + "," + string(j.Source)
}

// MaxSpecialSmallBlocks is the highest special_small_blocks value ZFS
// accepts (16M).
const MaxSpecialSmallBlocks = 16 << 20

// ParseJournal parses "<value>,<source>" strictly: a decimal value up to
// MaxSpecialSmallBlocks without sign or leading zeros, and one of the
// four sources. Anyone allowed to set user properties on a dataset can
// write its journal, so nothing else is accepted.
func ParseJournal(s string) (Journal, error) {
	val, src, ok := strings.Cut(s, ",")
	if !ok || val == "" || len(val) > 8 || (len(val) > 1 && val[0] == '0') || strings.Trim(val, "0123456789") != "" {
		return Journal{}, fmt.Errorf("invalid window journal %q", s)
	}
	v, err := strconv.ParseUint(val, 10, 64)
	if err != nil || v > MaxSpecialSmallBlocks {
		return Journal{}, fmt.Errorf("invalid window journal %q: value out of range", s)
	}
	switch Source(src) {
	case SourceLocal, SourceInherited, SourceDefault, SourceReceived:
	default:
		return Journal{}, fmt.Errorf("invalid window journal %q: unknown source", s)
	}
	return Journal{Value: v, Source: Source(src)}, nil
}

// GetProp returns the parsable value and the raw source of one property.
// The output is "<value>\t<source>\n": the value may hold tabs and
// newlines (user properties), the source never does, so it is split at
// the last tab.
func (c *Client) GetProp(ctx context.Context, dataset, prop string) (value, source string, err error) {
	out, err := c.R.Run(ctx, "zfs", "get", "-H", "-p", "-o", "value,source", prop, dataset)
	if err != nil {
		return "", "", err
	}
	line, ok := strings.CutSuffix(string(out), "\n")
	i := strings.LastIndexByte(line, '\t')
	if !ok || i < 0 || strings.ContainsRune(line[i+1:], '\n') {
		return "", "", fmt.Errorf("zfs get %s %s: unexpected output %q", prop, dataset, out)
	}
	return line[:i], line[i+1:], nil
}

// OtherPoolsEnv (testhook builds only), when set, lists the pools outside
// the config whose windows are reported (comma-separated, "" none): the
// integration tests run in parallel, each on its own pool, and must not
// see each other's windows as left open on a foreign pool.
const OtherPoolsEnv = "ZFS_TIERD_TEST_OTHER_POOLS"

// ErrWindowOpen means the dataset already has an open window.
var ErrWindowOpen = errors.New("window already open")

// OpenWindow points new writes of the dataset to the HDDs: it sets
// special_small_blocks=0 and the journal in one atomic `zfs set`. If that
// `zfs set` fails, the journal it tried to set is returned with the
// error: a set killed at a timeout may have applied (the caller checks);
// errors before it return a zero Journal.
func (c *Client) OpenWindow(ctx context.Context, dataset string) (Journal, error) {
	jv, jsrc, err := c.GetProp(ctx, dataset, PropWindow)
	if err != nil {
		return Journal{}, err
	}
	if jsrc == "local" {
		return Journal{}, fmt.Errorf("%s: %w (journal %q)", dataset, ErrWindowOpen, jv)
	}
	v, src, err := c.GetProp(ctx, dataset, PropSpecialSmallBlocks)
	if err != nil {
		return Journal{}, err
	}
	value, err := strconv.ParseUint(v, 10, 64)
	if err != nil {
		return Journal{}, fmt.Errorf("%s: unexpected %s value %q", dataset, PropSpecialSmallBlocks, v)
	}
	source, err := ParseSource(src)
	if err != nil {
		return Journal{}, fmt.Errorf("%s: %s: %w", dataset, PropSpecialSmallBlocks, err)
	}
	j := Journal{Value: value, Source: source}
	_, err = c.R.Run(ctx, "zfs", "set", PropWindow+"="+j.String(), PropSpecialSmallBlocks+"=0", dataset)
	if err != nil {
		return j, err
	}
	return j, nil
}

// CloseWindow restores special_small_blocks from the journal, then removes
// the journal. A crash between the two steps is harmless: recovery
// restores again.
//
// It reads special_small_blocks first: if it is no longer the window's
// value (0, local), someone changed it while the window was open (zfs set
// or zfs inherit). That value is kept, only the journal is removed, and
// kept returns it (the caller warns). A value that already is the
// journal's (restored by an earlier close whose journal removal failed)
// is not a change: only the journal is removed, kept is nil. A user
// setting exactly 0 locally during a window cannot be told apart and is
// overwritten. The read and the restore are two commands: a change
// between them is overwritten as well (ZFS has no compare-and-set for
// native properties; milliseconds).
//
// An error that wraps ErrJournalNotRemoved means special_small_blocks
// is restored (or kept) and only the journal is left.
func (c *Client) CloseWindow(ctx context.Context, dataset string, j Journal) (kept *Prop, err error) {
	v, src, err := c.GetProp(ctx, dataset, PropSpecialSmallBlocks)
	if err != nil {
		return nil, fmt.Errorf("%s: read %s: %w", dataset, PropSpecialSmallBlocks, err)
	}
	if v != "0" || src != "local" {
		if !j.restored(v, src) {
			kept = &Prop{Value: v, Source: src}
		}
	} else {
		switch j.Source {
		case SourceLocal:
			_, err = c.R.Run(ctx, "zfs", "set", PropSpecialSmallBlocks+"="+strconv.FormatUint(j.Value, 10), dataset)
		case SourceInherited, SourceDefault:
			// Not `zfs set`: that would pin the value locally.
			_, err = c.R.Run(ctx, "zfs", "inherit", PropSpecialSmallBlocks, dataset)
		case SourceReceived:
			_, err = c.R.Run(ctx, "zfs", "inherit", "-S", PropSpecialSmallBlocks, dataset)
		default:
			err = fmt.Errorf("unknown journal source %q", j.Source)
		}
		if err != nil {
			return nil, fmt.Errorf("%s: restore %s: %w", dataset, PropSpecialSmallBlocks, err)
		}
	}
	if _, err := c.R.Run(ctx, "zfs", "inherit", PropWindow, dataset); err != nil {
		return kept, fmt.Errorf("%s: %w: %w", dataset, ErrJournalNotRemoved, err)
	}
	return kept, nil
}

// ErrJournalNotRemoved: CloseWindow restored (or kept) special_small_blocks
// but could not remove the journal. New writes already go to the SSD;
// recovery removes the journal later.
var ErrJournalNotRemoved = errors.New("remove journal")

// restored reports whether special_small_blocks (value v, raw source src)
// already is what closing restores from j: the same local value; for an
// inherited or default journal any inherited or default value (zfs
// inherit); for a received one the received value (zfs inherit -S).
func (j Journal) restored(v, src string) bool {
	s, err := ParseSource(src)
	if err != nil {
		return false
	}
	switch j.Source {
	case SourceLocal:
		return s == SourceLocal && v == strconv.FormatUint(j.Value, 10)
	case SourceInherited, SourceDefault:
		return s == SourceInherited || s == SourceDefault
	case SourceReceived:
		return s == SourceReceived
	}
	return false
}

// KeptMsg is the warning when CloseWindow kept a value someone set while
// the window was open.
const KeptMsg = "special_small_blocks changed during the window: kept"

// OpenWindow is a dataset with a locally set journal.
type OpenWindow struct {
	Dataset string
	Raw     string // journal as stored
}

// OpenWindows lists all filesystems with a locally set journal, each
// journal read on its own (GetProp): whatever one dataset's journal
// holds cannot change the name or journal of another. A dataset whose
// journal is gone by the time it is read is left out; one that cannot be
// read is an error (all others are still returned).
func (c *Client) OpenWindows(ctx context.Context) ([]OpenWindow, error) {
	// Only the names: they cannot hold a tab or newline, a value can.
	// Children that only inherit the user property are not listed.
	out, err := c.R.Run(ctx, "zfs", "get", "-H", "-s", "local", "-t", "filesystem", "-o", "name", PropWindow)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, n := range strings.Split(string(out), "\n") {
		if n != "" {
			names = append(names, n)
		}
	}
	var ws []OpenWindow
	var errs []error
	for _, n := range names {
		v, src, err := c.GetProp(ctx, n, PropWindow)
		if err != nil {
			if !IsNotExist(err) {
				errs = append(errs, err)
			}
			continue
		}
		if src == "local" {
			ws = append(ws, OpenWindow{Dataset: n, Raw: v})
		}
	}
	return ws, errors.Join(errs...)
}

// ReceivedWindow is a filesystem whose journal came with a `zfs receive`
// (source received): a `zfs send -p/-R` taken while a tiering window was
// open carries the journal and special_small_blocks=0. Recovery never
// touches it (only local journals are windows of this host).
type ReceivedWindow struct {
	Dataset string
	Journal string // as received
	// SSB is the received special_small_blocks value, "" if that came
	// without one.
	SSB string
}

// ReceivedWindows lists the filesystems of all pools with a received
// journal, with a received special_small_blocks if there is one. Like
// OpenWindows it lists names only and reads each value on its own.
func (c *Client) ReceivedWindows(ctx context.Context) ([]ReceivedWindow, error) {
	out, err := c.R.Run(ctx, "zfs", "get", "-H", "-s", "received", "-t", "filesystem", "-o", "name,property",
		PropWindow+","+PropSpecialSmallBlocks)
	if err != nil {
		return nil, err
	}
	var names []string
	ssb := map[string]bool{}
	for _, line := range strings.Split(string(out), "\n") {
		if line == "" {
			continue
		}
		name, prop, ok := strings.Cut(line, "\t")
		switch {
		case !ok || name == "":
			return nil, fmt.Errorf("zfs get -s received: unexpected line %q", line)
		case prop == PropWindow:
			names = append(names, name)
		case prop == PropSpecialSmallBlocks:
			ssb[name] = true
		default:
			return nil, fmt.Errorf("zfs get -s received: unexpected line %q", line)
		}
	}
	var ws []ReceivedWindow
	var errs []error
	for _, n := range names {
		j, src, err := c.GetProp(ctx, n, PropWindow)
		if err != nil {
			if !IsNotExist(err) {
				errs = append(errs, err)
			}
			continue
		}
		if src != "received" {
			continue
		}
		w := ReceivedWindow{Dataset: n, Journal: j}
		if ssb[n] {
			v, src, err := c.GetProp(ctx, n, PropSpecialSmallBlocks)
			if err == nil && src == "received" {
				w.SSB = v
			}
		}
		ws = append(ws, w)
	}
	return ws, errors.Join(errs...)
}

// ReceivedMsg is the warning about a received journal.
const ReceivedMsg = "received an open window (zfs send -p/-R): new writes go to the HDDs"

// Fix returns the commands that undo a received window: `zfs inherit`
// hides a received value (measured 2026-12-05, ZFS 2.4.4: `zfs inherit`
// makes special_small_blocks inherit from the parent again and the
// journal disappear; `zfs inherit -S` would restore the received 0), or
// set the value from before the window if it was local.
func (w ReceivedWindow) Fix() []string {
	ds := shell.Quote(w.Dataset)
	var fix []string
	if j, err := ParseJournal(w.Journal); err == nil && j.Source == SourceLocal {
		fix = append(fix, fmt.Sprintf("zfs set special_small_blocks=%d %s", j.Value, ds))
	} else {
		fix = append(fix, "zfs inherit special_small_blocks "+ds+"   # not -S: that restores the received 0")
	}
	return append(fix, fmt.Sprintf("zfs inherit %s %s", PropWindow, ds))
}

// Recovered is a window closed by RecoverWindows: the dataset and the
// journal its special_small_blocks was restored from.
type Recovered struct {
	Dataset string
	Journal Journal
	// Kept is the special_small_blocks value someone set while the
	// window was open; nil if the journal's value was restored.
	Kept *Prop
}

// PoolOf returns the pool name of a dataset (the name up to the first
// "/").
func PoolOf(dataset string) string {
	p, _, _ := strings.Cut(dataset, "/")
	return p
}

// Scope is what recovery may close: the windows of the configured trees
// (a configured dataset and its descendants; the mover opens windows only
// on configured datasets). Windows of other datasets on their pools are
// reported, not closed; windows on other pools are only counted. A nil
// *Scope means every window on every pool (recover --all, a config that
// cannot be read).
type Scope struct {
	Datasets map[string]bool
	// Owned returns the dataset GUIDs of the windows zfs-tierd opened
	// and whose night is not finished (the night state); nil: none.
	// Called only for a window outside the trees.
	Owned func() map[uint64]bool
}

// Contains reports whether dataset is a configured dataset or below
// one; a nil scope contains every dataset.
func (s *Scope) Contains(dataset string) bool {
	if s == nil {
		return true
	}
	for d := dataset; ; {
		if s.Datasets[d] {
			return true
		}
		i := strings.LastIndexByte(d, '/')
		if i < 0 {
			return false
		}
		d = d[:i]
	}
}

// Root reports whether dataset is a configured dataset (false for a
// nil scope: unknown).
func (s *Scope) Root(dataset string) bool { return s != nil && s.Datasets[dataset] }

// NewScope returns the scope of the configured datasets (all of them,
// enabled or not).
func NewScope(datasets []string) *Scope {
	s := &Scope{Datasets: map[string]bool{}}
	for _, d := range datasets {
		s.Datasets[d] = true
	}
	return s
}

// Pools returns the pools of the scope, nil for all pools.
func (s *Scope) Pools() map[string]bool {
	if s == nil {
		return nil
	}
	m := map[string]bool{}
	for d := range s.Datasets {
		m[PoolOf(d)] = true
	}
	return m
}

// Unclosed is a window recovery reported but did not close: one with a
// journal that is not valid, one outside the configured trees, or one on
// a pool outside the scope.
//
// Anyone allowed to set user properties can write a journal, so only a
// window zfs-tierd knows as its own (Ours, or an invalid journal on a
// configured dataset) is an error with a fix that acts on it; any other
// is a warning whose fix only removes the journal.
type Unclosed struct {
	OpenWindow
	// Inside: in a configured tree (left open only if the journal is
	// not valid); Root: a configured dataset.
	Inside, Root bool
	// OtherPool: on a pool outside the scope, e.g. a configured pool
	// imported under another name after a crash.
	OtherPool bool
	// Ours: outside the trees, valid, and its dataset GUID is one of an
	// unfinished night: a configured dataset renamed or imported under
	// another pool name, or removed from the config, with its window open.
	Ours bool
}

// Invalid reports whether the journal is not valid.
func (u Unclosed) Invalid() bool {
	_, err := ParseJournal(u.Raw)
	return err != nil
}

// Error reports whether recovery logs u as an ERROR (recover exits 1):
// a window of zfs-tierd that only recover --all or a hand fix closes.
func (u Unclosed) Error() bool {
	return u.Ours || u.Root && u.Invalid()
}

// Msg is the message recovery logs for it.
func (u Unclosed) Msg() string {
	switch {
	case u.Root && u.Invalid():
		return InvalidJournalMsg
	case u.Ours && u.OtherPool:
		return OtherPoolWindowMsg
	case u.Ours:
		return OutsideWindowMsg
	}
	return ForeignWindowMsg
}

// Messages of Unclosed.
const (
	InvalidJournalMsg  = "window journal unreadable: dataset skipped"
	ForeignWindowMsg   = "window journal not from a zfs-tierd window: ignored"
	OutsideWindowMsg   = "window open outside the configured trees: not closed"
	OtherPoolWindowMsg = "window open on a pool not in the config: not closed"
	// AllFix closes the windows of every pool.
	AllFix = "zfs-tierd recover --all"
)

// Fix returns the commands for u: recover --all for a window of
// zfs-tierd; for an invalid journal of a configured dataset check the
// value, restore it, remove the journal; else only remove the journal
// (a value from it is not to be trusted).
func (u Unclosed) Fix() []string {
	ds := shell.Quote(u.Dataset)
	switch {
	case u.Ours:
		return []string{AllFix}
	case u.Root && u.Invalid():
		return []string{
			fmt.Sprintf("zfs get special_small_blocks %s   # value before the window", ds),
			fmt.Sprintf("zfs set special_small_blocks=VALUE %s", ds),
			fmt.Sprintf("zfs inherit %s %s", PropWindow, ds),
		}
	}
	return []string{fmt.Sprintf("zfs inherit %s %s", PropWindow, ds)}
}

// Level is the log level of u.
func (u Unclosed) Level() slog.Level {
	if u.Error() {
		return slog.LevelError
	}
	return slog.LevelWarn
}

// Unclosed returns the windows of ws recovery leaves open in scope s
// (nil: all pools): invalid journals, windows outside the trees and,
// with otherPools, on pools outside the scope (as far as OtherPoolSeen
// lets through). The ones outside the trees are matched against
// s.Owned by dataset GUID (one zfs get for all).
func (c *Client) Unclosed(ctx context.Context, s *Scope, ws []OpenWindow, otherPools bool) []Unclosed {
	pools := s.Pools()
	var us []Unclosed
	var outside []string
	for _, w := range ws {
		u := Unclosed{OpenWindow: w}
		switch {
		case pools != nil && !pools[PoolOf(w.Dataset)]:
			if !otherPools || !OtherPoolSeen(PoolOf(w.Dataset)) {
				continue
			}
			u.OtherPool = true
		case s.Contains(w.Dataset):
			if !u.Invalid() {
				continue // recovery closes it
			}
			u.Inside, u.Root = true, s.Root(w.Dataset)
		}
		if !u.Inside && !u.Invalid() {
			outside = append(outside, w.Dataset)
		}
		us = append(us, u)
	}
	if len(outside) == 0 || s == nil || s.Owned == nil {
		return us
	}
	owned := s.Owned()
	if len(owned) == 0 {
		return us
	}
	guids, err := c.GUIDs(ctx, outside)
	if err != nil && len(guids) == 0 {
		return us
	}
	for i := range us {
		if g, ok := guids[us[i].Dataset]; ok && !us[i].Inside && !us[i].Invalid() && owned[g] {
			us[i].Ours = true
		}
	}
	return us
}

// Reported remembers the unclosed windows already logged, so a loop that
// recovers every few minutes logs each one once (and again after it
// changed). The zero value is ready to use.
type Reported struct {
	mu sync.Mutex
	m  map[string]string // dataset → journal
}

// fresh reports which of us were not logged before (with the same
// journal) and forgets the ones that are gone.
func (r *Reported) fresh(us []Unclosed) []Unclosed {
	if r == nil {
		return us
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := map[string]string{}
	var out []Unclosed
	for _, u := range us {
		now[u.Dataset] = u.Raw
		if old, ok := r.m[u.Dataset]; !ok || old != u.Raw {
			out = append(out, u)
		}
	}
	r.m = now
	return out
}

// RecoveryResult is what RecoverWindows did.
type RecoveryResult struct {
	Closed   []Recovered
	Unclosed []Unclosed // reported, not closed
}

// Errors counts the unclosed windows logged as an ERROR (recover exits
// 1 for them: they divert writes to the HDDs and nothing closes them by
// itself).
func (r RecoveryResult) Errors() int {
	n := 0
	for _, u := range r.Unclosed {
		if u.Error() {
			n++
		}
	}
	return n
}

// RecoverWindows closes the open windows of scope (nil: all windows on
// all pools). It needs neither config nor database. The caller must hold
// the global lock, so no mover is running.
//
// Windows on pools outside the scope and on other datasets of the
// scope's pools are left alone and returned as Unclosed (LogUnclosed:
// WARN or ERROR with the fix). A journal that is not valid is never
// acted on: Unclosed as well. None of these stop the others from being
// closed, and none is returned as an error: err holds only failures to
// list or close windows. It logs failures and kept values.
func (c *Client) RecoverWindows(ctx context.Context, log *slog.Logger, scope *Scope) (res RecoveryResult, err error) {
	ws, err := c.OpenWindows(ctx)
	if err != nil && len(ws) == 0 {
		return res, err
	}
	errs := []error{err}
	res.Unclosed = c.Unclosed(ctx, scope, ws, true)
	pools := scope.Pools()
	for _, w := range ws {
		if pools != nil && !pools[PoolOf(w.Dataset)] || !scope.Contains(w.Dataset) {
			continue
		}
		j, jerr := ParseJournal(w.Raw)
		if jerr != nil {
			// Without a valid journal the original value is unknown.
			continue
		}
		kept, err := c.CloseWindow(ctx, w.Dataset, j)
		if err != nil {
			log.Error("cannot recover window", "dataset", w.Dataset, "err", err)
			errs = append(errs, err)
			continue
		}
		if kept != nil {
			log.Warn(KeptMsg, "dataset", w.Dataset, "special_small_blocks", kept.Value, "source", kept.Source,
				"journal", w.Raw)
		}
		res.Closed = append(res.Closed, Recovered{Dataset: w.Dataset, Journal: j, Kept: kept})
	}
	return res, errors.Join(errs...)
}

// Recover is RecoverWindows that also logs every closed window as a
// warning and the unclosed ones (LogUnclosed). It returns how many
// windows it closed.
func (c *Client) Recover(ctx context.Context, log *slog.Logger, scope *Scope, rep *Reported) (int, error) {
	res, err := c.RecoverWindows(ctx, log, scope)
	LogClosed(log, res.Closed)
	LogUnclosed(log, res.Unclosed, rep)
	return len(res.Closed), err
}

// LogUnclosed logs the windows recovery left open with their fix, at
// Unclosed.Level (like check). rep (may be nil) keeps a recover loop from
// logging the same one every pass.
func LogUnclosed(log *slog.Logger, us []Unclosed, rep *Reported) {
	for _, u := range rep.fresh(us) {
		attrs := []any{"dataset", u.Dataset, "journal", u.Raw}
		for _, f := range u.Fix() {
			attrs = append(attrs, "fix", f)
		}
		log.Log(context.Background(), u.Level(), u.Msg(), attrs...)
	}
}

// LogClosed logs every window of ws that recovery closed from its
// journal as a warning (the kept ones were warned about already).
func LogClosed(log *slog.Logger, ws []Recovered) {
	for _, w := range ws {
		if w.Kept != nil {
			continue
		}
		log.Warn("closed window left open by a crash", "dataset", w.Dataset,
			"special_small_blocks", w.Journal.Value, "source", w.Journal.Source)
	}
}
