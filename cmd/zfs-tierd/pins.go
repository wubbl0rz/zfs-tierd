package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/shell"
	"zfs-tierd/internal/ui"
	"zfs-tierd/internal/zfs"
)

// `zfs-tierd pin` is cmdMove with moveArgs.pin; unpin and pins work on
// the keep list only.

// pinsSrc is what unpin and pins read besides the keep list; replaced in
// tests.
type pinsSrc struct {
	// places maps the dataset GUIDs of a pool's filesystems to where
	// they are (mover.KeepPlaces).
	places func(ctx context.Context, pool string) (map[uint64]mover.KeepPlace, error)
	// stat returns the inode, creation time (0: unknown) and type of
	// path, without following a symlink at its end.
	stat func(path string) (ino uint64, btime int64, dir bool, err error)
}

func systemPinsSrc(c *zfs.Client) pinsSrc {
	return pinsSrc{
		places: func(ctx context.Context, pool string) (map[uint64]mover.KeepPlace, error) {
			return mover.KeepPlaces(ctx, c, pool)
		},
		stat: statIdent,
	}
}

// statIdent is pinsSrc.stat on the real system.
func statIdent(path string) (ino uint64, btime int64, dir bool, err error) {
	var st unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_INO|unix.STATX_BTIME|unix.STATX_TYPE, &st); err != nil {
		return 0, 0, false, err
	}
	if st.Mask&unix.STATX_BTIME != 0 {
		btime = st.Btime.Sec
	}
	return st.Ino, btime, uint32(st.Mode)&unix.S_IFMT == unix.S_IFDIR, nil
}

// keepView is an entry of the keep list as it is now: its member's
// current name and path (gone: the member is no filesystem of a
// configured tree any more).
type keepView struct {
	e    mover.KeepEntry // as stored
	now  mover.KeepEntry // at the member's current place
	gone bool
}

// keepViews returns the entries of keep that have not expired at now,
// at their members' current places (one `zfs get` per pool with an
// entry that has a GUID).
func keepViews(ctx context.Context, log *slog.Logger, cfg *config.Config, src pinsSrc, keep []mover.KeepEntry, now time.Time) []keepView {
	places := map[string]map[uint64]mover.KeepPlace{}
	var out []keepView
	for _, e := range keep {
		if e.Expired(now) {
			continue
		}
		v := keepView{e: e, now: e}
		if e.GUID != 0 && src.places != nil {
			pool, _, _ := strings.Cut(e.Member, "/")
			m, ok := places[pool]
			if !ok {
				var err error
				if m, err = src.places(ctx, pool); err != nil {
					log.Debug("cannot read the filesystems of the keep list", "pool", pool, "err", err)
				}
				places[pool] = m
			}
			if m != nil {
				pl, ok := m[e.GUID]
				if ok && inConfigured(cfg, pl.Name) {
					v.now = e.At(pl)
				} else {
					v.gone = true
				}
			}
		}
		out = append(out, v)
	}
	return out
}

// keepLoadMsg: the keep list cannot be read (unpin, pins).
const keepLoadMsg = "cannot read the keep list"

// keepRmFix is the fix of a keep list that does not parse.
func keepRmFix(dir string) string {
	return "rm " + shell.Quote(filepath.Join(dir, mover.KeepFile)) + "   # drops all pins and keep entries"
}

// cmdUnpin removes the pins and keep entries of the paths args. It moves
// nothing: the nightly runs move the files by the rules. It takes the
// mover lock (the runs write the list too). A path given that has no
// entry is an error naming the pin that covers it, or pins.
func cmdUnpin(ctx context.Context, log *slog.Logger, out *ui.Out, c *zfs.Client, configPath, stateDir, lockPath string, args []string) int {
	cfg, ok := loadConfig(log, configPath, stateDir)
	if !ok {
		return 1
	}
	l, err := takeMoveLock(log, lockPath)
	if err != nil {
		return 1
	}
	defer l.Unlock()
	res := &mover.Resolver{ZFS: c, MountInfo: moveMountInfo, Datasets: cfg.Datasets, Mountpoints: true}
	return unpin(ctx, log, out, cfg, res.Path, systemPinsSrc(c), args, time.Now())
}

// unpin is cmdUnpin under the lock; resolve is mover.Resolver.Path.
func unpin(ctx context.Context, log *slog.Logger, out *ui.Out, cfg *config.Config,
	resolve func(context.Context, string) (mover.TargetItem, error), src pinsSrc, args []string, now time.Time) int {
	keep, err := mover.LoadKeep(cfg.StateDir)
	if err != nil {
		attrs := []any{"err", err}
		if errors.Is(err, mover.ErrKeepCorrupt) {
			attrs = append(attrs, "fix", keepRmFix(cfg.StateDir))
		}
		log.Error(keepLoadMsg+": nothing changed", attrs...)
		return 1
	}
	views := keepViews(ctx, log, cfg, src, keep, now)
	var remove []keepView
	code := 0
	for _, arg := range args {
		abs, _ := filepath.Abs(arg)
		it, rerr := resolve(ctx, arg)
		var match []keepView
		for _, v := range views {
			if rerr == nil && v.e.Same(it.Keep(time.Time{})) || rerr != nil && (v.now.Path == abs || v.e.Path == arg) {
				match = append(match, v)
			}
		}
		if len(match) > 0 {
			remove = append(remove, match...)
			continue
		}
		var te *mover.TargetError
		switch {
		case rerr != nil && errors.As(rerr, &te):
			logTargetError(log, te)
			code = max(code, 2)
		case rerr != nil:
			log.Error("cannot resolve the path", "path", arg, "err", rerr)
			code = max(code, 1)
		default:
			fix := "zfs-tierd pins"
			msg := "not pinned or kept"
			if p := coveringPin(views, abs); p != "" {
				msg, fix = "inside the pinned or kept "+ui.Safe(p), "zfs-tierd unpin "+shell.Quote(p)
			}
			log.Error(ui.Safe(arg)+": "+msg+", nothing changed", "fix", fix)
			code = max(code, 1)
		}
	}
	if code != 0 {
		return code
	}
	var entries []mover.KeepEntry
	for _, v := range remove {
		entries = append(entries, v.e)
	}
	corrupt, err := mover.UpdateKeep(cfg.StateDir, nil, entries, now)
	if corrupt != nil {
		log.Warn("keep list unreadable: replaced", "err", corrupt)
	}
	if err != nil {
		log.Error("cannot save the keep list: nothing changed", "err", err)
		return 1
	}
	var paths []string
	for _, a := range args {
		paths = append(paths, shell.Quote(a))
	}
	fix := "zfs-tierd move --to hdd " + strings.Join(paths, " ")
	for _, v := range remove {
		what := "pin removed"
		if !v.e.Pinned {
			what = "keep entry removed"
		}
		if out != nil {
			out.Printf("%s: %s, the nightly runs move it by the rules\n", ui.Safe(v.now.Path), what)
			continue
		}
		log.Info(what+": the nightly runs move it by the rules", "path", v.now.Path, "dataset", v.e.Dataset)
	}
	if out != nil {
		out.Printf("  %s   # moves them now\n", fix)
	} else {
		log.Info("to move them now", "fix", fix)
	}
	return 0
}

// coveringPin returns the path of the entry of views whose directory or
// filesystem holds abs, "" if none.
func coveringPin(views []keepView, abs string) string {
	for _, v := range views {
		if v.gone || !v.now.IsDir || v.now.Whole {
			continue
		}
		if strings.HasPrefix(abs, strings.TrimSuffix(v.now.Path, "/")+"/") {
			return v.now.Path
		}
	}
	return ""
}

// pinRow is one entry of pins.
type pinRow struct {
	v keepView
	// back is the first window after a timed entry expires (zero for a
	// pin).
	back time.Time
	// status: on_ssd, partly, not_yet, not_found, unknown.
	status string
}

// pinStatus is where the files of v are: not_found if the path shows
// another file or none, unknown if no run looked yet, else by the share
// on the SSD at the last run.
func pinStatus(v keepView, src pinsSrc) string {
	if v.gone {
		return "not_found"
	}
	path := v.now.Path
	if v.now.Whole {
		path = ""
	}
	if path != "" && src.stat != nil {
		ino, btime, dir, err := src.stat(path)
		if err != nil || ino != v.e.Inode || dir != v.e.IsDir || btime != 0 && v.e.Btime != 0 && btime != v.e.Btime {
			return "not_found"
		}
	}
	p := v.e.Placed
	switch {
	case p == nil:
		return "unknown"
	case p.HDD == 0:
		return "on_ssd"
	case p.SSD == 0:
		return "not_yet"
	}
	return "partly"
}

// statusText is the STATUS cell of a row: "all on SSD", "63% on SSD".
func (r pinRow) statusText() string {
	switch r.status {
	case "on_ssd":
		return "all on SSD"
	case "partly":
		p := r.v.e.Placed
		return fmt.Sprintf("partly, %d%% on SSD", p.SSD*100/(p.SSD+p.HDD))
	case "not_yet":
		return "not yet"
	case "not_found":
		return "not found"
	}
	return "not checked yet"
}

// cmdPins lists the pins and keep entries and the rules.pinned patterns.
// It reads the config, the keep list, the GUIDs and mountpoints of the
// pools with entries (zfs get) and stats each path; no zdb, no lock.
func cmdPins(ctx context.Context, log *slog.Logger, out *ui.Out, c *zfs.Client, configPath, stateDir string, jsonOut io.Writer) int {
	cfg, ok := loadConfig(log, configPath, stateDir)
	if !ok {
		return 1
	}
	return pins(ctx, log, out, jsonOut, cfg, systemPinsSrc(c), time.Now())
}

func pins(ctx context.Context, log *slog.Logger, out *ui.Out, jsonOut io.Writer, cfg *config.Config, src pinsSrc, now time.Time) int {
	keep, err := mover.LoadKeep(cfg.StateDir)
	code := 0
	if err != nil {
		attrs := []any{"err", err}
		if errors.Is(err, mover.ErrKeepCorrupt) {
			attrs = append(attrs, "fix", keepRmFix(cfg.StateDir))
		}
		log.Error(keepLoadMsg, attrs...)
		code = 1
	}
	var rows []pinRow
	for _, v := range keepViews(ctx, log, cfg, src, keep, now) {
		r := pinRow{v: v, status: pinStatus(v, src)}
		if !v.e.Pinned {
			r.back = movesAt(cfg.Schedule, v.e.Until, now)
		}
		rows = append(rows, r)
	}
	// Pins first, then by the time they go back; by path.
	slices.SortStableFunc(rows, func(a, b pinRow) int {
		if a.v.e.Pinned != b.v.e.Pinned {
			if a.v.e.Pinned {
				return -1
			}
			return 1
		}
		return cmp.Or(a.back.Compare(b.back), cmp.Compare(a.v.now.Path, b.v.now.Path))
	})
	var patterns []config.Dataset
	for _, d := range cfg.Datasets {
		if len(d.Rules.Pinned) > 0 {
			patterns = append(patterns, d)
		}
	}
	switch {
	case jsonOut != nil:
		return max(code, writeDoc(log, jsonOut, pinsDocOf(rows, patterns, now)))
	case out != nil:
		printPins(out, rows, patterns, now)
	default:
		logPins(log, rows, patterns)
	}
	return code
}

// pinPath is how a row names its target: a directory with a slash, a
// whole filesystem by name.
func pinPath(v keepView) string {
	switch {
	case v.now.Whole:
		return v.now.Path + " (dataset)"
	case v.now.IsDir && !strings.HasSuffix(v.now.Path, "/"):
		return v.now.Path + "/"
	}
	return v.now.Path
}

func (r pinRow) untilText(now time.Time) string {
	if r.v.e.Pinned {
		return "pinned"
	}
	return ui.WhenAt(r.back, now)
}

func printPins(out *ui.Out, rows []pinRow, patterns []config.Dataset, now time.Time) {
	if len(rows) == 0 {
		out.Println("no pinned or kept paths")
		out.Println("  zfs-tierd pin PATH   # pins a file or directory")
	} else {
		tb := out.NewTable(ui.Col{Name: "TARGET"}, ui.Col{Name: "UNTIL"}, ui.Col{Name: "FILES", Right: true},
			ui.Col{Name: "ON SSD", Right: true}, ui.Col{Name: "ON HDD", Right: true}, ui.Col{Name: "STATUS"})
		var cells [][]string
		checked := false
		for _, r := range rows {
			files, ssd, hdd := "-", "-", "-"
			if p := r.v.e.Placed; p != nil && r.status != "not_found" {
				files, ssd, hdd = fmt.Sprint(p.Files), ui.Bytes(p.SSD), ui.Bytes(p.HDD)
				checked = true
			}
			cells = append(cells, []string{ui.Safe(pinPath(r.v)), r.untilText(now), files, ssd, hdd, r.statusText()})
		}
		tb.Rows(cells)
		if checked {
			out.Println("")
			out.Println("placement as of the last run; now: zfs-tierd explain PATH")
		}
	}
	out.Println("")
	if len(patterns) == 0 {
		out.Println("rules.pinned: no patterns")
		return
	}
	out.Println(out.Bold("rules.pinned"))
	tb := out.NewTable(ui.Col{Name: "DATASET"}, ui.Col{Name: "PINNED"})
	var cells [][]string
	for _, d := range patterns {
		cells = append(cells, []string{d.Name, strings.Join(d.Rules.Pinned, " ")})
	}
	tb.Rows(cells)
}

func logPins(log *slog.Logger, rows []pinRow, patterns []config.Dataset) {
	pinned, kept := 0, 0
	for _, r := range rows {
		attrs := []any{"path", r.v.now.Path, "dataset", r.v.e.Dataset, "status", r.status}
		if r.v.e.Pinned {
			pinned++
		} else {
			kept++
			attrs = append(attrs, "until", r.back.Format(time.RFC3339))
		}
		if p := r.v.e.Placed; p != nil && r.status != "not_found" {
			attrs = append(attrs, "files", p.Files, "on_ssd", ui.Bytes(p.SSD), "on_hdd", ui.Bytes(p.HDD),
				"checked", p.At.Local().Format(time.RFC3339))
		}
		msg := "kept on SSD"
		if r.v.e.Pinned {
			msg = "pinned on SSD"
		}
		log.Info(msg, attrs...)
	}
	log.Info("pins", "pinned", pinned, "kept", kept)
	for _, d := range patterns {
		log.Info("rules.pinned", "dataset", d.Name, "pinned", strings.Join(d.Rules.Pinned, " "))
	}
}

// pinsDoc is the document of pins --json (guide/pins.md).
type pinsDoc struct {
	Version  int          `json:"version"`
	Time     jsonTime     `json:"time"`
	Entries  []pinDoc     `json:"entries"`
	Patterns []patternDoc `json:"patterns"`
}

type pinDoc struct {
	Path     string   `json:"path"`
	Dataset  string   `json:"dataset"`
	Member   string   `json:"member"`
	Kind     string   `json:"kind"` // pin, kept
	IsDir    bool     `json:"is_dir"`
	Whole    bool     `json:"whole"`
	Until    jsonTime `json:"until"`
	MovesAt  jsonTime `json:"moves_at"`
	Status   string   `json:"status"`
	Checked  jsonTime `json:"checked"`
	Files    *int     `json:"files"`
	SSDBytes *uint64  `json:"ssd_bytes"`
	HDDBytes *uint64  `json:"hdd_bytes"`
}

type patternDoc struct {
	Dataset string   `json:"dataset"`
	Pinned  []string `json:"pinned"`
}

func pinsDocOf(rows []pinRow, patterns []config.Dataset, now time.Time) pinsDoc {
	d := pinsDoc{Version: jsonVersion, Time: jsonTime(now), Entries: []pinDoc{}, Patterns: []patternDoc{}}
	for _, r := range rows {
		e := r.v.e
		p := pinDoc{Path: r.v.now.Path, Dataset: e.Dataset, Member: r.v.now.Member, Kind: "pin", IsDir: e.IsDir, Whole: e.Whole,
			Status: r.status}
		if !e.Pinned {
			p.Kind, p.Until, p.MovesAt = "kept", jsonTime(e.Until), jsonTime(r.back)
		}
		if pl := e.Placed; pl != nil && r.status != "not_found" {
			p.Checked, p.Files, p.SSDBytes, p.HDDBytes = jsonTime(pl.At), &pl.Files, &pl.SSD, &pl.HDD
		}
		d.Entries = append(d.Entries, p)
	}
	for _, ds := range patterns {
		d.Patterns = append(d.Patterns, patternDoc{Dataset: ds.Name, Pinned: ds.Rules.Pinned})
	}
	return d
}
