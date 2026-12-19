package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/logx"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/night"
	"zfs-tierd/internal/rewrite"
	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/ui"
	"zfs-tierd/internal/zfs"
)

// hasPending reports whether the night state next to the config holds
// an entry (an unfinished night).
func hasPending(cfg *config.Config) bool {
	nights, bad, err := night.Store{Dir: cfg.StateDir}.All()
	return err == nil && (len(nights) > 0 || len(bad) > 0)
}

// keptLevel is the level of a member left out of its correction: like
// check, what keeps it out (its mountpoint, a refusal) is a warning.
func keptLevel(k mover.SkippedMember) slog.Level {
	if k.Info {
		return slog.LevelInfo
	}
	return slog.LevelWarn
}

// nightWindowOpen reports whether a dataset of night n still has a
// window open, under whatever name (dataset GUID); true if that cannot
// be told.
func nightWindowOpen(ctx context.Context, c *zfs.Client, n *night.Night) bool {
	var guids []uint64
	for _, d := range n.Datasets {
		guids = append(guids, d.GUID)
	}
	return windowOpen(ctx, c, guids)
}

// windowOpen reports whether a dataset with one of the GUIDs (0:
// unknown, never matches) has a window open, under whatever name; true
// if that cannot be told.
func windowOpen(ctx context.Context, c *zfs.Client, guids []uint64) bool {
	ws, err := c.OpenWindows(ctx)
	if err != nil {
		return true
	}
	names := make([]string, len(ws))
	for i, w := range ws {
		names[i] = w.Dataset
	}
	if len(names) == 0 {
		return false
	}
	open, err := c.GUIDs(ctx, names)
	if err != nil {
		return true
	}
	for _, want := range guids {
		for _, g := range open {
			if want != 0 && g == want {
				return true
			}
		}
	}
	return false
}

// envCorrectPending and envCorrectMarked run the corrections; variables
// for tests.
var (
	envCorrectPending = (*mover.Env).CorrectPending
	envCorrectMarked  = (*mover.Env).CorrectMarked
)

// correctPending runs the correction of every unfinished night first:
// a crash, a stop or the time budget ended a night before its correction
// run finished. No window is opened. run-once and every daemon run call
// it before planning, the daemon also right after its start. It returns
// 1 if a correction failed (like run-once). What it brings back counts
// in the run's to_ssd numbers (summaryOf). g is the guard of the run
// (nil: a new one): a pool stopped here (slow command, health unknown)
// stays stopped for the moves that follow.
func correctPending(ctx context.Context, log *slog.Logger, out *ui.Out, c *zfs.Client, cfg *config.Config, g *guard) int {
	store := night.Store{Dir: cfg.StateDir}
	nights, bad, err := store.All()
	if err != nil {
		log.Warn("cannot read the night state", "dir", store.Dir, "err", err)
		return 0
	}
	pools := make([]string, 0, len(bad))
	for p := range bad {
		pools = append(pools, p)
	}
	slices.Sort(pools)
	for _, p := range pools {
		log.Warn("night state unreadable, removed: its window writes stay on the HDDs",
			"pool", p, "err", bad[p])
		if err := store.Remove(p); err != nil {
			log.Warn("cannot remove the night state", "pool", p, "err", err)
		}
	}
	if len(nights) == 0 {
		return 0
	}
	vs, err := c.Usable(ctx)
	if stoppedBy(ctx, err) {
		return 0
	}
	if err != nil {
		logUnusable(log, err)
		return 1
	}
	caps := rewrite.CapabilitiesFor(vs.Kmod)
	if g == nil {
		g = newGuard(log, c, cfg, true)
	}
	c = g.c
	env := mover.NewEnv(c, log)
	env.Safety = mover.Safety{Kmod: vs.Kmod, Physical: cfg.RewriteFlags.Physical}
	configured := map[string]config.Dataset{}
	for _, d := range cfg.Datasets {
		if d.IsEnabled() {
			configured[d.Name] = d
		}
	}
	failed := 0
	for _, n := range nights {
		if ctx.Err() != nil {
			break
		}
		attrs := []any{"pool", n.Pool, "night_started", n.Started.Local().Format(logx.Second), "night_txg", n.Txg}
		if !cfg.Pools()[n.Pool] {
			if nightWindowOpen(ctx, c, n) {
				// It tells recovery the window is zfs-tierd's own.
				log.Debug("night state of a pool not in the config kept: its window is open", attrs...)
				continue
			}
			log.Warn("night state of a pool that is not in the config: removed", attrs...)
			store.Remove(n.Pool)
			continue
		}
		guid, err := c.PoolGUID(ctx, n.Pool)
		if stoppedBy(ctx, err) {
			break
		}
		if err != nil {
			log.Warn("unfinished night kept: cannot read the pool", append(attrs, "err", err)...)
			continue
		}
		if guid != n.GUID {
			if !sameDatasets(ctx, c, n) {
				log.Warn("night state of another pool with the same name: removed", attrs...)
				store.Remove(n.Pool)
				continue
			}
			log.Warn("pool GUID changed: night still corrected",
				append(attrs, "recorded_pool_guid", n.GUID)...)
			if err := store.Reguid(n, guid); err != nil {
				log.Warn("cannot update the night state", "pool", n.Pool, "err", err)
			}
		}
		if skip, bad := g.enter(ctx, n.Pool); skip != "" {
			log.Warn("unfinished night kept: pool skipped", append(attrs, "reason", skip)...)
			if bad {
				failed++
			}
			continue
		}
		fl, err := resolveFlags(ctx, c, cfg.RewriteFlags, caps, n.Pool)
		if stoppedBy(ctx, err) {
			break
		}
		if err != nil {
			log.Error("cannot use pool", "pool", n.Pool, "err", err)
			failed++
			continue
		}
		for _, ds := range n.Pending() {
			d, ok := configured[ds]
			if !ok {
				if windowOpen(ctx, c, []uint64{n.Datasets[ds].GUID}) {
					// It tells recovery the window is zfs-tierd's own.
					log.Debug("night state of a removed dataset kept: its window is open", "dataset", ds)
					continue
				}
				log.Info("unfinished night of a removed dataset: correction dropped", "dataset", ds)
				if _, err := store.Corrected(n, ds); err != nil {
					log.Warn("cannot update the night state", "dataset", ds, "err", err)
				}
				continue
			}
			log.Warn(mover.PendingMsg, append([]any{"dataset", ds}, attrs...)...)
			showProgress(out, ds+"  correcting the unfinished night")
			opt := mover.Options{Batch: cfg.Batch, Flags: fl, Health: g.check(n.Pool), Night: store}
			res, err := envCorrectPending(env, ctx, d, cfg.Names(), n, opt)
			showProgress(out, "")
			summaryOf(ctx).corrected(n.Pool, res.Corrected)
			if stoppedBy(ctx, err) {
				// Kept for the next start; not a failure.
				logStopped(log, ds, err)
				err = nil
			}
			var ps *mover.PoolStopError
			switch {
			case errors.As(err, &ps):
				g.stopped(n.Pool, ps.Reason)
				log.Warn("pool skipped tonight", "pool", n.Pool, "dataset", ds, "reason", ps.Reason, "err", err)
				if ps.Failed {
					failed++
				}
			case mover.IsSkip(err):
				log.Warn("unfinished night kept: dataset skipped", mover.SkipAttrs(ds, err)...)
			case err != nil:
				log.Error("correction of the unfinished night failed", "dataset", ds, "err", err)
				failed++
			}
			if res.FailedFiles() > 0 || res.Blind > 0 || res.ChildFailed > 0 {
				failed++
			}
			if out != nil && err == nil {
				out.Println(fmt.Sprintf("%s: unfinished night corrected: %s back to the SSD (%s)",
					ds, ui.Plural(res.Corrected.Files, "file"), ui.Bytes(res.Corrected.Bytes)))
			}
			if ps != nil {
				break
			}
		}
	}
	if failed > 0 {
		return 1
	}
	return 0
}

// sameDatasets reports whether every dataset of night n still has the
// dataset GUID the night recorded: then a changed pool GUID comes from a
// zpool reguid, not from another pool of the same name.
func sameDatasets(ctx context.Context, c *zfs.Client, n *night.Night) bool {
	if len(n.Datasets) == 0 {
		return false
	}
	names := slices.Sorted(maps.Keys(n.Datasets))
	guids, err := c.GUIDs(ctx, names)
	if err != nil {
		return false
	}
	for _, ds := range names {
		if g := n.Datasets[ds].GUID; g == 0 || guids[ds] != g {
			return false
		}
	}
	return true
}

// loadAway reads the record of the members away during a night; an
// unreadable one is removed (warning), ok is false if it cannot be read
// at all (then nothing about markers is decided this run).
func loadAway(log *slog.Logger, store night.AwayStore, remove bool) (recs []night.Away, ok bool) {
	recs, err := store.Load()
	var ue *night.UnreadableError
	switch {
	case errors.As(err, &ue):
		log.Warn(mover.AwayUnreadableMsg, "err", err)
		if remove {
			if err := store.Remove(); err != nil {
				log.Warn("cannot remove the correction record", "path", store.Path(), "err", err)
			}
		}
		return nil, true
	case err != nil:
		log.Warn("correction record unreadable: markers not handled this run", "path", store.Path(), "err", err)
		return nil, false
	}
	return recs, true
}

// correctMarked runs after correctPending: tree members that were away
// when a night's correction run finished are recorded in the state
// directory (and carry a pending marker as a hint); those that are back
// are corrected now (no window is opened), then record and marker go.
// Foreign markers inside the configured trees are removed once the pool
// passed its health gate, the others reported. It returns 1 if a
// correction failed.
func correctMarked(ctx context.Context, log *slog.Logger, out *ui.Out, c *zfs.Client, cfg *config.Config, g *guard) int {
	store := night.AwayStore{Dir: cfg.StateDir}
	recs, ok := loadAway(log, store, true)
	if !ok {
		return 0
	}
	pools := slices.Sorted(maps.Keys(cfg.Pools()))
	var env *mover.Env
	var caps rewrite.Capabilities
	failed := 0
	used := map[uint64]bool{}
	allRead := true
	for _, pool := range pools {
		if ctx.Err() != nil {
			allRead = false
			break
		}
		states, err := mover.PoolMarkers(ctx, c, cfg.Datasets, scan.MountInfo, pool, recs)
		if stoppedBy(ctx, err) {
			allRead = false
			break
		}
		if err != nil {
			log.Warn("cannot list correction markers", "pool", pool, "err", err)
			allRead = false
			continue
		}
		type group struct {
			tree    string
			members []night.Away
		}
		var groups []*group
		byKey := map[string]*group{}
		var clear []string
		var drop []uint64
		var reguid []night.Away
		for _, s := range states {
			if s.Away != nil {
				used[s.Away.GUID] = true
			}
			if s.Kind == mover.MarkerPending && s.Back {
				k := s.Tree + "\x00" + s.Value.String()
				if byKey[k] == nil {
					byKey[k] = &group{tree: s.Tree}
					groups = append(groups, byKey[k])
				}
				a := *s.Away
				a.Dataset = s.Dataset // the name now
				byKey[k].members = append(byKey[k].members, a)
				for _, m := range s.Reports()[1:] {
					logMarker(ctx, log, m)
				}
			} else {
				for _, m := range s.Reports() {
					logMarker(ctx, log, m)
				}
			}
			switch {
			case s.Drop():
				drop = append(drop, s.Away.GUID)
			case s.Kind == mover.MarkerForeign && s.Tree != "":
				clear = append(clear, s.Dataset)
			}
			if s.Reguid {
				a := *s.Away
				a.PoolGUID = s.Value.GUID
				reguid = append(reguid, a)
			}
		}
		if len(drop) > 0 {
			if err := store.Drop(drop); err != nil {
				log.Warn("cannot update the correction record", "path", store.Path(), "err", err)
			}
		}
		if len(reguid) > 0 {
			guid, err := c.PoolGUID(ctx, pool)
			if err == nil {
				for i := range reguid {
					reguid[i].PoolGUID = guid
				}
				err = store.Update(reguid)
			}
			if err != nil {
				log.Warn("cannot update the correction record", "path", store.Path(), "err", err)
			}
		}
		if len(groups) == 0 && len(clear) == 0 {
			continue
		}
		// Property writes block on a suspended pool: after the gate.
		if skip, bad := g.enter(ctx, pool); skip != "" {
			log.Warn("correction markers kept: pool skipped", "pool", pool, "reason", skip)
			if bad {
				failed++
			}
			continue
		}
		if err := c.ClearPending(ctx, clear); err != nil {
			log.Warn("cannot remove the correction markers of another pool", "datasets", clear, "err", err)
		}
		if len(groups) == 0 {
			continue
		}
		if env == nil {
			vs, err := c.Usable(ctx)
			if stoppedBy(ctx, err) {
				break
			}
			if err != nil {
				logUnusable(log, err)
				return 1
			}
			caps = rewrite.CapabilitiesFor(vs.Kmod)
			env = mover.NewEnv(g.c, log)
			env.Safety = mover.Safety{Kmod: vs.Kmod, Physical: cfg.RewriteFlags.Physical}
		}
		fl, err := resolveFlags(ctx, c, cfg.RewriteFlags, caps, pool)
		if stoppedBy(ctx, err) {
			break
		}
		if err != nil {
			log.Error("cannot use pool", "pool", pool, "err", err)
			failed++
			continue
		}
		for _, gr := range groups {
			i := slices.IndexFunc(cfg.Datasets, func(d config.Dataset) bool { return d.Name == gr.tree })
			d := cfg.Datasets[i] // PoolMarkers took the tree from cfg
			showProgress(out, gr.tree+"  correcting members that were away")
			opt := mover.Options{Batch: cfg.Batch, Flags: fl, Health: g.check(pool)}
			res, done, kept, err := envCorrectMarked(env, ctx, d, cfg.Names(), gr.members, opt)
			showProgress(out, "")
			summaryOf(ctx).corrected(pool, res.Corrected)
			if stoppedBy(ctx, err) {
				logStopped(log, gr.tree, err)
				err = nil
			}
			for _, k := range kept {
				attrs := []any{"dataset", gr.tree, "member", k.Name, "status", k.Status, "reason", k.Reason}
				if k.Fix != "" {
					attrs = append(attrs, "fix", k.Fix)
				}
				log.Log(ctx, keptLevel(k), mover.MarkerKeptMsg, attrs...)
			}
			var ps *mover.PoolStopError
			switch {
			case errors.As(err, &ps):
				g.stopped(pool, ps.Reason)
				log.Warn("pool skipped tonight", "pool", pool, "dataset", gr.tree, "reason", ps.Reason, "err", err)
				if ps.Failed {
					failed++
				}
			case err != nil:
				log.Error("correction of tree members that were away failed", "dataset", gr.tree, "members", awayNames(gr.members), "err", err)
				failed++
			}
			if res.FailedFiles() > 0 || res.Blind > 0 || res.ChildFailed > 0 {
				failed++
			}
			if len(done) > 0 {
				finishMarked(ctx, log, c, store, gr.tree, gr.members, done, res)
			}
			if ps != nil {
				break
			}
		}
	}
	if allRead {
		var gone []uint64
		for _, a := range recs {
			if !used[a.GUID] && !cfg.Pools()[a.Pool] {
				log.Warn("correction record of a pool not in the config: removed",
					"pool", a.Pool, "member", a.Dataset)
				gone = append(gone, a.GUID)
			}
		}
		if err := store.Drop(gone); err != nil {
			log.Warn("cannot update the correction record", "path", store.Path(), "err", err)
		}
	}
	if failed > 0 {
		return 1
	}
	return 0
}

// finishMarked removes the record of the members done (corrected), then
// their markers: a record left behind only corrects again, a marker
// left behind is reported as unrecorded with its fix.
func finishMarked(ctx context.Context, log *slog.Logger, c *zfs.Client, store night.AwayStore, tree string, members []night.Away, done []string, res mover.Result) {
	var guids []uint64
	for _, m := range members {
		if slices.Contains(done, m.Dataset) {
			guids = append(guids, m.GUID)
		}
	}
	if err := store.Drop(guids); err != nil {
		log.Warn("cannot update the correction record: the next run corrects again", "members", done, "path", store.Path(), "err", err)
		return
	}
	log.Info(mover.MarkerDoneMsg, "dataset", tree, "members", done,
		slog.Group("to_ssd", "files", res.Corrected.Files, "bytes", ui.Bytes(res.Corrected.Bytes)))
	if err := c.ClearPending(ctx, done); err != nil {
		fix := make([]string, len(done))
		for i, d := range done {
			fix[i] = zfs.PendingFix(d)
		}
		log.Warn("cannot remove the correction markers", "members", done, "err", err, "fix", strings.Join(fix, "; "))
	}
}

func awayNames(as []night.Away) []string {
	out := make([]string, len(as))
	for i, a := range as {
		out[i] = a.Dataset
	}
	return out
}

// reportMarkers logs the pending markers of the configured pools
// (dry run; the runs log them in correctMarked).
func reportMarkers(ctx context.Context, log *slog.Logger, c *zfs.Client, cfg *config.Config) {
	recs, ok := loadAway(log, night.AwayStore{Dir: cfg.StateDir}, false)
	if !ok {
		return
	}
	for _, pool := range slices.Sorted(maps.Keys(cfg.Pools())) {
		states, err := mover.PoolMarkers(ctx, c, cfg.Datasets, scan.MountInfo, pool, recs)
		if err != nil {
			log.Warn("cannot list correction markers", "pool", pool, "err", err)
			continue
		}
		for _, s := range states {
			for _, m := range s.Reports() {
				logMarker(ctx, log, m)
			}
		}
	}
}

func logMarker(ctx context.Context, log *slog.Logger, m mover.PatternMsg) {
	attrs := m.Attrs
	if m.Fix != "" {
		attrs = append(attrs, "fix", m.Fix)
	}
	log.Log(ctx, m.Level, m.Msg, attrs...)
}
