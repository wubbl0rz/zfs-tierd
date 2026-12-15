package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"runtime/debug"
	"sync"
	"time"

	"zfs-tierd/internal/check"
	"zfs-tierd/internal/config"
	"zfs-tierd/internal/emergency"
	"zfs-tierd/internal/fsx"
	"zfs-tierd/internal/metrics"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/runlog"
	"zfs-tierd/internal/zfs"
)

// MetricsSkippedMsg is the warning of a metrics file that cannot be
// written, in check and in the runs.
const MetricsSkippedMsg = "metrics not written"

// metricsReadTimeout bounds reading the SSD fill for the metrics at the
// end of a run (also of a stopped one).
const metricsReadTimeout = 30 * time.Second

// metricsSpecial reads the special class of pool for the metrics at
// the end of a run; tests replace it.
var metricsSpecial = func(ctx context.Context, pool string) (mover.Special, error) {
	return readSpecial(ctx, zfs.New(), pool)
}

// metricsDirErr says why dir cannot take the metrics file: missing, no
// directory, or changeable by others than root (root writes into it, as
// into the state directory). quiet: --allow-unsafe-paths passes an
// unsafe dir without its warning (the daemon's checks every 5 minutes).
func metricsDirErr(dir string, quiet bool) error {
	st, err := os.Stat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return &missingDirError{dir}
	case err != nil:
		return err
	case !st.IsDir():
		return fmt.Errorf("metrics directory %s is not a directory", dir)
	}
	err = fsx.CheckOwner("metrics directory", dir, ownerUID)
	if _, unsafe := errors.AsType[*fsx.UnsafeError](err); unsafe && quiet && allowUnsafePaths {
		return nil
	}
	return allowUnsafe(err)
}

// missingDirError is a metrics directory that does not exist.
type missingDirError struct{ dir string }

func (e *missingDirError) Error() string { return "metrics directory " + e.dir + " not found" }

// metricsFix returns the fix of a metrics write error (nil if none).
func metricsFix(err error) []string {
	if e, ok := errors.AsType[*missingDirError](err); ok {
		return []string{"mkdir -p " + e.dir}
	}
	return nil
}

// metricsAttrs are the log attributes of a metrics write failure.
func metricsAttrs(dir string, err error) []any {
	attrs := []any{"dir", dir, "err", err}
	for _, f := range metricsFix(err) {
		attrs = append(attrs, "fix", f)
	}
	return attrs
}

// metricsFindings are check's findings about the metrics directory of
// cfg: the warning the runs log when they cannot write the file.
func metricsFindings(cfg *config.Config) []check.Finding {
	dir := cfg.Metrics.TextfileDir
	if dir == "" {
		return nil
	}
	err := metricsDirErr(dir, false)
	if err == nil {
		return nil
	}
	return []check.Finding{{Level: slog.LevelWarn, Msg: MetricsSkippedMsg, Attrs: []any{"dir", dir, "err", err},
		Fix: metricsFix(err)}}
}

// logMetricsDir logs what check reports about the metrics directory
// (run-once --dry-run, which writes no metrics).
func logMetricsDir(log *slog.Logger, cfg *config.Config) {
	if dir := cfg.Metrics.TextfileDir; dir != "" {
		if err := metricsDirErr(dir, false); err != nil {
			log.Warn(MetricsSkippedMsg, metricsAttrs(dir, err)...)
		}
	}
}

// buildVersion is the module version of the binary ("unknown" without
// build info).
func buildVersion() string {
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" {
		return bi.Main.Version
	}
	return "unknown"
}

// writeMetrics writes the metrics file of cfg (nothing without
// metrics.textfile_dir): run is the run that just ended (nil: none),
// fills the special classes read by the caller (nil: read them now).
// The rest comes from the state files.
func writeMetrics(ctx context.Context, cfg *config.Config, run *runlog.Run, fills map[string]mover.Special, quiet bool, now time.Time) error {
	dir := cfg.Metrics.TextfileDir
	if dir == "" {
		return nil
	}
	if err := metricsDirErr(dir, quiet); err != nil {
		return err
	}
	pools := emergencyPools(cfg)
	if fills == nil {
		fills = map[string]mover.Special{}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), metricsReadTimeout)
		defer cancel()
		for _, p := range pools {
			if sp, err := metricsSpecial(ctx, p); err == nil {
				fills[p] = sp
			}
		}
	}
	return metrics.Write(dir, metrics.Format(metricsData(cfg, pools, run, fills, now)))
}

// metricsData gathers the metrics of pools: the last run of each kind
// from the history (run replaces the history's last one of its kind if
// newer: a failed save of the history), the fills, and the forecast and
// emergency runs from the emergency state.
func metricsData(cfg *config.Config, pools []string, run *runlog.Run, fills map[string]mover.Special, now time.Time) metrics.Data {
	d := metrics.Data{Version: buildVersion()}
	hist, _ := runlog.Load(cfg.StateDir)
	if run != nil {
		hist = append(hist, *run)
	}
	for _, kind := range []string{runlog.KindNight, runlog.KindEmergency, runlog.KindManual} {
		var last *runlog.Run
		for i := range hist {
			if r := &hist[i]; r.Kind == kind && (last == nil || !r.Started.Before(last.Started)) {
				last = r
			}
		}
		if last != nil {
			d.Runs = append(d.Runs, *last)
		}
	}
	st, _ := emergency.Load(emergency.Path(cfg.StateDir))
	for _, pool := range pools {
		p := metrics.Pool{Name: pool, EmergencyRuns: len(st.Recent(pool, now, emergency.FrequentWindow))}
		if sp, ok := fills[pool]; ok && sp.Size > 0 && sp.DataLimit() > 0 {
			p.HasFill, p.Used, p.Limit = true, sp.Alloc, sp.DataLimit()
		}
		if t, ok := st.Trend(pool); ok {
			switch {
			case t.Room <= 0:
				p.HasFullDays = true
			case t.NightPerDay > 0:
				p.HasFullDays, p.FullDays = true, t.FullDays
			}
		}
		d.Pools = append(d.Pools, p)
	}
	return d
}

// metricsWarned is the last metrics error the daemon's fill checks
// logged: they log it once, not every 5 minutes.
var metricsWarned struct {
	sync.Mutex
	err string
}

// checkMetrics writes the metrics after a fill check of the daemon with
// the fills it read; a failure is logged once until it changes.
func checkMetrics(ctx context.Context, log *slog.Logger, cfg *config.Config, fills map[string]mover.Special) {
	err := writeMetrics(ctx, cfg, nil, fills, true, time.Now())
	metricsWarned.Lock()
	defer metricsWarned.Unlock()
	switch {
	case err == nil:
		metricsWarned.err = ""
	case err.Error() != metricsWarned.err:
		metricsWarned.err = err.Error()
		log.Warn(MetricsSkippedMsg, metricsAttrs(cfg.Metrics.TextfileDir, err)...)
	default:
		log.Debug(MetricsSkippedMsg, metricsAttrs(cfg.Metrics.TextfileDir, err)...)
	}
}
