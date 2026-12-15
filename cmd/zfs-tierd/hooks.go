package main

import (
	"context"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"zfs-tierd/internal/check"
	"zfs-tierd/internal/config"
	"zfs-tierd/internal/fsx"
	"zfs-tierd/internal/hooks"
)

// Kinds of runs (ZFS_TIERD_KIND).
const (
	kindNight     = "night"
	kindEmergency = "emergency"
	kindManual    = "manual"
)

// Results of runs (ZFS_TIERD_STATUS).
const (
	statusOK      = "ok"
	statusPartial = "partial"
	statusFailed  = "failed"
	statusStopped = "stopped"
)

// stopHookTimeout caps the after hook of a run stopped by a signal: the
// daemon must stop within its stopTimeout.
const stopHookTimeout = 30 * time.Second

// hookRunner runs the hooks; tests replace Environ.
var hookRunner = func(log *slog.Logger) hooks.Runner {
	return hooks.Runner{Log: log, Safe: checkHook}
}

// checkHook refuses a hook script that somebody other than root can
// change, like the config (checkConfig).
func checkHook(path string) error {
	return allowUnsafe(fsx.CheckOwner("script", path, ownerUID))
}

// runHooks runs the hooks of one mover run: run-once, the daemon's
// nightly run, an emergency run. before runs once the run has its config
// and the lock, after at the end, whatever happened, if before was due.
type runHooks struct {
	hookLog *slog.Logger // the hooks' own lines, not counted
	counter hooks.Counter
	kind    string
	command string
	cfg     *config.Config
	pools   []string
	start   time.Time
	stats   *runStats
	due     bool
}

// runStats is what the moves of a run did (runner.move adds to it).
type runStats struct {
	movedFiles, correctedFiles, skippedFiles int
	movedBytes                               uint64
}

type statsKey struct{}

// newRunHooks returns the hooks of a run and the run's log, which counts
// its warnings and errors for the after hook.
func newRunHooks(log *slog.Logger, kind, command string) (*runHooks, *slog.Logger) {
	h := &runHooks{hookLog: log, counter: hooks.NewCounter(log.Handler()), kind: kind, command: command,
		stats: &runStats{}}
	return h, slog.New(h.counter)
}

// with returns ctx carrying the run's statistics for runner.move.
func (h *runHooks) with(ctx context.Context) context.Context {
	return context.WithValue(ctx, statsKey{}, h.stats)
}

// addStats adds what a dataset's move did to the run's statistics, if
// the run has hooks.
func addStats(ctx context.Context, row dsRow) {
	s, _ := ctx.Value(statsKey{}).(*runStats)
	if s == nil {
		return
	}
	s.movedFiles += row.Files
	s.movedBytes += row.Bytes
	s.correctedFiles += row.Correct
	s.skippedFiles += row.Skipped
}

// before runs the before hook of a run on pools (nil: the pools of the
// enabled datasets of cfg). Without datasets there is no run and no
// hook.
func (h *runHooks) before(ctx context.Context, cfg *config.Config, pools []string) {
	if h == nil || h.due || cfg == nil || cfg.Off() {
		return
	}
	if pools == nil {
		pools = emergencyPools(cfg)
	}
	h.cfg, h.pools, h.start, h.due = cfg, pools, time.Now(), true
	hookRunner(h.hookLog).Run(ctx, hooks.Before, cfg.Hooks.Before, time.Duration(*cfg.Hooks.Timeout), h.vars(hooks.Before))
}

// after runs the after hook with the run's exit code; nothing if before
// was not due. A stopped run's ctx is cancelled: the hook still runs,
// for at most stopHookTimeout.
func (h *runHooks) after(ctx context.Context, code int) {
	if h == nil || !h.due {
		return
	}
	timeout := time.Duration(*h.cfg.Hooks.Timeout)
	status := statusOK
	switch {
	case ctx.Err() != nil:
		status = statusStopped
		timeout = min(timeout, stopHookTimeout)
	case code != 0 && h.stats.movedFiles > 0:
		status = statusPartial
	case code != 0:
		status = statusFailed
	}
	v := h.vars(hooks.After)
	warnings, errs := h.counter.Counts()
	s := h.stats
	for k, x := range map[string]string{
		"STATUS":          status,
		"EXIT_CODE":       strconv.Itoa(code),
		"MOVED_FILES":     strconv.Itoa(s.movedFiles),
		"MOVED_BYTES":     strconv.FormatUint(s.movedBytes, 10),
		"CORRECTED_FILES": strconv.Itoa(s.correctedFiles),
		"SKIPPED_FILES":   strconv.Itoa(s.skippedFiles),
		"WARNINGS":        strconv.FormatInt(warnings, 10),
		"ERRORS":          strconv.FormatInt(errs, 10),
		"DURATION":        strconv.Itoa(int(time.Since(h.start).Seconds())),
	} {
		v[k] = x
	}
	hookRunner(h.hookLog).Run(context.WithoutCancel(ctx), hooks.After, h.cfg.Hooks.After, timeout, v)
}

// vars are the variables both hooks get.
func (h *runHooks) vars(hook string) map[string]string {
	var ds []string
	in := map[string]bool{}
	for _, p := range h.pools {
		in[p] = true
	}
	for _, d := range h.cfg.Datasets {
		if d.IsEnabled() && in[d.Pool()] {
			ds = append(ds, d.Name)
		}
	}
	return map[string]string{
		"HOOK":     hook,
		"KIND":     h.kind,
		"COMMAND":  h.command,
		"POOLS":    strings.Join(h.pools, "\n"),
		"DATASETS": strings.Join(ds, "\n"),
		"START":    strconv.FormatInt(h.start.Unix(), 10),
		"CONFIG":   h.cfg.Path,
	}
}

// hookFindings are check's findings about the hooks of cfg: the
// warnings the runs log when a hook is skipped.
func hookFindings(cfg *config.Config) []check.Finding {
	var fs []check.Finding
	r := hookRunner(nil)
	for _, h := range []struct{ name, path string }{{hooks.Before, cfg.Hooks.Before}, {hooks.After, cfg.Hooks.After}} {
		if h.path == "" {
			continue
		}
		err := r.Validate(h.path)
		if err == nil {
			continue
		}
		f := check.Finding{Level: slog.LevelWarn, Msg: h.name + " " + hooks.SkippedMsg, Attrs: []any{"path", h.path, "err", err}}
		if fix := hooks.Fix(err); fix != "" {
			f.Fix = []string{fix}
		}
		fs = append(fs, f)
	}
	return fs
}
