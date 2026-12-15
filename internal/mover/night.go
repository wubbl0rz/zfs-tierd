package mover

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/logx"
	"zfs-tierd/internal/night"
	"zfs-tierd/internal/zfs"
)

// NightSaveMsg warns that the night state cannot be written.
const NightSaveMsg = "cannot save the night state: after a crash before the correction run, blocks written during the windows stay on the HDDs"

// recordBatch keeps the night state before a batch's window opens: at the
// first window of the dataset it reads the night start txg and creates (or
// extends) the entry of the pool, then it appends the files of the batch,
// which the correction run never pulls back. A failing write is a warning:
// the run goes on, only the correction after a crash depends on it. An
// error only for a failing zpool sync.
func (e *Env) recordBatch(ctx context.Context, p *Plan, opt Options, batch []unit, res *Result) error {
	if res.night == nil {
		if err := e.beginNight(ctx, p, opt, res); err != nil {
			return err
		}
	}
	byMember := map[int][]uint64{}
	for _, u := range batch {
		k := u.c.key()
		if !res.night.Moved[k] {
			res.night.Moved[k] = true
			byMember[k.m] = append(byMember[k.m], k.ino)
		}
	}
	for m, inos := range byMember {
		if err := opt.Night.Moved(res.nightState, p.Dataset.Name, p.Members[m].Name, inos); err != nil {
			e.nightSaveFailed(res, err)
		}
	}
	return nil
}

// beginNight reads the night start txg: the last committed txg after a
// zpool sync, so every block written from now on (the window's and any
// other writer's) is born after it.
func (e *Env) beginNight(ctx context.Context, p *Plan, opt Options, res *Result) error {
	if err := e.ZFS.Sync(ctx, p.Pool); err != nil {
		return err
	}
	txg, err := e.nightTxg(p)
	if err != nil {
		return err
	}
	started := e.Now()
	guid, gerr := e.ZFS.PoolGUID(ctx, p.Pool)
	st := opt.Night
	if gerr != nil {
		e.nightSaveFailed(res, gerr)
		st = night.Store{}
	}
	n, err := st.Begin(p.Pool, guid, txg, started, p.Dataset.Name, p.GUID)
	if err != nil {
		e.nightSaveFailed(res, err)
		n, _ = night.Store{}.Begin(p.Pool, guid, txg, started, p.Dataset.Name, p.GUID)
	}
	res.nightState = n
	res.night = &nightRun{Txg: n.Txg, Since: n.Started, Moved: p.movedKeys(n)}
	if n.Txg != txg {
		e.Log.Info("night state of an unfinished night extended", "pool", p.Pool, "dataset", p.Dataset.Name,
			"night_txg", n.Txg, "started", n.Started.Local().Format(logx.Second))
	}
	e.Log.Debug("night started", "pool", p.Pool, "dataset", p.Dataset.Name, "txg", n.Txg)
	return nil
}

// nightTxg returns the last committed txg of p's pool (zfs.SyncedTxg),
// or, if the txg history is empty or unreadable, the highest birth txg
// of the plan's inventory (at least 1): lower than the real one, so a
// few blocks written between the inventory and the first window count as
// written in the night as well (they are corrected like window blocks).
func (e *Env) nightTxg(p *Plan) (uint64, error) {
	if e.KstatDir != "" {
		txg, ok, err := zfs.SyncedTxg(e.KstatDir, p.Pool)
		if err == nil && ok {
			return txg, nil
		}
		e.Log.Warn("cannot read the pool's txg history, using the newest block of the inventory as the night start",
			"pool", p.Pool, "err", err, "fix", "keep the zfs module parameter zfs_txg_history above 0 (default 100)")
	}
	return max(p.MaxBirth, 1), nil
}

func (e *Env) nightSaveFailed(res *Result, err error) {
	if !res.nightWarn {
		res.nightWarn = true
		e.Log.Warn(NightSaveMsg, "err", err)
	}
}

// awayMember is a member of a plan that is away at the end of a night.
type awayMember struct {
	name  string
	guid  uint64
	moved []uint64 // inodes the mover moved in it tonight
}

// away lists the members of p that were not corrected tonight because
// they are away but flipped with the windows: skipped as unmounted (not
// canmount=off), locked or with something else on their mountpoint, or
// lost during the run (unmounted, another filesystem on the
// mountpoint). Refused members are left out: their refusal lasts, a
// correction could never run (check and the plan report them). nr (nil:
// none) holds the files the mover moved tonight.
func (p *Plan) away(res *Result, nr *nightRun) []awayMember {
	var out []awayMember
	for _, sk := range p.SkippedMembers {
		if sk.Status == "locked" || sk.Status == "skipped" || sk.Status == "unmounted" && !sk.Quiet {
			out = append(out, awayMember{name: sk.Name, guid: sk.GUID})
		}
	}
	for i, m := range p.Members {
		if !res.lost[i] {
			continue
		}
		a := awayMember{name: m.Name, guid: m.GUID}
		if nr != nil {
			for k := range nr.Moved {
				if k.m == i {
					a.moved = append(a.moved, k.ino)
				}
			}
		}
		out = append(out, a)
	}
	return out
}

func awayNames(as []awayMember) []string {
	out := make([]string, len(as))
	for i, a := range as {
		out[i] = a.name
	}
	return out
}

// MarkedAwayMsg: members away at the end of a night got a pending
// marker.
const MarkedAwayMsg = "tree members were away during the night: their files written during the windows are corrected when they are back"

// MarkPropMsg warns that the visible marker could not be set.
const MarkPropMsg = "cannot set the pending correction marker property; the state directory records the members, they are corrected all the same"

// markAway records every member of p that is away for night n in the
// state directory of store, before the night is closed: they flipped
// with the windows, and the night state goes. A member whose record
// already covers the night is left alone; an older night is kept by
// merging. The zfs-tierd:pending property is set as the visible hint. A
// crash before the night closes only marks again.
func (e *Env) markAway(ctx context.Context, store night.Store, p *Plan, res *Result, n *night.Night, nr *nightRun) error {
	away := p.away(res, nr)
	if len(away) == 0 {
		return nil
	}
	if n.GUID == 0 {
		return errors.New("pool GUID of the night unknown")
	}
	start := time.Unix(n.Started.Unix(), 0)
	adds := make([]night.Away, 0, len(away))
	for _, a := range away {
		if a.guid == 0 {
			return fmt.Errorf("dataset GUID of %s unknown", a.name)
		}
		adds = append(adds, night.Away{Pool: p.Pool, PoolGUID: n.GUID, Dataset: a.name, GUID: a.guid,
			Txg: n.Txg, Started: start, Moved: a.moved})
	}
	changed, err := night.AwayStore{Dir: store.Dir}.Mark(adds)
	if err != nil {
		return err
	}
	byValue := map[string][]string{}
	vals := map[string]zfs.Pending{}
	for _, a := range changed {
		v := zfs.NewPending(a.PoolGUID, a.Txg, a.Started)
		byValue[v.String()] = append(byValue[v.String()], a.Dataset)
		vals[v.String()] = v
	}
	for _, k := range slices.Sorted(maps.Keys(byValue)) {
		v, names := vals[k], byValue[k]
		e.Log.Info(MarkedAwayMsg, "dataset", p.Dataset.Name, "members", names,
			"since", v.Start.Local().Format(logx.Second), "night_txg", v.Txg)
		if err := e.ZFS.SetPending(ctx, v, names); err != nil {
			e.Log.Warn(MarkPropMsg, "dataset", p.Dataset.Name, "members", names, "err", err)
		}
	}
	runMarkHook(p.Pool, p.Dataset.Name)
	return nil
}

// nightCorrected records that the correction run of dataset finished;
// the entry of the pool goes when no dataset is pending any more. The
// members that are away are recorded first (markAway); if that fails
// the night stays and the next start tries again.
func (e *Env) nightCorrected(ctx context.Context, opt Options, dataset string, p *Plan, res *Result, nr *nightRun) {
	if res.nightState == nil {
		return
	}
	if err := e.markAway(ctx, opt.Night, p, res, res.nightState, nr); err != nil {
		e.Log.Warn("cannot mark the tree members that are away; the night stays unfinished and the next start tries again",
			"dataset", dataset, "members", awayNames(p.away(res, nil)), "err", err)
		return
	}
	if _, err := opt.Night.Corrected(res.nightState, dataset); err != nil {
		e.Log.Warn("cannot update the night state; the correction run repeats at the next start", "dataset", dataset, "err", err)
	}
}

// movedKeys returns the files of the members of p that night n says the
// mover rewrote onto the HDDs.
func (p *Plan) movedKeys(n *night.Night) map[key]bool {
	out := map[key]bool{}
	d := n.Datasets[p.Dataset.Name]
	if d == nil {
		return out
	}
	for i, m := range p.Members {
		for ino := range d.Moved[m.Name] {
			out[key{i, ino}] = true
		}
	}
	return out
}

// PendingMsg is the warning when a night's correction run did not
// finish (crash, stop, budget) and runs before anything else.
const PendingMsg = "unfinished night (crash or stop before its correction run finished): correction run first"

// CorrectPending runs the correction of an unfinished night n for
// dataset d without opening any window: the tree is scanned,
// every file changed since the night started that the mover did not
// move is read with zdb, and its window blocks (blocks on the HDDs born
// after the night start txg) go back to the SSD by the rules of the
// correction run. When it finishes, the dataset is marked corrected in
// the night state (the entry goes with the last dataset).
func (e *Env) CorrectPending(ctx context.Context, d config.Dataset, configured []string, n *night.Night, opt Options) (Result, error) {
	res := newResult()
	// Only files changed since the night started are candidates: the
	// rest of the tree is not held.
	p, err := e.planMembers(ctx, d, configured, n.Started.Add(-ctimeTolerance), nil)
	if err != nil {
		return res, err
	}
	p.rescanned = true
	nr := &nightRun{Txg: n.Txg, Since: n.Started, Moved: p.movedKeys(n)}
	res.nightState = n
	finished, err := e.correct(ctx, p, opt, nr, nil, &res)
	e.finish(p, &res)
	if err != nil {
		return res, err
	}
	if res.poolStop != nil {
		return res, res.poolStop
	}
	if finished && ctx.Err() == nil {
		e.nightCorrected(ctx, opt, d.Name, p, &res, nr)
	} else {
		res.Stopped = "unfinished"
	}
	e.Log.Info("correction of the unfinished night done", "dataset", d.Name,
		slog.Group("corrected", "files", res.Corrected.Files, "bytes", HumanBytes(res.Corrected.Bytes)),
		"finished", finished)
	return res, nil
}

// UnfinishedMsg is what check and dry-run report about an unfinished
// night (the same as the run logs when it corrects it).
const UnfinishedMsg = "unfinished night (crash or stop before its correction run finished): the next run-once or daemon start corrects its window blocks first"

// Unfinished is one unfinished night or unreadable night state, for
// check and dry-run.
type Unfinished struct {
	Pool  string
	Msg   string
	Attrs []any
}

// UnfinishedNights lists the night state entries in stateDir.
func UnfinishedNights(stateDir string) []Unfinished {
	nights, bad, err := night.Store{Dir: stateDir}.All()
	if err != nil {
		return nil
	}
	var out []Unfinished
	for _, n := range nights {
		out = append(out, Unfinished{n.Pool, UnfinishedMsg, []any{"pool", n.Pool, "datasets", n.Pending(),
			"night_started", n.Started.Local().Format(logx.Second), "night_txg", n.Txg}})
	}
	for p, err := range bad {
		out = append(out, Unfinished{p, "night state unreadable: the next run removes it, blocks written during that night's windows stay on the HDDs",
			[]any{"pool", p, "err", err}})
	}
	return out
}

// CorrectMarked corrects the recorded members of d's tree that are back
// (mounted, key loaded), all marked for the same night (txg and start),
// like CorrectPending corrects an unfinished night: files changed since
// the night started, their blocks born after its txg on the HDDs go back
// by the rules of the correction run. The mover leaves recorded members
// alone (planMembers), so nothing was moved in them since, except the
// files the record lists. done lists the members corrected: their
// records and markers may go; kept are the marked members the plan
// skipped (still away, replication target, ...), not an error.
func (e *Env) CorrectMarked(ctx context.Context, d config.Dataset, configured []string, members []night.Away, opt Options) (res Result, done []string, kept []SkippedMember, err error) {
	res = newResult()
	only := map[string]bool{}
	for _, m := range members {
		only[m.Dataset] = true
	}
	mk := members[0]
	p, err := e.planMembers(ctx, d, configured, mk.Started.Add(-ctimeTolerance), only)
	var sk *SkipError
	if errors.As(err, &sk) {
		for _, m := range members {
			kept = append(kept, SkippedMember{Name: m.Dataset, Status: sk.Status, Reason: sk.Reason, Fix: sk.Fix})
		}
		return res, nil, kept, nil
	}
	if err != nil {
		return res, nil, nil, err
	}
	for _, s := range p.SkippedMembers {
		if only[s.Name] {
			kept = append(kept, s)
		}
	}
	p.rescanned = true
	nr := &nightRun{Txg: mk.Txg, Since: mk.Started, Moved: map[key]bool{}}
	for i, pm := range p.Members {
		for _, m := range members {
			if m.Dataset == pm.Name {
				for _, ino := range m.Moved {
					nr.Moved[key{i, ino}] = true
				}
			}
		}
	}
	finished, err := e.correct(ctx, p, opt, nr, nil, &res)
	e.finish(p, &res)
	if err != nil {
		return res, nil, kept, err
	}
	if res.poolStop != nil {
		return res, nil, kept, res.poolStop
	}
	if !finished || ctx.Err() != nil {
		res.Stopped = "unfinished"
		return res, nil, kept, nil
	}
	for i, m := range p.Members {
		if !res.lost[i] {
			done = append(done, m.Name)
		}
	}
	return res, done, kept, nil
}
