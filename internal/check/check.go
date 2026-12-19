// Package check verifies the prerequisites of the mover. It never changes
// anything: where something is off it suggests commands for the admin.
package check

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/container"
	"zfs-tierd/internal/emergency"
	"zfs-tierd/internal/fsx"
	"zfs-tierd/internal/health"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/night"
	"zfs-tierd/internal/pve"
	"zfs-tierd/internal/rewrite"
	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/shell"
	"zfs-tierd/internal/ssd"
	"zfs-tierd/internal/ui"
	"zfs-tierd/internal/zfs"
)

// Finding is one result line.
type Finding struct {
	Level slog.Level
	Scope string   // pool or dataset, empty for global findings
	Msg   string   // self-contained human text, without the error (see Text)
	Fix   []string // suggested commands, never run by the tool
	Note  bool     // info worth showing to the admin
	Short string   // dataset warnings: short reason for config's list
	Attrs []any
}

// Text is Msg followed by the "err" attribute, if any.
func (f Finding) Text() string {
	for i := 0; i+1 < len(f.Attrs); i += 2 {
		if f.Attrs[i] == "err" {
			return fmt.Sprintf("%s: %v", f.Msg, f.Attrs[i+1])
		}
	}
	return f.Msg
}

// Row is one pool or dataset of the human check table. Empty strings
// are unknown values.
type Row struct {
	Name    string
	Type    string // "pool" or "dataset"
	Special string // pool: special vdev type(s), "none" if missing
	Fill    string // pool: special vdev fill, e.g. "101M of 2.91G (3%)"
	SSB     string // dataset: special_small_blocks, e.g. "1M"
	// FillPct, FillUsed, FillLimit and SSBBytes are Fill and SSB as
	// numbers (--json), nil if unknown.
	FillPct             *float64
	FillUsed, FillLimit *uint64
	SSBBytes            *uint64
	// Filesystems is the number of filesystems in the dataset's tree, 0
	// if unknown.
	Filesystems int
	Status      string // ok, warning, error or disabled
}

// Report collects the findings.
type Report struct {
	Findings []Finding
	Rows     []Row // pools in config order, each followed by its datasets

	// Userland and Kmod are the short ZFS versions ("2.4.4"), empty if
	// unknown. RewriteP tells whether zfs rewrite uses -P (nil: unknown).
	Userland, Kmod string
	RewriteP       *bool

	// FilesScanned tells whether the file scan ran (check --full).
	FilesScanned bool

	kmod zfs.Version
	// running is the PID of the zfs-tierd run holding the mover lock,
	// 0 if none (Env.Running).
	running int
}

// TemporaryReadonlyMsg: readonly=on with source temporary comes from a
// read-only pool import or a read-only mount, not from the property.
const TemporaryReadonlyMsg = "read-only import or mount, skipped"

// Messages while a run holds the mover lock (check and a dry run).
const (
	RunningMsg       = "a zfs-tierd run is in progress: its windows are not from a crash"
	RunningNightMsg  = "night state of the run in progress"
	RunningWindowMsg = "window of the run in progress"
)

// status is the status word of the findings since index start.
func (r *Report) status(start int, disabled bool) string {
	worst := slog.LevelInfo
	for _, f := range r.Findings[start:] {
		worst = max(worst, f.Level)
	}
	switch {
	case worst >= slog.LevelError:
		return "error"
	case disabled:
		return "disabled"
	case worst >= slog.LevelWarn:
		return "warning"
	}
	return "ok"
}

func (r *Report) add(l slog.Level, scope, msg string, attrs ...any) *Finding {
	r.Findings = append(r.Findings, Finding{Level: l, Scope: scope, Msg: msg, Attrs: attrs})
	return &r.Findings[len(r.Findings)-1]
}

// Errors counts findings at error level.
func (r *Report) Errors() int {
	n := 0
	for _, f := range r.Findings {
		if f.Level >= slog.LevelError {
			n++
		}
	}
	return n
}

// Warnings counts findings at warning level.
func (r *Report) Warnings() int {
	n := 0
	for _, f := range r.Findings {
		if f.Level == slog.LevelWarn {
			n++
		}
	}
	return n
}

// Log writes every finding to log.
func (r *Report) Log(ctx context.Context, log *slog.Logger) {
	for _, f := range r.Findings {
		attrs := f.Attrs
		if f.Scope != "" {
			attrs = append([]any{"scope", f.Scope}, attrs...)
		}
		for _, fix := range f.Fix {
			attrs = append(attrs, "fix", fix)
		}
		log.Log(ctx, f.Level, f.Msg, attrs...)
	}
}

// Env holds what check reads outside of the zfs tools.
type Env struct {
	// ModuleParam reads /sys/module/zfs/parameters/<name>.
	ModuleParam func(name string) (string, error)
	// MountInfo is the mount table every tree member's mountpoint is
	// checked against; "" skips the check.
	MountInfo string
	// ScanFiles walks every usable tree member and reads its user and
	// group quotas to report files zfs rewrite can never process, like
	// the mover's plan. check --full; slow (as long as the nightly scan),
	// so off by default. The place for future slow checks as well.
	ScanFiles bool
	// CapsAccess is the self-test of the capabilities the runs need
	// (scan.CapsAccess); nil skips it. FownerAccess is the one of
	// CAP_FOWNER (scan.FownerAccess); nil skips it.
	CapsAccess   func() error
	FownerAccess func() bool
	// LeaseAccess is the self-test of the open-file detection
	// (scan.LeaseAccess: file leases usable); nil skips it.
	LeaseAccess func() error
	// Openat2 is the self-test of openat2 (scan.Openat2Access); nil
	// skips it.
	Openat2 func() error
	// SendAccess is the self-test of the zfs send detection
	// (scan.SendAccess); nil skips it.
	SendAccess func() bool
	// KernelShares lists the paths of kernel file servers whose writers
	// are invisible (scan.KernelShares); nil: none.
	KernelShares func() []scan.KernelShare

	// Disks reads the wear of the SSDs behind the special vdevs; nil
	// skips it.
	Disks Disks
	// Uptime and Now replace /proc/uptime and the clock (tests); nil:
	// the system's.
	Uptime func() time.Duration
	Now    func() time.Time

	// PVERoot is where the Proxmox config is read (pve.Read, "/" on
	// the host; "": none).
	PVERoot string

	// StateWrite is the write test of the state directory
	// (fsx.WriteTest); nil skips it.
	StateWrite func(dir string) (string, error)

	// Running tells whether a zfs-tierd run holds the mover lock now
	// (lock.Holder) and its PID; nil: none. Its windows and night state
	// are then in use, not left by a crash.
	Running func() (pid int, ok bool)

	kernelShares []scan.KernelShare // read once per Run
	pve          *pve.Config        // read once per Run
}

// Disks reads the wear of disks (ssd.Reader; tests use a fake).
type Disks interface {
	WholeDisks(path string) []string
	HaveTool() bool
	Read(ctx context.Context, dev string) (ssd.Wear, error)
}

// SystemEnv reads the real system.
func SystemEnv() Env {
	return Env{ModuleParam: func(name string) (string, error) {
		b, err := os.ReadFile("/sys/module/zfs/parameters/" + name)
		return strings.TrimSpace(string(b)), err
	}, MountInfo: scan.MountInfo,
		LeaseAccess:  func() error { return scan.LeaseAccess("/proc") },
		CapsAccess:   func() error { return scan.CapsAccess("/proc") },
		FownerAccess: func() bool { return scan.FownerAccess("/proc") },
		Openat2:      scan.Openat2Access,
		SendAccess:   func() bool { return scan.SendAccess("/proc") },
		KernelShares: func() []scan.KernelShare { return scan.KernelShares(scan.SystemKernelPaths) },
		Disks:        &ssd.Reader{R: zfs.ExecRunner{}, LookPath: ssd.LookPath, SysBlock: "/sys/class/block"},
		StateWrite:   fsx.WriteTest,
		PVERoot:      "/"}
}

// Run performs all checks.
func Run(ctx context.Context, c *zfs.Client, cfg *config.Config, env Env) *Report {
	r := &Report{FilesScanned: env.ScanFiles}
	if !checkVersions(ctx, c, r) {
		return r
	}
	caps := checkRewrite(cfg, r)
	if cfg.Off() {
		r.add(slog.LevelWarn, "", config.OffMsg).Fix = []string{config.OffFix}
	}
	if env.CapsAccess != nil {
		if err := env.CapsAccess(); err != nil {
			cause := err.Error()
			var c *scan.CapsError
			if errors.As(err, &c) {
				cause = c.Cause
			}
			r.add(slog.LevelError, "", scan.CapsMsg+": "+cause, "cause", cause).Fix = []string{scan.CapsFix}
		}
	}
	if env.FownerAccess != nil && !env.FownerAccess() {
		r.add(slog.LevelWarn, "", scan.FownerMsg).Fix = []string{scan.FownerFix}
	}
	if env.LeaseAccess != nil {
		if err := env.LeaseAccess(); err != nil {
			cause := err.Error()
			var b *scan.BlindError
			if errors.As(err, &b) {
				cause = b.Cause
			}
			r.add(slog.LevelError, "", scan.BlindMsg+": "+cause, "cause", cause).Fix = []string{scan.BlindFix}
		}
	}
	if env.Openat2 != nil {
		if err := env.Openat2(); err != nil {
			cause := err.Error()
			var o *scan.Openat2Error
			if errors.As(err, &o) {
				cause = o.Cause
			}
			r.add(slog.LevelError, "", scan.Openat2Msg+": "+cause, "cause", cause).Fix = []string{scan.Openat2Fix}
		}
	}
	if env.SendAccess != nil && !env.SendAccess() {
		r.add(slog.LevelWarn, "", scan.SendBlindMsg).Fix = []string{scan.SendBlindFix}
	}
	if env.KernelShares != nil {
		env.kernelShares = env.KernelShares()
	}
	env.pve = pve.Read(env.PVERoot)

	stateWrite(cfg, env, r)
	st, err := health.Load(health.Path(cfg.StateDir))
	if err != nil {
		r.add(slog.LevelWarn, "", "pool health state unreadable: the next run starts a new baseline", "err", err)
	}
	if env.Running != nil {
		if pid, ok := env.Running(); ok {
			r.running = pid
			r.add(slog.LevelInfo, "", RunningMsg, "pid", pid).Note = true
		}
	}
	for _, n := range mover.UnfinishedNights(cfg.StateDir) {
		if r.running != 0 {
			r.add(slog.LevelInfo, n.Pool, RunningNightMsg, n.Attrs...)
			continue
		}
		r.add(slog.LevelWarn, n.Pool, n.Msg, n.Attrs...)
	}
	safety := mover.Safety{Kmod: r.kmod, Physical: cfg.RewriteFlags.Physical}
	openLong, err := mover.OpenLongFiles(cfg.StateDir)
	if err != nil {
		r.add(slog.LevelWarn, "", "open files state unreadable", "err", err)
	}
	done := map[string]bool{}
	for _, d := range cfg.Datasets {
		pool := d.Pool()
		if done[pool] {
			continue
		}
		done[pool] = true
		start := len(r.Findings)
		row := Row{Name: pool, Type: "pool"}
		pi := checkPool(ctx, c, cfg, env, caps, pool, st.Baseline(pool), &row, r)
		pi.safety = safety
		pi.env = env
		pi.openLong = openLong
		row.Status = r.status(start, false)
		r.Rows = append(r.Rows, row)
		for _, d := range cfg.Datasets {
			if d.Pool() != pool {
				continue
			}
			start := len(r.Findings)
			row := Row{Name: d.Name, Type: "dataset"}
			checkDataset(ctx, c, d, cfg.Names(), pi, &row, r)
			row.Status = r.status(start, !d.IsEnabled())
			r.Rows = append(r.Rows, row)
		}
	}
	checkOtherPoolWindows(ctx, c, cfg, r)
	if !env.ScanFiles {
		r.add(slog.LevelInfo, "", NotScannedMsg).Fix = []string{NotScannedFix}
	}
	return r
}

// Preflight returns the warnings and errors of Run the runs do not log
// in their own words, for the enabled datasets of cfg and their pools:
// rewrite_flags against the kernel module, the special vdevs' state and
// fill, pool errors that do not stop the run, the feature
// physical_rewrite, recordsize and special_small_blocks against
// ssd_value. The runs log them once per run (most users never run check
// after setup). It asks only zpool and zfs (no zdb, no file scan) and
// leaves what it cannot read to the run.
func Preflight(ctx context.Context, c *zfs.Client, cfg *config.Config, env Env) []Finding {
	vs, err := c.Usable(ctx)
	if err != nil {
		return nil
	}
	r := &Report{kmod: vs.Kmod}
	caps := checkRewrite(cfg, r)
	stateWrite(cfg, env, r)
	st, _ := health.Load(health.Path(cfg.StateDir))
	done := map[string]bool{}
	for _, d := range cfg.Datasets {
		if !d.IsEnabled() {
			continue
		}
		if pool := d.Pool(); !done[pool] {
			done[pool] = true
			preflightPool(ctx, c, cfg, env, caps, pool, st.Baseline(pool), r)
		}
		props, err := c.DatasetProps(ctx, d.Name, DatasetPropNames...)
		if err != nil || props["type"].Value != "filesystem" || !datasetValues(d, props, &Row{}, r) {
			continue
		}
		if t, err := c.DatasetTree(ctx, d.Name); err == nil {
			r.Findings = append(r.Findings, TreeRecordsize(d, t.Filesystems)...)
		}
	}
	return slices.DeleteFunc(r.Findings, func(f Finding) bool { return f.Level < slog.LevelWarn })
}

// stateWrite reports a state directory the runs cannot write: they
// refuse to open a window without the night state saved.
func stateWrite(cfg *config.Config, env Env, r *Report) {
	if env.StateWrite == nil || cfg.StateDir == "" || cfg.Off() {
		return
	}
	dir, err := env.StateWrite(cfg.StateDir)
	if err != nil {
		r.add(slog.LevelError, "", mover.StateDirMsg, "state_dir", cfg.StateDir, "err", err).Fix = []string{mover.StateDirFix(dir)}
	}
}

// preflightPool adds the pool findings of Preflight for pool.
func preflightPool(ctx context.Context, c *zfs.Client, cfg *config.Config, env Env,
	caps rewrite.Capabilities, pool string, base *zfs.PoolHealth, r *Report) {
	h, err := c.PoolHealth(ctx, pool)
	if err != nil {
		return
	}
	if health.Gate(h, base).Reason == "" { // else the run's skip says so
		healthErrors(pool, h, base, r)
	}
	vs, err := c.PoolVdevs(ctx, pool)
	if err != nil || !zfs.HasSpecial(vs) {
		return
	}
	specialState(pool, vs, r)
	checkFill(pool, mover.SpecialOf(vs, mover.ReservePct(env.ModuleParam)), r)
	checkPhysical(ctx, c, cfg, caps, pool, r)
}

// checkOtherPoolWindows reports open windows on pools that are not in the
// config: an error if it is a window of zfs-tierd (a configured pool
// imported under another name after a crash: its writes go to the HDDs
// and only recover --all closes it), else a warning (zfs.Unclosed).
func checkOtherPoolWindows(ctx context.Context, c *zfs.Client, cfg *config.Config, r *Report) {
	if len(cfg.Datasets) == 0 {
		return
	}
	ws, err := c.OpenWindows(ctx)
	if err != nil {
		r.add(slog.LevelWarn, "", "cannot list open windows", "err", err)
	}
	for _, u := range c.Unclosed(ctx, Scope(cfg), ws, true) {
		if u.OtherPool {
			r.add(u.Level(), u.Dataset, u.Msg(), "journal", u.Raw).Fix = u.Fix()
		}
	}
}

// Scope is the recovery scope of cfg: its trees, and the windows of its
// unfinished nights.
func Scope(cfg *config.Config) *zfs.Scope {
	s := zfs.NewScope(cfg.Names())
	s.Owned = night.Store{Dir: cfg.StateDir}.Owned
	return s
}

// Container is the report of check inside a container: that error and
// nothing else, like an unsupported ZFS version.
func Container(c container.Result) *Report {
	r := &Report{}
	r.add(slog.LevelError, "", c.Msg()).Fix = []string{container.Fix}
	return r
}

// NotScannedMsg says that check left out the file scan (no --full);
// NotScannedFix scans them.
const (
	NotScannedMsg = "files not scanned"
	NotScannedFix = "zfs-tierd check --full"
)

func checkVersions(ctx context.Context, c *zfs.Client, r *Report) bool {
	// The command's precheck (zfs.Client.Check) has stopped on these
	// already; Usable then returns its result.
	vs, err := c.Usable(ctx)
	if err != nil {
		var u *zfs.Unusable
		if !errors.As(err, &u) {
			u = &zfs.Unusable{Msg: "cannot determine the ZFS version", Err: err}
		}
		var attrs []any
		if u.Err != nil {
			attrs = append(attrs, "err", u.Err)
		}
		f := r.add(slog.LevelError, "", u.Msg, attrs...)
		if u.Fix != "" {
			f.Fix = []string{u.Fix}
		}
		return false
	}
	r.Userland, r.Kmod = vs.Userland.String(), vs.Kmod.String()
	r.kmod = vs.Kmod
	r.add(slog.LevelInfo, "", "ZFS version ok", "userland", vs.Userland.Raw, "kmod", vs.Kmod.Raw)
	return true
}

// checkRewrite reports the rewrite flags the loaded kernel module
// accepts (the mover calls the rewrite ioctl itself; the zfs command's
// rewrite is not used, so only the module version counts).
// clone_shared skip needs none: the block selection leaves cloned blocks
// out (-C is never passed).
func checkRewrite(cfg *config.Config, r *Report) rewrite.Capabilities {
	caps := rewrite.CapabilitiesFor(r.kmod)
	r.add(slog.LevelInfo, "", "rewrite available", "physical_P", caps.Physical)
	rf := cfg.RewriteFlags
	useP := caps.Physical && rf.Physical != "off"
	r.RewriteP = &useP
	if rf.Physical == "on" && !caps.Physical {
		r.add(slog.LevelError, "", "rewrite_flags.physical is on, but the ZFS kernel module has no physical rewrite (-P)")
	}
	return caps
}

// Pool runs the pool checks of Run (vdev layout, fill, physical_rewrite)
// for one pool with the default rewrite_flags, for config.
func Pool(ctx context.Context, c *zfs.Client, env Env, pool string) []Finding {
	r := &Report{}
	cfg := &config.Config{RewriteFlags: config.Rewrite{Physical: "auto"}}
	checkPool(ctx, c, cfg, env, rewrite.Capabilities{}, pool, nil, &Row{}, r)
	return r.Findings
}

type poolInfo struct {
	ok       bool // pool usable, special vdev found
	special  map[uint64]bool
	physical bool // zfs rewrite uses -P on this pool
	safety   mover.Safety
	// probed: the zdb probe ran (once per pool, for the first usable
	// dataset; zdb -bbbbb reads the whole pool).
	probed bool
	env    Env
	// space is the special class (pinned files vs its data limit).
	space mover.Special
	// keep is the keep list (check --full: pins count as pinned bytes).
	keep []mover.KeepEntry
	// openLong are the large files open for writing for nights, per
	// dataset.
	openLong map[string][]mover.OpenLong
}

func checkPool(ctx context.Context, c *zfs.Client, cfg *config.Config, env Env,
	caps rewrite.Capabilities, pool string, base *zfs.PoolHealth, row *Row, r *Report) *poolInfo {
	pi := &poolInfo{}
	exists, err := c.PoolExists(ctx, pool)
	if err != nil {
		r.add(slog.LevelError, pool, "cannot query pool", "err", err)
		return pi
	}
	if !exists {
		f := r.add(slog.LevelError, pool, "pool not imported: its windows are unknown")
		f.Fix = []string{"zpool import " + shell.Quote(pool)}
		return pi
	}

	checkHealth(ctx, c, pool, base, r)
	if len(cfg.Datasets) > 0 { // not for config (Pool)
		checkWindows(ctx, c, cfg, pool, r)
		checkMarkers(ctx, c, cfg, pool, r)
	}

	vs, err := c.TopVdevs(ctx, pool)
	if err != nil {
		f := r.add(slog.LevelError, pool, "cannot read vdev layout", "err", err)
		var lm *zfs.LeafMissingError
		if errors.As(err, &lm) {
			f.Fix = []string{zfs.LeafFix(pool)}
		}
		return pi
	}
	pi.special = zfs.SpecialIDs(vs)
	var types []string
	specials := 0
	for _, v := range vs {
		if v.Class != "special" {
			continue
		}
		specials++
		if !slices.Contains(types, v.Type) {
			types = append(types, v.Type)
		}
	}
	row.Special = strings.Join(types, ",")
	if specials == 0 {
		row.Special = "none"
		f := r.add(slog.LevelError, pool, "no special vdev: tiering needs one")
		f.Fix = []string{fmt.Sprintf("zpool add %s special mirror SSD1 SSD2", shell.Quote(pool))}
		return pi
	}
	r.add(slog.LevelInfo, pool, "special vdev found", "count", specials)
	checkLayout(pool, vs, r)
	r.Findings = append(r.Findings, SpecialAdvice(ctx, c, pool, vs, env, cfg)...)
	if ind := zfs.IndirectIDs(vs); len(ind) > 0 {
		f := r.add(slog.LevelInfo, pool, mover.IndirectPoolMsg, "indirect_vdevs", len(ind))
		f.Note = true
	}
	if len(cfg.Datasets) > 0 { // not for config (Pool)
		checkBclone(ctx, c, pool, cfg.Datasets, r)
	}

	pi.space = mover.SpecialOf(vs, mover.ReservePct(env.ModuleParam))
	if env.ScanFiles && cfg.StateDir != "" {
		// Unreadable: the runs warn about it; here the pins just don't count.
		pi.keep, _ = mover.LoadKeep(cfg.StateDir)
	}
	if pi.space.DataLimit() > 0 {
		// Of the data limit, like status and emergency.start_at.
		fill, used, limit := emergency.FillPct(pi.space), pi.space.Alloc, pi.space.DataLimit()
		row.Fill, row.FillPct, row.FillUsed, row.FillLimit = ui.Fill(used, limit), &fill, &used, &limit
	}
	checkFill(pool, pi.space, r)

	pi.physical = checkPhysical(ctx, c, cfg, caps, pool, r)
	pi.ok = true
	return pi
}

// checkPhysical checks the pool feature physical_rewrite and reports
// whether zfs rewrite uses -P on pool.
func checkPhysical(ctx context.Context, c *zfs.Client, cfg *config.Config, caps rewrite.Capabilities, pool string, r *Report) bool {
	state, known, err := c.PoolFeature(ctx, pool, "physical_rewrite")
	switch {
	case err != nil:
		r.add(slog.LevelError, pool, "cannot read feature physical_rewrite", "err", err)
	case !known:
		r.add(slog.LevelWarn, pool, "ZFS does not know feature physical_rewrite: rewrite runs without -P")
	case state == "disabled":
		lvl := slog.LevelWarn
		if cfg.RewriteFlags.Physical == "on" {
			lvl = slog.LevelError
		}
		f := r.add(lvl, pool, "feature physical_rewrite disabled: moves enlarge incremental sends")
		f.Fix = []string{fmt.Sprintf("zpool set feature@physical_rewrite=enabled %s   # irreversible: older ZFS cannot import", shell.Quote(pool))}
	default:
		physical := caps.Physical && cfg.RewriteFlags.Physical != "off"
		r.add(slog.LevelInfo, pool, "feature physical_rewrite ok", "state", state, "use_P", physical)
		return physical
	}
	return false
}

// checkBclone notes block-cloned data on the pool for its enabled
// datasets of ds, one note per rules.clone_shared value (the same text as
// the plan log), and the extra memory dedup and block cloning cost the
// nightly inventory (the plan's note).
func checkBclone(ctx context.Context, c *zfs.Client, pool string, ds []config.Dataset, r *Report) {
	used, saved, err := c.BcloneUsage(ctx, pool)
	if err != nil {
		r.add(slog.LevelWarn, pool, "cannot read bcloneused/bclonesaved", "err", err)
	} else if used > 0 {
		names := map[bool][]string{}
		for _, d := range ds {
			if d.IsEnabled() && zfs.PoolOf(d.Name) == pool {
				names[d.Rules.SkipClones()] = append(names[d.Rules.SkipClones()], d.Name)
			}
		}
		for _, skip := range []bool{false, true} {
			if len(names[skip]) == 0 {
				continue
			}
			attrs := append(mover.BcloneAttrs(used, saved), "datasets", strings.Join(names[skip], ", "))
			f := r.add(slog.LevelInfo, pool, mover.BcloneNote(skip), attrs...)
			f.Note = true
		}
	}
	dedup, err := c.DedupEntries(ctx, pool)
	if err != nil {
		r.add(slog.LevelWarn, pool, "cannot read the size of the dedup table", "err", err)
	}
	var cloned uint64
	if used > 0 {
		if cloned, err = c.ClonedCount(ctx, pool); err != nil {
			r.add(slog.LevelWarn, pool, "cannot read the size of the block reference table", "err", err)
		}
	}
	if msg, attrs, ok := mover.ZdbExtraNote(pool, dedup, cloned); ok {
		f := r.add(slog.LevelInfo, pool, msg, attrs...)
		f.Note, f.Fix = true, []string{mover.ZdbExtraFix}
	}
}

// checkHealth warns about what makes the mover leave the pool alone: not
// ONLINE, a scrub or resilver running, error counters above zero (a skip
// only once they went up since the last run, base).
func checkHealth(ctx context.Context, c *zfs.Client, pool string, base *zfs.PoolHealth, r *Report) {
	h, err := c.PoolHealth(ctx, pool)
	if err != nil {
		r.add(slog.LevelError, pool, "cannot read pool health", "err", err)
		return
	}
	if h.State != "ONLINE" {
		msg := fmt.Sprintf("pool %s: skipped until ONLINE", h.State)
		if h.State != "DEGRADED" {
			// zfs get leaves a suspended pool out without an error.
			msg += ", its windows are unknown"
		}
		f := r.add(slog.LevelWarn, pool, msg, "state", h.State)
		f.Fix = []string{"zpool status -v " + shell.Quote(pool)}
	}
	if h.Scan != "" {
		f := r.add(slog.LevelWarn, pool, fmt.Sprintf("%s running: pool skipped until done", h.Scan),
			"scan", h.Scan)
		f.Fix = health.Fix(pool, health.Verdict{Reason: h.Scan + " running"})
	}
	switch {
	case h.Removing:
		f := r.add(slog.LevelWarn, pool, "device removal running: pool skipped until done",
			"reason", zfs.RemovalRunning)
		f.Fix = health.Fix(pool, health.Verdict{Reason: zfs.RemovalRunning})
	case h.Expanding:
		f := r.add(slog.LevelWarn, pool, "RAIDZ expansion running: pool skipped until done",
			"reason", zfs.ExpansionRunning)
		f.Fix = health.Fix(pool, health.Verdict{Reason: zfs.ExpansionRunning})
	}
	if h.Checkpoint {
		// With a checkpoint nothing the mover frees on the SSD is freed,
		// every move only grows the pool.
		f := r.add(slog.LevelWarn, pool, "pool has a checkpoint: skipped until it is discarded", "reason", zfs.CheckpointExists)
		f.Fix = health.Fix(pool, health.Verdict{Reason: zfs.CheckpointExists})
	}
	healthErrors(pool, h, base, r)
	if h.Problem() == "" && h.Errors() == 0 {
		r.add(slog.LevelInfo, pool, "pool health ok")
	}
}

// healthErrors warns about the error counters of pool above zero: a skip
// if they went up since the last run (base).
func healthErrors(pool string, h, base *zfs.PoolHealth, r *Report) {
	errs := h.ErrorList()
	if len(errs) == 0 {
		return
	}
	msg := "pool has errors (" + strings.Join(errs, ", ") + ")"
	fix := []string{"zpool status -v " + shell.Quote(pool)}
	if v := health.Gate(&zfs.PoolHealth{State: "ONLINE", GUID: h.GUID, DataErrors: h.DataErrors, Vdevs: h.Vdevs}, base); v.Reason != "" {
		msg += ", up since the last run (" + strings.Join(v.Details, ", ") + "): skipped"
		fix = health.Fix(pool, v)
	} else {
		fix = append(fix, fmt.Sprintf("zpool clear %s   # after fixing the cause", shell.Quote(pool)))
	}
	f := r.add(slog.LevelWarn, pool, msg, "errors", strings.Join(errs, ","))
	f.Fix = fix
}

// LayoutLevel is the level of the vdev layout findings that do not stop
// tiering but limit the pool for good: RAIDZ, mixed ashift, ashift < 12.
const LayoutLevel = slog.LevelWarn

// checkLayout checks the top-level vdevs of a pool with a special vdev:
// redundancy and state of the special vdevs, RAIDZ and ashift. zpool
// remove needs no RAIDZ vdev and the same ashift on all top-level vdevs
// (zpool-remove.8).
func checkLayout(pool string, vs []zfs.TopVdev, r *Report) {
	specialState(pool, vs, r)
	raidz := false
	var data, special []uint64 // distinct ashifts
	low := map[uint64][]string{}
	var lowOrder []uint64
	for _, v := range vs {
		if v.Class == "normal" && strings.HasPrefix(v.Type, "raidz") {
			raidz = true
		}
		if v.Ashift == 0 || (v.Class != "normal" && v.Class != "special") {
			continue
		}
		if v.Class == "special" && !slices.Contains(special, v.Ashift) {
			special = append(special, v.Ashift)
		}
		if v.Class == "normal" && !slices.Contains(data, v.Ashift) {
			data = append(data, v.Ashift)
		}
		if v.Ashift < 12 {
			if _, seen := low[v.Ashift]; !seen {
				lowOrder = append(lowOrder, v.Ashift)
			}
			low[v.Ashift] = append(low[v.Ashift], v.Name)
		}
	}
	if raidz {
		r.add(LayoutLevel, pool, "pool has a RAIDZ vdev: the special vdev can never be removed again")
	}
	if all := slices.Compact(slices.Sorted(slices.Values(append(slices.Clone(data), special...)))); len(all) > 1 {
		r.add(LayoutLevel, pool, fmt.Sprintf("ashift differs (data %s, special %s): no vdev can be removed",
			joinUints(data), joinUints(special)), "data_ashift", joinUints(data), "special_ashift", joinUints(special))
	}
	for _, a := range lowOrder {
		r.add(LayoutLevel, pool, fmt.Sprintf("ashift %d on %s: slow on 4K disks",
			a, strings.Join(low[a], ", ")), "ashift", a, "vdevs", strings.Join(low[a], ","))
	}
}

// specialState reports the special vdevs that are not ONLINE
// (redundancy: SpecialAdvice).
func specialState(pool string, vs []zfs.TopVdev, r *Report) {
	for _, v := range vs {
		if v.Class == "special" && v.State != "ONLINE" {
			r.add(slog.LevelError, pool,
				fmt.Sprintf("special vdev %s is %s: if it fails, the WHOLE POOL is lost", v.Name, v.State),
				"vdev", v.Name, "state", v.State)
		}
	}
}

func joinUints(vs []uint64) string {
	s := make([]string, len(vs))
	for i, v := range vs {
		s[i] = strconv.FormatUint(v, 10)
	}
	if len(s) == 0 {
		return "?"
	}
	return strings.Join(s, "/")
}

// checkFill warns when the special vdev sp reached its data limit (the
// share ZFS keeps for metadata aside): from there on new data blocks go
// to the HDDs. The fill is in percent of the data limit.
func checkFill(pool string, sp mover.Special, r *Report) {
	if sp.DataLimit() == 0 {
		return
	}
	fill := emergency.FillPct(sp)
	attrs := []any{"fill_pct", fmt.Sprintf("%.1f", fill), "data_limit_pct", fmt.Sprintf("%.0f", 100-sp.ReservePct)}
	if sp.Full() {
		r.add(slog.LevelWarn, pool, fmt.Sprintf("SSD at %.0f%% of its data limit: new writes go to the HDDs", fill), attrs...)
		return
	}
	r.add(slog.LevelInfo, pool, "SSD fill", attrs...)
}

// DatasetPropNames are the properties EvalDataset needs.
var DatasetPropNames = []string{"type", "mounted", "keystatus", "keyformat", "encryptionroot", "recordsize", zfs.PropSpecialSmallBlocks, zfs.PropWindow,
	"checksum", "compression", "dedup", "readonly"}

func checkDataset(ctx context.Context, c *zfs.Client, d config.Dataset, configured []string, pi *poolInfo, row *Row, r *Report) {
	name := d.Name
	if !d.IsEnabled() {
		r.add(slog.LevelInfo, name, "disabled in the config")
	}
	props, err := c.DatasetProps(ctx, name, DatasetPropNames...)
	if zfs.IsNotExist(err) {
		r.add(slog.LevelError, name, "dataset does not exist")
		return
	}
	if err != nil {
		r.add(slog.LevelError, name, "cannot read dataset properties", "err", err)
		return
	}
	usable := evalDataset(d, props, row, r)
	if props["type"].Value == "filesystem" {
		if !checkTree(ctx, c, d, props[zfs.PropSpecialSmallBlocks].Source, configured, pi, row, r) {
			usable = false
		}
	}
	if !pi.ok || !usable {
		return
	}
	if !pi.probed {
		pi.probed = true
		probe(ctx, c, zfs.PoolOf(name), pi.special, r)
	}
}

// checkTree reports the tree of a configured dataset: its filesystems,
// overlaps with other configured datasets, members the mover skips and
// zvols that stay on the SSD. It returns false if the mover refuses the
// root (RewriteSafety).
func checkTree(ctx context.Context, c *zfs.Client, d config.Dataset, ssbSource string, configured []string,
	pi *poolInfo, row *Row, r *Report) bool {
	name := d.Name
	t, err := c.DatasetTree(ctx, name)
	if err != nil {
		r.add(slog.LevelError, name, "cannot read the dataset tree", "err", err)
		return true
	}
	if err := mover.ResolveLegacy(pi.env.MountInfo, t); err != nil {
		r.add(slog.LevelError, name, "cannot read the mount table", "err", err)
		return true
	}
	row.Filesystems = len(t.Filesystems)
	members := make([]string, len(t.Filesystems))
	for i, n := range t.Filesystems {
		members[i] = n.Name
	}
	r.add(slog.LevelInfo, name, "dataset tree", "filesystems", len(members), "members", strings.Join(members, ","))

	r.Findings = append(r.Findings, TreeRecordsize(d, t.Filesystems)...)

	inner, outer := t.Overlap(configured), zfs.InsideOf(name, ssbSource, configured)
	if err := mover.OverlapError(name, inner, outer); err != nil {
		f := r.add(slog.LevelError, name, err.Error())
		for _, n := range inner {
			f.Fix = append(f.Fix, fmt.Sprintf("zfs set special_small_blocks=VALUE %s   # set it locally", shell.Quote(n)))
		}
		if len(outer) > 0 {
			f.Fix = append(f.Fix, fmt.Sprintf("zfs set special_small_blocks=VALUE %s   # set it locally", shell.Quote(name)))
		}
	}

	// The snapshots: shared-block notes and replication targets.
	shared, err := mover.LoadShared(ctx, c, t, d.Rules)
	if err != nil {
		r.add(slog.LevelError, d.Name, "cannot read the tree's snapshots: skipped", "err", err)
	}
	rootOK := true
	if rt := mover.ReplicationTarget(t.Filesystems[0], shared[name]); rt != "" {
		f := r.add(slog.LevelWarn, name, rt+", skipped", "reason", rt, "status", mover.ReplicationStatus)
		f.Fix = []string{mover.ReplicationFix(name)}
		f.Short = "replication target (zfs receive)"
		rootOK = false
	}
	for _, n := range t.Filesystems[1:] {
		sk := mover.MemberSkip(n, shared[n.Name])
		if sk == nil || sk.Quiet {
			continue
		}
		lvl := slog.LevelWarn
		if sk.Info {
			lvl = slog.LevelInfo
		}
		f := r.add(lvl, name, fmt.Sprintf("%s: %s, skipped", n.Name, sk.Reason),
			"member", n.Name, "reason", sk.Reason, "status", sk.Status)
		f.Note = sk.Info
		switch {
		case sk.Status == "locked":
			f.Fix = []string{unlockFix(n.Name, n.Props)}
		case sk.Reason == mover.LegacyReason:
			f.Fix = []string{fmt.Sprintf("mount -t zfs %s DIR", shell.Quote(n.Name))}
		case sk.Status == "unmounted":
			f.Fix = []string{mover.MountFix(n.Name)}
		case sk.Fix != "":
			f.Fix = []string{sk.Fix}
		default:
			f.Fix = []string{fmt.Sprintf("zfs set special_small_blocks=0 %s   # leave it out of the tree", shell.Quote(n.Name))}
		}
	}

	if zv := mover.SSDVolumes(t); len(zv) > 0 {
		list := zv
		if len(list) > mover.MaxZvolFixes {
			list = append(slices.Clone(list[:mover.MaxZvolFixes]), "...")
		}
		f := r.add(slog.LevelWarn, name, fmt.Sprintf("%s: %s", mover.ZvolMsg, strings.Join(list, ", ")),
			"count", len(zv))
		f.Fix = mover.ZvolFixes(zv)
	}
	for _, g := range mover.GuestStores(t, pi.env.pve, pi.env.MountInfo) {
		where := "pool " + g.Storage.Pool
		if g.Storage.Type == "dir" {
			where = "path " + g.Storage.Path
		}
		msg := fmt.Sprintf("%s: storage %s (%s, %s)", mover.GuestStorageMsg, g.Storage.ID, g.Storage.Type, where)
		if len(g.Guests) > 0 {
			msg += "; guests: " + mover.GuestList(g.Guests)
		}
		f := r.add(slog.LevelWarn, name, msg, "storage", g.Storage.ID)
		if fix := mover.GuestFix(name, g); fix != "" {
			f.Fix = []string{fix}
		}
	}

	r.Findings = append(r.Findings, RewriteSafety(d, t.Filesystems, pi.safety, pi.physical)...)
	if shared != nil {
		sharedNotes(d, t, shared, r)
	}
	if long := pi.openLong[name]; len(long) > 0 {
		// Counted over the nights by the runs.
		var first []string
		for _, l := range long[:min(len(long), 5)] {
			first = append(first, fmt.Sprintf("%s (%d nights)", l.Path, l.Nights))
		}
		attrs := mover.OpenLongAttrs(name, long)
		r.add(slog.LevelWarn, name, fmt.Sprintf("%s: %s", mover.OpenLongMsg, strings.Join(first, ", ")), attrs...)
	}
	mps := make([]string, 0, len(t.Filesystems))
	for _, n := range t.Filesystems {
		if mp := n.Props["mountpoint"].Value; filepath.IsAbs(mp) {
			mps = append(mps, mp)
		}
	}
	for _, m := range mover.KernelShareMsgs(name, mps, pi.env.kernelShares) {
		f := r.add(m.Level, name, m.Text, m.Attrs...)
		f.Note = true
		if m.Fix != "" {
			f.Fix = []string{m.Fix}
		}
	}
	if pi.safety.Refuse(name, t.Filesystems[0].Props) != nil {
		rootOK = false
	}
	if !checkMembers(ctx, c, d, t, shared, pi, r) {
		rootOK = false
	}
	return rootOK
}

// sharedNotes reports the snapshots and clones of the tree members the
// mover processes with the notes the plan logs: blocks shared with a
// clone origin or a snapshot that has clones are never moved; snapshots
// hold space (usedbysnapshots, ages).
func sharedNotes(d config.Dataset, t *zfs.Tree, shared map[string]*mover.Shared, r *Report) {
	for _, n := range t.Filesystems {
		if mover.MemberSkip(n, shared[n.Name]) != nil {
			continue
		}
		for _, note := range shared[n.Name].Notes(n.Name, time.Now()) {
			f := r.add(slog.LevelInfo, d.Name, note.Text(), append([]any{"dataset", d.Name}, note.Attrs...)...)
			f.Note = true
		}
		// Little room for what a move could add.
		if note := mover.SpaceNote(t, n.Name, shared[n.Name]); note != nil {
			f := r.add(slog.LevelInfo, d.Name, note.Text(), append([]any{"dataset", d.Name}, note.Attrs...)...)
			f.Note = true
		}
	}
}

// checkMembers checks what the mover finds on every tree member it
// processes (the root included; members MemberSkip or Safety skip are
// reported above): the mountpoint must show the member, and files zfs
// rewrite can never process are reported, with the messages the plan
// logs. It returns false if the root's mountpoint shows something else.
func checkMembers(ctx context.Context, c *zfs.Client, d config.Dataset, t *zfs.Tree, shared map[string]*mover.Shared, pi *poolInfo, r *Report) bool {
	env := pi.env
	rootOK := true
	var scanned []*mover.Member
	rootMp := t.Filesystems[0].Props["mountpoint"].Value
	for _, n := range t.Filesystems {
		if mover.MemberSkip(n, shared[n.Name]) != nil {
			continue
		}
		mp := n.Props["mountpoint"].Value
		if env.MountInfo != "" {
			if err := mover.MountCheck(env.MountInfo, n.Name, mp); err != nil {
				msg := fmt.Sprintf("%s: %v, skipped", n.Name, err)
				if n.Name == d.Name {
					msg = fmt.Sprintf("%v, skipped", err)
					rootOK = false
				}
				f := r.add(slog.LevelWarn, d.Name, msg, "member", n.Name, "reason", err.Error())
				f.Fix = []string{"findmnt " + shell.Quote(mp) + "   # what is mounted there"}
				if fix := mover.MountedElsewhereFix(env.MountInfo, n.Name, mp); fix != "" {
					f.Fix = []string{fix}
				}
				f.Short = err.Error()
				continue
			}
		}
		if !env.ScanFiles {
			continue
		}
		m := mover.NewMember(rootMp, n.Name, mp)
		m.Fold = mover.Fold(n.Props)
		m.GUID = mover.NodeGUID(n)
		var err error
		if m.Tree, err = scan.Walk(mp); err != nil {
			r.add(slog.LevelWarn, d.Name, "directory scan failed, member skipped", "member", n.Name, "err", err)
			continue
		}
		scanned = append(scanned, m)
		for _, u := range mover.UnreadableReport(d.Name, d.Pool(), m, m.Tree.Unreadable) {
			f := r.add(u.Level, d.Name, u.Text, u.Attrs...)
			f.Fix = []string{u.Fix}
		}
		if m.OverQuota, err = c.OverQuota(ctx, n.Name); err != nil {
			r.add(slog.LevelWarn, d.Name, "cannot read user and group quotas", "member", n.Name, "err", err)
		}
		for _, u := range m.Unmovable(d.Rules) {
			f := r.add(slog.LevelWarn, d.Name, u.Text(m), u.Attrs(d.Name, m)...)
			if u.Fix != "" {
				f.Fix = []string{u.Fix}
			}
		}
	}
	if env.ScanFiles {
		scanFindings(d, rootMp, scanned, pi.space, pi.keep, r)
	}
	return rootOK
}

// scanFindings reports what check --full finds in the scanned members
// with the messages of the plan log: pinned patterns that match nothing,
// pinned files (rules.pinned and pins of keep) that do not fit the
// special class (by their size; the plan counts the inventory's bytes)
// and files created or modified in the future.
func scanFindings(d config.Dataset, rootMp string, ms []*mover.Member, sp mover.Special, keep []mover.KeepEntry, r *Report) {
	add := func(m mover.PatternMsg) {
		f := r.add(m.Level, d.Name, m.Text, m.Attrs...)
		if m.Fix != "" {
			f.Fix = []string{m.Fix}
		}
		f.Note = m.Level == slog.LevelInfo
	}
	for _, m := range mover.PinnedReport(d.Name, rootMp, d.Rules.Pinned, mover.PinnedCounts(d.Rules.Pinned, ms)) {
		add(m)
	}
	pinned, future, first := mover.ScanTotals(d.Rules.Pinned, ms, time.Now())
	pinned += mover.ScanPinBytes(keep, d.Name, d.Rules.Pinned, ms)
	if m := mover.PinnedFit(d.Name, pinned, sp); m != nil {
		add(*m)
	}
	if future > 0 {
		r.add(slog.LevelWarn, d.Name, fmt.Sprintf("%s: %d files (%s)", mover.FutureAgeMsg, future, strings.Join(first, ", ")),
			"files", future, "first", first)
	}
}

// RewriteSafety checks the filesystems of d's tree (the root included)
// against the known zfs rewrite bugs: an error for every one the mover
// refuses (rewrite has no effect, or encrypted while
// rewrite_flags.physical is on), and a note listing the encrypted ones
// that are moved without -P while the pool uses -P (physical).
func RewriteSafety(d config.Dataset, nodes []zfs.TreeNode, s mover.Safety, physical bool) []Finding {
	r := &Report{}
	var noP []string
	for _, n := range nodes {
		if rf := s.Refuse(n.Name, n.Props); rf != nil {
			f := r.add(slog.LevelError, d.Name, rf.Msg, "member", n.Name)
			f.Fix = rf.Fix
			f.Short = rf.Short
			if n.Name != d.Name {
				f.Short = n.Name + ": " + rf.Short
			}
			continue
		}
		if physical && s.NoPhysical(n.Props) {
			noP = append(noP, n.Name)
		}
	}
	if len(noP) > 0 {
		f := r.add(slog.LevelInfo, d.Name, "encrypted, moved without -P: "+strings.Join(noP, ", "),
			"members", strings.Join(noP, ","))
		f.Note = true
	}
	return r.Findings
}

// EvalDataset applies the dataset rules of check to the properties of d
// (DatasetPropNames, with source), without the zdb probe. A dataset
// without findings at warning level or above is ready for tiering.
func EvalDataset(d config.Dataset, props map[string]zfs.Prop) []Finding {
	r := &Report{}
	evalDataset(d, props, &Row{}, r)
	return r.Findings
}

// checkWindows reports open windows on the datasets of pool that are not
// configured (configured ones: evalDataset). Recovery closes those below
// a configured dataset; it leaves the others open and reports them
// (zfs.Unclosed): only configured datasets get windows from zfs-tierd,
// anyone allowed to set user properties can set a journal elsewhere.
func checkWindows(ctx context.Context, c *zfs.Client, cfg *config.Config, pool string, r *Report) {
	ws, err := c.OpenWindows(ctx)
	if err != nil {
		r.add(slog.LevelError, pool, "cannot list open windows", "err", err)
		if len(ws) == 0 {
			return
		}
	}
	configured := cfg.Names()
	var here []zfs.OpenWindow
	for _, w := range ws {
		if zfs.PoolOf(w.Dataset) == pool && !slices.Contains(configured, w.Dataset) {
			here = append(here, w)
		}
	}
	sc := Scope(cfg)
	for _, w := range here {
		if sc.Contains(w.Dataset) {
			if _, err := zfs.ParseJournal(w.Raw); err == nil {
				windowFinding(w.Dataset, w.Raw, false, r)
			}
		}
	}
	for _, u := range c.Unclosed(ctx, sc, here, false) {
		r.add(u.Level(), u.Dataset, u.Msg(), "journal", u.Raw).Fix = u.Fix()
	}
	// Journals that came with zfs receive.
	rws, err := c.ReceivedWindows(ctx)
	if err != nil {
		r.add(slog.LevelWarn, pool, "cannot list received window journals", "err", err)
		return
	}
	for _, w := range rws {
		if zfs.PoolOf(w.Dataset) != pool {
			continue
		}
		attrs := []any{"dataset", w.Dataset, "journal", w.Journal}
		if w.SSB != "" {
			attrs = append(attrs, "special_small_blocks", w.SSB)
		}
		f := r.add(slog.LevelWarn, w.Dataset, zfs.ReceivedMsg, attrs...)
		f.Fix = w.Fix()
	}
}

// checkMarkers reports the pending correction markers of pool: members
// recorded as away during a night, markers of another pool, invalid or
// unrecorded ones and ones outside the configured trees
// (mover.MarkerState.Reports).
func checkMarkers(ctx context.Context, c *zfs.Client, cfg *config.Config, pool string, r *Report) {
	recs, err := night.AwayStore{Dir: cfg.StateDir}.Load()
	if err != nil {
		f := r.add(slog.LevelWarn, pool, mover.AwayUnreadableMsg, "err", err)
		f.Fix = []string{"zfs-tierd run-once   # removes the unreadable record"}
	}
	states, err := mover.PoolMarkers(ctx, c, cfg.Datasets, scan.MountInfo, pool, recs)
	if err != nil {
		r.add(slog.LevelWarn, pool, "cannot list correction markers", "err", err)
		return
	}
	for _, s := range states {
		for _, m := range s.Reports() {
			f := r.add(m.Level, s.Dataset, m.Msg, m.Attrs...)
			if m.Fix != "" {
				f.Fix = []string{m.Fix}
			}
		}
	}
}

// windowFinding reports the open window of dataset (root: a configured
// dataset) with its journal: a warning with `zfs-tierd recover` as the
// fix; an unreadable journal like recovery reports it (zfs.Unclosed).
func windowFinding(dataset, journal string, root bool, r *Report) *Finding {
	if _, err := zfs.ParseJournal(journal); err != nil {
		u := zfs.Unclosed{OpenWindow: zfs.OpenWindow{Dataset: dataset, Raw: journal}, Inside: true, Root: root}
		f := r.add(u.Level(), dataset, u.Msg(), "journal", journal)
		f.Fix = u.Fix()
		return f
	}
	if r.running != 0 {
		return r.add(slog.LevelInfo, dataset, RunningWindowMsg, "journal", journal, "pid", r.running)
	}
	f := r.add(slog.LevelWarn, dataset, "window open: new writes go to the HDDs", "journal", journal)
	f.Fix = []string{"zfs-tierd recover"}
	return f
}

// evalDataset adds the property findings of d to r. usable is false if
// the mover would skip the dataset (wrong type, locked, not mounted,
// unreadable values).
func evalDataset(d config.Dataset, props map[string]zfs.Prop, row *Row, r *Report) (usable bool) {
	name := d.Name
	if t := props["type"].Value; t != "filesystem" {
		f := r.add(slog.LevelError, name, "is a "+t+", not a filesystem", "type", t)
		f.Short = "is a " + t + ", not a filesystem"
		return false
	}
	if w := props[zfs.PropWindow]; w.Source == "local" {
		f := windowFinding(name, w.Value, true, r)
		f.Short = "window open"
		if r.running != 0 && f.Level == slog.LevelInfo {
			f.Short = "window of the run in progress"
		}
	}

	usable = true
	if props["keyformat"].Value == "passphrase" {
		f := r.add(slog.LevelInfo, name, "passphrase key: skipped after a reboot until loaded")
		f.Note = true
	}
	if props["keystatus"].Value == "unavailable" {
		f := r.add(slog.LevelWarn, name, "locked, skipped")
		f.Fix = []string{unlockFix(name, props)}
		f.Short = "locked"
		usable = false
	} else if props["mounted"].Value != "yes" {
		f := r.add(slog.LevelWarn, name, "not mounted, skipped")
		f.Fix = []string{mover.MountFix(name)}
		f.Short = "not mounted"
		usable = false
	} else if props["readonly"].Value == "on" && props["readonly"].Source == "temporary" {
		// A read-only pool import (or mount): zfs set readonly=off
		// cannot change it.
		pool := shell.Quote(zfs.PoolOf(name))
		f := r.add(slog.LevelWarn, name, TemporaryReadonlyMsg)
		f.Fix = []string{"zpool export " + pool + " && zpool import " + pool + "   # if a read-only import",
			"zfs unmount " + shell.Quote(name) + " && zfs mount " + shell.Quote(name) + "   # if a read-only mount"}
		f.Short = "read-only import or mount"
		usable = false
	} else if props["readonly"].Value == "on" {
		// zfs rewrite can't write there.
		f := r.add(slog.LevelWarn, name, mover.ReadonlyReason+", skipped")
		f.Fix = []string{"zfs set readonly=off " + shell.Quote(name) + "   # unless a replication target"}
		f.Short = "readonly=on"
		usable = false
	}
	return datasetValues(d, props, row, r) && usable
}

// datasetValues adds the findings of the recordsize and
// special_small_blocks of d against its ssd_value. It returns false if
// they cannot be read.
func datasetValues(d config.Dataset, props map[string]zfs.Prop, row *Row, r *Report) bool {
	name := d.Name
	rs, err1 := strconv.ParseUint(props["recordsize"].Value, 10, 64)
	ssb, err2 := strconv.ParseUint(props[zfs.PropSpecialSmallBlocks].Value, 10, 64)
	if err2 == nil {
		row.SSB, row.SSBBytes = ui.Prop(ssb), &ssb
	}
	if err1 != nil || err2 != nil {
		f := r.add(slog.LevelError, name, fmt.Sprintf("unexpected recordsize %q or special_small_blocks %q",
			props["recordsize"].Value, props[zfs.PropSpecialSmallBlocks].Value),
			"recordsize", props["recordsize"].Value, "special_small_blocks", props[zfs.PropSpecialSmallBlocks].Value)
		f.Short = "unreadable recordsize or special_small_blocks"
		return false
	}
	want := uint64(d.SSDValue)
	if ssb != want && props[zfs.PropWindow].Source != "local" {
		f := r.add(slog.LevelWarn, name, fmt.Sprintf("special_small_blocks is %s, config says %s",
			ui.Prop(ssb), d.SSDValue.String()),
			"special_small_blocks", ui.Prop(ssb), "ssd_value", d.SSDValue.String())
		f.Fix = []string{fmt.Sprintf("zfs set special_small_blocks=%s %s", d.SSDValue.ZFS(), shell.Quote(name))}
		f.Short = fmt.Sprintf("special_small_blocks is %s (needs %s)", ui.Prop(ssb), d.SSDValue.String())
		if ssb == 0 {
			f.Short = "special_small_blocks not set"
		}
	}
	recordsizeFindings(d, name, rs, r)
	if rs < 1<<20 {
		f := r.add(slog.LevelInfo, name, fmt.Sprintf("recordsize %s: slower inventory",
			ui.Prop(rs)), "recordsize", ui.Prop(rs))
		f.Note = true
	}
	return true
}

// recordsizeFindings warns if recordsize rs of the tree member name of
// d is above ssd_value: such blocks never fit the SSD rule (a block goes
// to the special vdev if its size <= special_small_blocks).
func recordsizeFindings(d config.Dataset, name string, rs uint64, r *Report) {
	want := uint64(d.SSDValue)
	if rs <= want {
		return
	}
	f := r.add(slog.LevelWarn, d.Name, fmt.Sprintf("recordsize %s of %s above ssd_value %s: its blocks go to the HDDs",
		ui.Prop(rs), name, d.SSDValue.String()),
		"member", name, "recordsize", ui.Prop(rs), "ssd_value", d.SSDValue.String())
	f.Short = fmt.Sprintf("recordsize %s of %s is above special_small_blocks %s", ui.Prop(rs), name, d.SSDValue.String())
	if name == d.Name {
		f.Short = fmt.Sprintf("recordsize %s is above special_small_blocks %s", ui.Bytes(rs), d.SSDValue.String())
	}
	f.Fix = []string{
		fmt.Sprintf("zfs set special_small_blocks=%s %s   # and ssd_value in the config", config.Size(rs).ZFS(), shell.Quote(d.Name)),
	}
}

// TreeRecordsize checks the recordsize of the members of d's tree (not
// the root itself, see EvalDataset) against ssd_value. nodes need the
// recordsize property.
func TreeRecordsize(d config.Dataset, nodes []zfs.TreeNode) []Finding {
	r := &Report{}
	for _, n := range nodes {
		if n.Name == d.Name {
			continue
		}
		if rs, err := strconv.ParseUint(n.Props["recordsize"].Value, 10, 64); err == nil {
			recordsizeFindings(d, n.Name, rs, r)
		}
	}
	return r.Findings
}

// probe starts the inventory of pool (zdb -bbbbb -L) and parses its first
// plain-file data blocks to see that zdb works on the pool and its format
// is understood. Once per pool: the inventory reads the whole pool.
func probe(ctx context.Context, c *zfs.Client, pool string, special map[uint64]bool, r *Report) {
	res, err := c.InventoryProbe(ctx, pool, special)
	var fe *zfs.FormatError
	switch {
	case err == nil:
		r.add(slog.LevelInfo, pool, "zdb inventory probe ok", "block_lines", res.Lines, "file_blocks", res.FileBlocks, "ssd_blocks", res.SSDBlocks)
	case killed(err, pool, r):
	case errors.As(err, &fe):
		r.add(slog.LevelError, pool, "zdb output not understood: pool skipped", "err", err)
	default:
		r.add(slog.LevelError, pool, "zdb inventory failed: pool skipped", "err", err)
	}
}

// killed adds the out-of-memory error with its hint and fix if zdb was
// SIGKILLed from outside, and reports whether it was.
func killed(err error, pool string, r *Report) bool {
	msg, _, ok := zfs.Killed(err)
	if ok {
		f := r.add(slog.LevelError, pool, msg+": pool skipped")
		f.Fix = zfs.OOMFix
	}
	return ok
}

// unlockFix suggests loading the key and mounting. "zfs mount -l" loads
// the key of the encryption root (zfs load-key on a child fails with "Keys
// must be loaded for encryption root"), asks for a passphrase if needed
// and mounts, all in one step (measured 2026-12-04, ZFS 2.4.4).
func unlockFix(name string, props map[string]zfs.Prop) string {
	fix := "zfs mount -l " + shell.Quote(name)
	if props["keyformat"].Value != "passphrase" {
		return fix
	}
	root := props["encryptionroot"].Value
	if root == "" || root == "-" || root == name {
		return fix + "   # asks for the passphrase"
	}
	return fix + "   # asks for the passphrase of " + root
}
