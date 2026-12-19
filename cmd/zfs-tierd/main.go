// Command zfs-tierd moves files from the SSD special vdev to the HDDs of a
// ZFS pool.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"zfs-tierd/internal/caps"
	"zfs-tierd/internal/check"
	"zfs-tierd/internal/config"
	"zfs-tierd/internal/container"
	"zfs-tierd/internal/lock"
	"zfs-tierd/internal/logx"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/rewrite"
	"zfs-tierd/internal/runlog"
	"zfs-tierd/internal/shell"
	"zfs-tierd/internal/suggest"
	"zfs-tierd/internal/ui"
	"zfs-tierd/internal/zfs"
)

func main() {
	// The hidden child that runs the rewrite ioctls (rewrite.Runner):
	// before anything else, its stdout is the result protocol.
	if len(os.Args) == 2 && os.Args[1] == rewrite.ChildCommand {
		os.Exit(rewrite.Main())
	}
	os.Exit(run(os.Args[1:]))
}

// opts are the parsed command line.
type opts struct {
	cmd                     *command
	args                    []string // after the command
	logFormat, lock, config string
	stateDir                string
	debug, now, verbose     bool
	allowUnsafePaths        bool
	emergency               bool // run-once --emergency
	all, full               bool
	recoverInterval         time.Duration
	// minAge is --min-age (run-once); nil: the config's.
	minAge *config.Duration
	// move; dryRun also run-once
	to, dataset string
	yes, dryRun bool
	guide       bool // help --guide
	json        bool // dataset, config, check, status, explain, pins, run-once --dry-run
	days        int  // status --days
	short       bool // status --short

	// untilArg is move --until as given, until the time it names.
	untilArg string
	until    time.Time
}

func run(args []string) int {
	ignoreSIGPIPE()
	o, code, done := parseCLI(args, os.Stdout, os.Stderr)
	if done {
		return code
	}
	if o.cmd.name == "help" {
		// Like --help: any user, no logging setup.
		return showGuide(os.Stdout, os.Stderr, logx.IsTerminal(os.Stdout), os.Getenv, exec.LookPath, o.args...)
	}
	level := slog.LevelInfo
	if o.debug {
		level = slog.LevelDebug
	}
	// Human output (tables on stdout, only warnings and errors logged to
	// stderr) unless under journald or with --log-format text|json.
	human, err := logx.Human(os.Stderr, o.logFormat)
	if err != nil {
		return usageError(os.Stderr, o.cmd, err.Error())
	}
	var out *ui.Out // nil: log only
	var log *slog.Logger
	if o.json {
		// The document is the output: only warnings and errors are logged.
		lvl := slog.LevelWarn
		if o.debug {
			lvl = slog.LevelDebug
		}
		if human {
			log = slog.New(logx.NewPretty(os.Stderr, lvl, logx.IsTerminal(os.Stderr) && os.Getenv("NO_COLOR") == ""))
		} else if log, err = logx.New(os.Stderr, o.logFormat, lvl); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
	} else if human && o.cmd.name == "daemon" {
		// The daemon prints events, not tables: readable log lines with
		// a time, at info level.
		color := logx.IsTerminal(os.Stderr) && os.Getenv("NO_COLOR") == ""
		log = slog.New(logx.NewPretty(os.Stderr, level, color).WithTime(time.TimeOnly))
	} else if human {
		color := logx.IsTerminal(os.Stdout) && os.Getenv("NO_COLOR") == ""
		out = ui.New(os.Stdout, os.Stderr, logx.IsTerminal(os.Stdout), color, o.verbose)
		out.SetWidth(func() int { return ui.TermWidth(os.Stdout) })
		lvl := slog.LevelWarn
		if o.debug {
			lvl = slog.LevelDebug
		}
		log = slog.New(logx.NewPretty(out.LogWriter(), lvl, logx.IsTerminal(os.Stderr) && os.Getenv("NO_COLOR") == ""))
	} else if log, err = logx.New(os.Stderr, o.logFormat, level); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}

	allowUnsafePaths, unsafeLog = o.allowUnsafePaths, log

	if o.cmd.name == "completion" {
		// Runs as any user (shell setup); the script goes to stdout.
		if err := writeCompletion(os.Stdout, o.args[0]); err != nil {
			log.Error("cannot write completion", "err", err)
			return 1
		}
		return 0
	}
	if code, refused := refuseContainer(log, out, o.cmd.fullName(), detectContainer); refused {
		return code
	}
	// Every other command runs as root: the tool needs zfs set, zfs
	// rewrite, zdb and /proc, and its config belongs to root as well.
	if os.Geteuid() != 0 {
		logNotRoot(log, o.cmd.fullName(), args)
		return 1
	}
	// A run from a shell gets the limits of the unit too, and so do zfs,
	// zdb and the rewrite child. Not fatal: without the drop the tool
	// works as before (recover must always run).
	if err := caps.Limit(); err != nil {
		log.Debug("cannot limit the capabilities", "err", err)
	}

	if o.cmd.name == "daemon" {
		// Handles its own signals (SIGHUP reloads).
		return cmdDaemon(log, newZFS(log), o.config, o.stateDir, o.lock, o.recoverInterval)
	}

	ctx, stop := signalContext()
	defer stop()
	return stoppedExit(ctx, log, o.cmd.fullName(), runCommand(ctx, log, out, o))
}

// stoppedExit is the exit code of command after it returned code: a
// command (not the daemon) stopped by SIGINT/SIGTERM/SIGHUP exits 128 +
// the signal number (130, 143, 129), also after an ERROR: a wrapper must
// be able to tell "stopped" from "failed"; the log has the errors.
func stoppedExit(ctx context.Context, log *slog.Logger, command string, code int) int {
	if sig, ok := stopSignalOf(ctx); ok {
		code = 128 + int(sig)
		log.Warn("stopped by signal", "command", command, "signal", signalName(sig), "exit_code", code)
	}
	return code
}

// logNotRoot logs that cmd needs root; the fix repeats the command line
// args under sudo.
func logNotRoot(log *slog.Logger, cmd string, args []string) {
	words := []string{"sudo", "zfs-tierd"}
	for _, a := range args {
		words = append(words, shell.Quote(a))
	}
	log.Error(cmd+" needs root", "fix", strings.Join(words, " "))
}

// newZFS returns a client for the real tools that logs its DEBUG lines
// to log; a variable for the tests.
var newZFS = func(log *slog.Logger) *zfs.Client {
	c := zfs.New()
	c.Log = log
	return c
}

// runCommand runs every command but completion and daemon.
func runCommand(ctx context.Context, log *slog.Logger, out *ui.Out, o opts) int {
	c := newZFS(log)
	if needsZFS(o.cmd.fullName()) && !zfsReady(ctx, log, c) {
		return 1
	}
	var jsonOut io.Writer
	if o.json {
		jsonOut = os.Stdout
	}
	writerLock = o.lock
	switch o.cmd.fullName() {
	case "dataset":
		return cmdDataset(ctx, log, out, c, o.config, jsonOut)
	case "dataset add":
		return cmdDatasetAdd(ctx, log, out, c, o.config, o.yes, o.args)
	case "dataset remove":
		return cmdDatasetRemove(ctx, log, out, c, o.config, o.args)
	case "config":
		return cmdConfig(log, out, o.config, jsonOut)
	case "config edit":
		return cmdConfigEdit(ctx, log, out, o.config)
	case "config set":
		return cmdConfigSet(log, out, o.config, o.args)
	case "config get":
		return cmdConfigGet(log, os.Stdout, o.config, o.args)
	case "recover":
		return cmdRecover(ctx, log, out, c, o.config, o.stateDir, o.lock, o.all)
	case "check":
		cfg, ok := loadConfig(log, o.config, o.stateDir)
		if !ok {
			return 1
		}
		return cmdCheck(ctx, log, out, c, cfg, o.full, o.lock, jsonOut)
	case "status":
		cfg, ok := loadConfig(log, o.config, o.stateDir)
		if !ok {
			logDaemonMark(log, func(p string) (int, bool) { return runActive(log, p) }, o.lock)
			return 1
		}
		if o.short {
			return cmdStatusShort(ctx, log, os.Stdout, c, cfg, o.lock)
		}
		if o.json {
			return cmdStatusJSON(ctx, log, os.Stdout, c, cfg, o.lock, o.days)
		}
		return cmdStatus(ctx, log, out, c, cfg, o.lock, o.days, o.verbose)
	case "run-once":
		if o.dryRun {
			// --now is accepted and has no effect: a dry run ignores the window.
			cfg, ok := loadConfig(log, o.config, o.stateDir)
			if !ok {
				return 1
			}
			log, done := recordDryRun(log, cfg)
			code := dryRun(ctx, log, out, c, cfg, o)
			done(code)
			return code
		}
		if o.emergency {
			return cmdRunOnceEmergency(ctx, log, out, c, o.config, o.stateDir, o.lock, o.minAge)
		}
		return cmdRunOnce(ctx, log, out, c, o.config, o.stateDir, o.lock, o.now, o.minAge)
	case "explain":
		return cmdExplain(ctx, log, out, c, o.config, o.stateDir, o.lock, o.verbose, o.args, jsonOut)
	case "move":
		return cmdMove(ctx, log, out, c, o.config, o.stateDir, o.lock,
			moveArgs{to: mover.Tier(o.to), dataset: o.dataset, paths: o.args, yes: o.yes, dryRun: o.dryRun,
				untilArg: o.untilArg, until: o.until})
	case "pin":
		return cmdMove(ctx, log, out, c, o.config, o.stateDir, o.lock,
			moveArgs{to: mover.ToSSD, paths: o.args, yes: o.yes, dryRun: o.dryRun, pin: true})
	case "unpin":
		return cmdUnpin(ctx, log, out, c, o.config, o.stateDir, o.lock, o.args)
	case "pins":
		return cmdPins(ctx, log, out, c, o.config, o.stateDir, jsonOut)
	}
	return 2 // not reached: parseCLI knows only the commands above
}

// dryRun is run-once --dry-run with its flags o.
func dryRun(ctx context.Context, log *slog.Logger, out *ui.Out, c *zfs.Client, cfg *config.Config, o opts) int {
	log = runLog(log, runlog.KindDryRun)
	logMetricsFindings(ctx, log, cfg, o.lock, slog.LevelWarn)
	logConfigFindings(ctx, log, cfg, o.lock)
	if o.emergency {
		return cmdDryRunEmergency(ctx, log, out, c, cfg, o.minAge, o.lock)
	}
	if o.json {
		return cmdDryRunJSON(ctx, log, os.Stdout, c, cfg, o.lock, o.verbose, o.minAge)
	}
	overrideMinAge(log, out, cfg, o.minAge)
	return cmdDryRun(ctx, log, out, c, cfg, o.lock)
}

// ignoreSIGPIPE keeps a write to a closed stdout or stderr (`| head`,
// a reader that quit, a restarted journald) from killing the process,
// possibly with a tiering window open: Go's default for fds 1 and 2 is
// to die of SIGPIPE. With SIGPIPE delivered to a channel the write fails
// with EPIPE instead, which logging and the human output ignore, and
// the command runs on. Notify, not signal.Ignore: an ignored SIGPIPE
// would be inherited by zfs, zdb and the rewrite child.
func ignoreSIGPIPE() {
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
}

// stopSignal is the cause of a context cancelled by SIGINT, SIGTERM or
// SIGHUP.
type stopSignal struct{ sig syscall.Signal }

func (s stopSignal) Error() string { return s.sig.String() + " signal received" }

// signalContext returns a context cancelled by the first SIGINT, SIGTERM
// or SIGHUP (the SSH connection or terminal of the command went away),
// with stopSignal as its cause; later signals are ignored until stop
// (the run is already stopping: a second Ctrl-C must not kill it with a
// window open). The daemon handles its own signals (SIGHUP reloads).
func signalContext() (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(context.Background())
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	done := make(chan struct{})
	go func() {
		select {
		case s := <-sigs:
			cancel(stopSignal{s.(syscall.Signal)})
		case <-done:
		}
	}()
	return ctx, func() {
		signal.Stop(sigs)
		close(done)
		cancel(nil)
	}
}

// stopSignalOf returns the signal that cancelled ctx (signalContext).
func stopSignalOf(ctx context.Context) (syscall.Signal, bool) {
	var s stopSignal
	if errors.As(context.Cause(ctx), &s) {
		return s.sig, true
	}
	return 0, false
}

// signalName is "SIGTERM", "SIGINT", "SIGHUP".
func signalName(sig syscall.Signal) string {
	switch sig {
	case syscall.SIGINT:
		return "SIGINT"
	case syscall.SIGTERM:
		return "SIGTERM"
	case syscall.SIGHUP:
		return "SIGHUP"
	}
	return sig.String()
}

// detectContainer is container.Detect on the real system; a variable for
// the tests.
var detectContainer = func() (container.Result, bool) { return container.Detect(container.System()) }

// refuseContainer stops every command that touches pools (all but
// completion; help never gets here) inside a container with exit 2: it
// would need everything the host has (/dev/zfs, every disk of the pool
// for zdb, the host's processes for the open-file probe). check prints
// it as its only finding. There is no override: the tests run on the
// host.
func refuseContainer(log *slog.Logger, out *ui.Out, cmd string, detect func() (container.Result, bool)) (code int, refused bool) {
	c, in := detect()
	if !in {
		return 0, false
	}
	if cmd == "check" {
		r := check.Container(c)
		if out != nil {
			printCheck(out, r)
		} else {
			r.Log(context.Background(), log)
		}
		return 2, true
	}
	log.Error(c.Msg(), "fix", container.Fix)
	return 2, true
}

// recoverBusyMsg: a run holds the mover lock, its windows are its own.
const recoverBusyMsg = "a zfs-tierd run is in progress: recover skipped"

// cmdRecover closes open windows unless a mover is running:
// on the pools of the config, on all pools with --all or when the config
// cannot be read. It exits 1 while it leaves a window of zfs-tierd open
// (a configured dataset renamed, or its pool imported under another
// name: zfs.Unclosed.Error): nothing else closes it, and ExecStopPost,
// the package's prerm and boot logs should show it.
func cmdRecover(ctx context.Context, log *slog.Logger, out *ui.Out, c *zfs.Client, configPath, stateDir, lockPath string, all bool) int {
	l, err := lock.TryLock(lockPath)
	if errors.Is(err, lock.ErrLocked) {
		if out != nil {
			out.Println(recoverBusyMsg)
		}
		log.Info(recoverBusyMsg)
		return 0
	}
	if err != nil {
		log.Error("cannot take the mover lock", "err", err)
		return 1
	}
	defer l.Unlock()

	var sc *zfs.Scope
	if !all {
		sc = recoverScope(log, configPath, stateDir)
	}
	pools := sc.Pools()
	// Pools recover cannot look into (not imported, SUSPENDED), before
	// recovering.
	unreach, uerr := c.UnreachablePools(ctx, pools)
	code := 0
	if out != nil {
		// The ignored windows are printed, not logged.
		res, err := c.RecoverWindows(ctx, slog.New(minLevel{log.Handler(), slog.LevelWarn}), sc)
		zfs.LogUnclosed(log, res.Unclosed, nil)
		if len(res.Closed) > 0 || err == nil {
			printRecovered(out, res.Closed, res.Unclosed, len(unreach) > 0 || uerr != nil)
		}
		if err != nil {
			log.Error("recover failed", "closed", len(res.Closed), "err", err)
			code = 1
		}
		if res.Errors() > 0 {
			code = 1
		}
	} else {
		res, err := c.RecoverWindows(ctx, log, sc)
		zfs.LogClosed(log, res.Closed)
		zfs.LogUnclosed(log, res.Unclosed, nil)
		switch {
		case err != nil:
			log.Error("recover failed", "closed", len(res.Closed), "err", err)
			code = 1
		case res.Errors() > 0:
			code = 1
		case len(res.Closed) == 0 && len(res.Unclosed) == 0:
			log.Debug("no open windows")
		}
	}
	if warnUnreachable(log, unreach, uerr) {
		code = 1
	}
	reportReceived(ctx, log, c, pools)
	return code
}

// reportReceived warns about journals received by `zfs receive` on the
// pools of pools (nil: all pools): a send -p/-R taken
// while a window was open carried it, the copy writes to the HDDs.
// Recovery never closes them (they are not windows of this host).
// recover, run-once, the daemon's runs and dry runs report them, like
// check.
func reportReceived(ctx context.Context, log *slog.Logger, c *zfs.Client, pools map[string]bool) {
	ws, err := c.ReceivedWindows(ctx)
	if err != nil {
		log.Warn("cannot list received window journals", "err", err)
		return
	}
	for _, w := range ws {
		if pools != nil && !pools[zfs.PoolOf(w.Dataset)] {
			continue
		}
		attrs := []any{"dataset", w.Dataset, "journal", w.Journal}
		if w.SSB != "" {
			attrs = append(attrs, "special_small_blocks", w.SSB)
		}
		for _, f := range w.Fix() {
			attrs = append(attrs, "fix", f)
		}
		log.Warn(zfs.ReceivedMsg, attrs...)
	}
}

// reportUnclosed warns about the windows outside the trees of sc (on its
// pools and on other pools), which recovery leaves open (dry run;
// recover and the runs log them while recovering, check reports them). otherPools false leaves
// the other pools out (run-once --dry-run --emergency plans only some configured
// pools).
func reportUnclosed(ctx context.Context, log *slog.Logger, c *zfs.Client, sc *zfs.Scope, otherPools bool) {
	ws, err := c.OpenWindows(ctx)
	if err != nil {
		log.Warn("cannot list open windows", "err", err)
	}
	var us []zfs.Unclosed
	for _, u := range c.Unclosed(ctx, sc, ws, otherPools) {
		if !u.Inside {
			us = append(us, u)
		}
	}
	zfs.LogUnclosed(log, us, nil)
}

// warnUnreachable logs the pools recover could not look into (not
// imported, SUSPENDED: `zfs get` leaves them out) and a failed check. It
// reports whether recover must exit 1: an imported pool it
// cannot read (SUSPENDED, FAULTED …) or a failed check, so ExecStopPost
// and boot logs show it. A configured pool that is not imported is only
// a warning: it may be exported on purpose, and its windows cannot do
// harm while nothing writes to it.
func warnUnreachable(log *slog.Logger, unreach []zfs.UnreachablePool, err error) (fail bool) {
	for _, u := range unreach {
		log.Warn(u.Msg(), "pool", u.Pool, "state", u.State)
		if u.State != zfs.NotImported {
			fail = true
		}
	}
	if err != nil {
		log.Error("cannot check whether the pools are imported and readable", "err", err)
		fail = true
	}
	return fail
}

// recoverScope returns what recover may close: the windows of the
// configured datasets. If the config cannot be read it returns nil (all
// pools) – crash safety must not depend on a valid config –, and
// without datasets (scope).
func recoverScope(log *slog.Logger, path, stateDir string) *zfs.Scope {
	cfg, err := readConfigFile(path)
	if err != nil {
		log.Warn("config unreadable: recovering windows on all pools", fixAttrs(err, "err", err)...)
		return nil
	}
	// The night state tells its own windows outside the trees; recover
	// works without it.
	if dir, err := stateDirPath(stateDir); err == nil && checkStateDir(dir) == nil {
		cfg.StateDir = dir
	}
	return scope(cfg)
}

// readConfig loads the config at path (default: configPath) and sets
// its state directory (default: stateDirPath). Both must be safe
// from other users than root (checkPaths).
func readConfig(path, stateDir string) (*config.Config, error) {
	cfg, err := readConfigFile(path)
	if err != nil {
		return nil, err
	}
	if cfg.StateDir, err = stateDirPath(stateDir); err != nil {
		return nil, fmt.Errorf("cannot locate default state directory: %w", err)
	}
	if err := checkStateDir(cfg.StateDir); err != nil {
		return nil, err
	}
	return cfg, nil
}

// readConfigFile loads the config at path (default: configPath), which
// must be safe from other users than root (checkConfig).
func readConfigFile(path string) (*config.Config, error) {
	path, err := configPath(path)
	if err != nil {
		return nil, fmt.Errorf("cannot locate default config: %w", err)
	}
	if err := checkConfig(path); err != nil {
		return nil, err
	}
	return config.Load(path)
}

func loadConfig(log *slog.Logger, path, stateDir string) (*config.Config, bool) {
	warnBinary(log)
	cfg, err := readConfig(path, stateDir)
	if err != nil {
		logConfigErr(log, err)
		return nil, false
	}
	log.Debug("config loaded", "path", cfg.Path, "state_dir", cfg.StateDir)
	return cfg, true
}

// runActive reports whether a zfs-tierd run holds the mover lock at
// lockPath ("" : not checked) and its PID, without taking the lock.
func runActive(log *slog.Logger, lockPath string) (int, bool) {
	if lockPath == "" {
		return 0, false
	}
	pid, held, err := lock.Holder(lockPath)
	if err != nil {
		log.Debug("cannot tell whether a run holds the mover lock", "lock", lockPath, "err", err)
	}
	return pid, held
}

// checkEnv is what check looks at besides ZFS; replaced in tests.
var checkEnv = check.SystemEnv

// cmdCheck verifies the prerequisites. Exit 1 on errors. full
// adds the file scan (check --full). With jsonOut, the report is one
// JSON document on it, none if a signal cut the check short.
func cmdCheck(ctx context.Context, log *slog.Logger, out *ui.Out, c *zfs.Client, cfg *config.Config, full bool, lockPath string, jsonOut io.Writer) int {
	env := checkEnv()
	env.ScanFiles = full
	env.Running = func() (int, bool) { return runActive(log, lockPath) }
	r := check.Run(ctx, c, cfg, env)
	r.Findings = append(r.Findings, hookFindings(cfg)...)
	m, ok := daemonMetricsMark(log, lockPath, cfg.Metrics.Listen)
	r.Findings = append(r.Findings, metricsFindings(cfg, m, ok, slog.LevelError)...)
	r.Findings = append(r.Findings, configFindings(daemonConfigChanged(log, lockPath, cfg.Path))...)
	if jsonOut != nil {
		if ctx.Err() != nil {
			return 1
		}
		if code := writeDoc(log, jsonOut, checkDocOf(r, time.Now())); code != 0 {
			return code
		}
		if r.Errors() > 0 {
			return 1
		}
		return 0
	}
	if out != nil {
		printCheck(out, r)
		if r.Errors() > 0 {
			return 1
		}
		return 0
	}
	r.Log(ctx, log)
	if n := r.Errors(); n > 0 {
		log.Error("check failed", "errors", n, "warnings", r.Warnings())
		return 1
	}
	log.Info("check passed", "warnings", r.Warnings())
	return 0
}

// parseInterleaved parses flags before and after positional arguments, so
// "zfs-tierd run-once --now" works like "zfs-tierd --now run-once". Everything
// after "--" is positional.
func parseInterleaved(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		rest := fs.Args()
		if len(rest) == 0 {
			return pos, nil
		}
		// fs.Parse stops at "--" (consumed) or at the first non-flag.
		if consumed := len(args) - len(rest); consumed > 0 && args[consumed-1] == "--" {
			return append(pos, rest...), nil
		}
		pos = append(pos, rest[0])
		args = rest[1:]
	}
}

// parseCLI parses the command line and handles help and usage errors.
// done means: exit with code (help printed to stdout, or an error and the
// relevant help to stderr).
func parseCLI(args []string, stdout, stderr io.Writer) (o opts, code int, done bool) {
	fs := flag.NewFlagSet("zfs-tierd", flag.ContinueOnError)
	fs.SetOutput(io.Discard) // errors and help are printed below
	fs.StringVar(&o.logFormat, "log-format", logx.Auto, "")
	fs.StringVar(&o.config, "config", "", "")
	fs.StringVar(&o.stateDir, "state-dir", "", "")
	fs.BoolVar(&o.debug, "debug", false, "")
	fs.BoolVar(&o.allowUnsafePaths, "allow-unsafe-paths", false, "")
	fs.StringVar(&o.lock, "lock", lock.DefaultPath, "")
	fs.BoolVar(&o.now, flagNow.name, false, "")
	fs.DurationVar(&o.recoverInterval, flagRecoverInterval.name, DefaultRecoverInterval, "")
	fs.BoolVar(&o.all, flagAll.name, false, "")
	fs.BoolVar(&o.full, flagFull.name, false, "")
	fs.BoolVar(&o.verbose, flagVerbose.name, false, "")
	fs.BoolVar(&o.verbose, flagVerbose.short, false, "")
	fs.StringVar(&o.to, flagTo.name, "", "")
	fs.StringVar(&o.dataset, flagDataset.name, "", "")
	fs.BoolVar(&o.yes, flagYes.name, false, "")
	fs.BoolVar(&o.dryRun, flagDryRun.name, false, "")
	fs.StringVar(&o.untilArg, flagUntil.name, "", "")
	fs.BoolVar(&o.emergency, flagEmergency.name, false, "")
	fs.BoolVar(&o.guide, flagGuide.name, false, "")
	fs.BoolVar(&o.json, flagJSON.name, false, "")
	fs.IntVar(&o.days, flagDays.name, 0, "")
	fs.BoolVar(&o.short, flagShort.name, false, "")
	var minAge string
	fs.StringVar(&minAge, flagMinAge.name, "", "")
	var help, showVersion bool
	fs.BoolVar(&help, "help", false, "")
	fs.BoolVar(&help, "h", false, "")
	fs.BoolVar(&showVersion, "version", false, "")

	pos, err := parseInterleaved(fs, args)
	if err != nil {
		c := guessCommand(args)
		return o, usageError(stderr, c, flagErrorText(err, c)), true
	}
	if showVersion && !help {
		// Like --help: any user, with or without a command.
		fmt.Fprint(stdout, versionText(version, readBuildSettings(), zfsVersions))
		return o, 0, true
	}
	if len(pos) == 0 {
		if help {
			fmt.Fprint(stdout, usageText())
			return o, 0, true
		}
		if len(args) == 0 {
			fmt.Fprint(stderr, usageText())
			return o, 2, true
		}
		return o, usageError(stderr, nil, "no command given"), true
	}
	c := findCommand(pos[0])
	if c == nil {
		return o, usageError(stderr, nil, unknownCommand(pos[0])), true
	}
	pos = pos[1:]
	if len(pos) > 0 && c.sub(pos[0]) != nil {
		c, pos = c.sub(pos[0]), pos[1:]
	}
	if help {
		fmt.Fprint(stdout, c.helpText())
		return o, 0, true
	}
	var bad string
	fs.Visit(func(f *flag.Flag) {
		if bad == "" && !c.allows(f.Name) {
			bad = flagSpelling(f.Name)
		}
	})
	if bad != "" {
		return o, usageError(stderr, c, fmt.Sprintf("flag %s is not valid for %s", bad, c.fullName())), true
	}
	o.cmd, o.args = c, pos
	switch {
	case len(c.subs) > 0 && len(o.args) > 0:
		return o, usageError(stderr, c, unknownSub(c, o.args[0])), true
	case c.name == "help" && len(o.args) > 0:
		hc, msg := helpTopic(o.args)
		if msg != "" {
			return o, usageError(stderr, c, msg), true
		}
		if !o.guide {
			fmt.Fprint(stdout, hc.helpText())
			return o, 0, true
		}
		o.args = []string{hc.root().name}
	case c.nargs == 0 && len(o.args) > 0:
		return o, usageError(stderr, c, fmt.Sprintf("%s takes no arguments (got %q)", c.fullName(), strings.Join(o.args, " "))), true
	case len(o.args) < c.minArgs:
		return o, usageError(stderr, c, fmt.Sprintf("%s needs %s", c.fullName(), c.args)), true
	case flagSet(fs, flagDays.name) && o.days < 1:
		return o, usageError(stderr, c, "--days must be at least 1"), true
	case o.short && flagSet(fs, flagDays.name):
		return o, usageError(stderr, c, "--short and --days exclude each other: drop one"), true
	case o.short && o.verbose:
		return o, usageError(stderr, c, fmt.Sprintf("--short and %s exclude each other: drop one", verboseSpelling(fs))), true
	case o.short && o.json:
		return o, usageError(stderr, c, "--short and --json exclude each other: drop one"), true
	case o.recoverInterval < time.Second:
		return o, usageError(stderr, c, "--recover-interval must be at least 1s"), true
	case c.name == "completion" && len(o.args) != 1:
		return o, usageError(stderr, c, "completion needs one shell: "+strings.Join(shells, ", ")), true
	case c.name == "completion" && !slices.Contains(shells, o.args[0]):
		return o, usageError(stderr, c, fmt.Sprintf("unknown shell %q (%s)", o.args[0], strings.Join(shells, ", "))), true
	case c.fullName() == "config set":
		if _, _, _, msg := setArgs(o.args); msg != "" {
			return o, usageError(stderr, c, msg), true
		}
	case c.fullName() == "config get":
		if _, _, msg := getArgs(o.args); msg != "" {
			return o, usageError(stderr, c, msg), true
		}
	case c.name == "run-once" && o.json && !o.dryRun:
		return o, usageError(stderr, c, "--json needs --dry-run: zfs-tierd run-once --dry-run --json"), true
	case c.name == "run-once" && o.json && o.emergency:
		return o, usageError(stderr, c, "--json and --emergency exclude each other: drop one"), true
	case c.name == "pin" && o.yes && o.dryRun:
		return o, usageError(stderr, c, "--yes and --dry-run exclude each other: drop one"), true
	case c.name == "move":
		if msg := moveUsage(o.to, o.dataset, o.args, o.yes, o.dryRun, flagSet(fs, flagUntil.name)); msg != "" {
			return o, usageError(stderr, c, msg), true
		}
		if flagSet(fs, flagUntil.name) {
			t, err := parseUntil(o.untilArg, time.Now())
			if err != nil {
				return o, usageError(stderr, c, err.Error()), true
			}
			o.until = t
		}
	}
	if flagSet(fs, flagMinAge.name) {
		d, err := config.ParseDuration(minAge)
		if err != nil {
			return o, usageError(stderr, c, "--min-age: "+err.Error()), true
		}
		o.minAge = &d
	}
	if c.name == "help" && !o.guide {
		fmt.Fprint(stdout, usageText())
		return o, 0, true
	}
	return o, 0, false
}

// unknownCommand is the error for a command name that does not exist.
func unknownCommand(name string) string {
	return fmt.Sprintf("unknown command %q", name) + suggest.Phrase(suggest.Near(name, strings.Fields(names())))
}

// unknownSub is the error for a subcommand of c that does not exist:
// with the subcommands it may mean, else all of them.
func unknownSub(c *command, name string) string {
	if near := suggest.Near(name, strings.Fields(c.subNames())); len(near) > 0 {
		return fmt.Sprintf("unknown subcommand %q of %s", name, c.name) + suggest.Phrase(near)
	}
	return fmt.Sprintf("unknown subcommand %q of %s (%s)", name, c.name, strings.ReplaceAll(c.subNames(), " ", ", "))
}

// helpTopic returns the command that the arguments of help name
// ("dataset" or "dataset add"); msg is a usage error.
func helpTopic(args []string) (c *command, msg string) {
	c = findCommand(args[0])
	switch {
	case c == nil:
		return nil, unknownCommand(args[0])
	case len(args) == 1:
		return c, ""
	case len(c.subs) == 0:
		return nil, fmt.Sprintf("%s has no subcommands (got %q)", c.name, strings.Join(args[1:], " "))
	case c.sub(args[1]) == nil:
		return nil, unknownSub(c, args[1])
	case len(args) > 2:
		return nil, fmt.Sprintf("help takes one command (got %q)", strings.Join(args, " "))
	}
	return c.sub(args[1]), ""
}

// flagSet reports whether the flag name was given on the command line.
func flagSet(fs *flag.FlagSet, name string) bool {
	set := false
	fs.Visit(func(f *flag.Flag) { set = set || f.Name == name })
	return set
}

// verboseSpelling is -v or --verbose, as given.
func verboseSpelling(fs *flag.FlagSet) string {
	if flagSet(fs, flagVerbose.name) {
		return "--verbose"
	}
	return "-v"
}

// flagSpelling returns "-v" for one-letter flags, "--name" otherwise.
func flagSpelling(name string) string {
	if len(name) == 1 {
		return "-" + name
	}
	return "--" + name
}

// usageError prints msg, the usage of c and where to read more (without
// c: the command names) to w and returns exit code 2.
func usageError(w io.Writer, c *command, msg string) int {
	fmt.Fprintf(w, "zfs-tierd: %s\n", msg)
	if c == nil {
		fmt.Fprintf(w, "Commands: %s\nRun \"zfs-tierd --help\" for more.\n", names())
		return 2
	}
	fmt.Fprintf(w, "%sRun \"zfs-tierd %s --help\" for more.\n", c.usageBlock(), c.fullName())
	return 2
}

// flagErrorText rewrites an error of the flag package in the spelling of
// the help ("--name", the placeholder of the value).
func flagErrorText(err error, c *command) string {
	msg := err.Error()
	if name, ok := strings.CutPrefix(msg, "flag provided but not defined: -"); ok {
		return "unknown flag " + flagSpelling(name) + suggest.Phrase(nearFlags(name, c))
	}
	if name, ok := strings.CutPrefix(msg, "flag needs an argument: -"); ok {
		if f := findFlag(name); f != nil && f.arg != "" {
			return fmt.Sprintf("flag %s needs a value: %s %s", flagSpelling(name), flagSpelling(name), f.arg)
		}
		return fmt.Sprintf("flag %s needs a value", flagSpelling(name))
	}
	// invalid value "x" for flag -name: parse error
	// invalid boolean value "x" for -name: parse error
	if m := flagValueError.FindStringSubmatch(msg); m != nil {
		spell := flagSpelling(m[2])
		if f := findFlag(m[2]); f != nil && f.arg != "" {
			spell += " " + f.arg
		}
		return m[1] + " for " + spell
	}
	return msg
}

var flagValueError = regexp.MustCompile(`^(invalid (?:boolean )?value ".*") for (?:flag )?-([\w-]+): `)

// nearFlags returns the flags ("--verbose") of c and the global ones
// (without c: all flags) that the unknown flag name may mean.
func nearFlags(name string, c *command) []string {
	if len(name) < 2 {
		return nil
	}
	fs := allFlags()
	if c != nil {
		fs = append(slices.Clone(globalFlags), c.flags...)
	}
	var long []string
	for _, f := range fs {
		long = append(long, f.name)
	}
	near := suggest.Near(strings.TrimLeft(name, "-"), long)
	for i := range near {
		near[i] = "--" + near[i]
	}
	return near
}

// findFlag returns the flag spec of a long or short name.
func findFlag(name string) *flagSpec {
	for _, f := range allFlags() {
		if f.name == name || f.short == name {
			return &f
		}
	}
	return nil
}

// guessCommand finds the command (or subcommand) in args that could not
// be parsed.
func guessCommand(args []string) *command {
	for i, a := range args {
		if a == "--" {
			break
		}
		if c := findCommand(a); c != nil {
			for _, b := range args[i+1:] {
				if s := c.sub(b); s != nil {
					return s
				}
			}
			return c
		}
	}
	return nil
}
