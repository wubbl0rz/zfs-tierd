package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/fsx"
	"zfs-tierd/internal/hooks"
	"zfs-tierd/internal/lock"
	"zfs-tierd/internal/logx"
	"zfs-tierd/internal/shell"
	"zfs-tierd/internal/ui"
)

// Replaced in tests.
var (
	isTerminal = logx.IsTerminal
	// confirmInput is where the answers to "[y/N]" questions come from.
	confirmInput io.Reader = os.Stdin
)

// configFile is the config file the config and dataset commands work on.
type configFile struct {
	path string
	old  []byte // nil: there is none yet
	// configured are the names in its datasets list.
	configured []string
}

// openConfigFile locates and reads the config (missing is fine). It
// logs the error itself.
func openConfigFile(log *slog.Logger, path string) (*configFile, bool) {
	p, ok := locateConfig(log, path)
	if !ok {
		return nil, false
	}
	return readConfigText(log, p)
}

// openConfigForWrite is openConfigFile under the write lock of the
// config, for a command that rewrites it: unlock releases the lock
// after the write. fix is the command that runs it again.
func openConfigForWrite(log *slog.Logger, path, fix string) (f *configFile, unlock func(), ok bool) {
	p, ok := locateConfig(log, path)
	if !ok {
		return nil, nil, false
	}
	unlock, ok = lockConfigWrite(log, p, fix)
	if !ok {
		return nil, nil, false
	}
	if f, ok = readConfigText(log, p); !ok {
		unlock()
		return nil, nil, false
	}
	return f, unlock, true
}

// quoteArgs joins args for a fix line, each quoted for the shell.
func quoteArgs(args []string) string {
	q := make([]string, len(args))
	for i, a := range args {
		q[i] = shell.Quote(a)
	}
	return strings.Join(q, " ")
}

// locateConfig returns the config path after checking who can change
// it. It logs the error itself.
func locateConfig(log *slog.Logger, path string) (string, bool) {
	p, err := configPath(path)
	if err != nil {
		log.Error("cannot locate default config path", "err", err)
		return "", false
	}
	warnBinary(log)
	if err := checkConfig(p); err != nil {
		logConfigErr(log, err)
		return "", false
	}
	return p, true
}

// configLockWait bounds the wait for the write lock of the config;
// replaced in tests.
var configLockWait = 10 * time.Second

// errLockHeld: another process holds a config lock.
var errLockHeld = errors.New("config lock held")

// writeLockPath is the lock file of the commands that rewrite the
// config at p: every read-modify-write holds it, so parallel runs apply
// one after the other.
func writeLockPath(p string) string {
	return filepath.Join(filepath.Dir(p), "."+filepath.Base(p)+".lock")
}

// lockConfigWrite takes the write lock of the config at p, waiting up
// to configLockWait. It logs the error itself; fix runs the command
// again.
func lockConfigWrite(log *slog.Logger, p, fix string) (unlock func(), ok bool) {
	lp := writeLockPath(p)
	unlock, err := lockConfig(lp, configLockWait)
	if errors.Is(err, errLockHeld) {
		msg := "another command is changing the config"
		if pid, held, _ := lock.Holder(lp); held {
			msg += fmt.Sprintf(" (pid %d)", pid)
		}
		log.Error(msg+": nothing written", "path", p, "fix", fix)
		return nil, false
	}
	if err != nil {
		log.Error("cannot lock the config: nothing written", "path", lp, "err", err)
		return nil, false
	}
	return unlock, true
}

// lockConfig takes a flock on path, a file next to the config that
// unlock removes again, waiting up to wait (0: not at all). A lock file
// removed by its holder between open and flock is opened again.
func lockConfig(path string, wait time.Duration) (unlock func(), err error) {
	deadline := time.Now().Add(wait)
	for reopen := 0; reopen < 100; {
		f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0o600)
		if err != nil {
			return nil, err
		}
		if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
			f.Close()
			if !errors.Is(err, unix.EWOULDBLOCK) {
				return nil, err
			}
			if !time.Now().Before(deadline) {
				return nil, errLockHeld
			}
			time.Sleep(20 * time.Millisecond)
			continue
		}
		var held, now unix.Stat_t
		if unix.Fstat(int(f.Fd()), &held) == nil && unix.Lstat(path, &now) == nil &&
			held.Dev == now.Dev && held.Ino == now.Ino {
			return func() {
				os.Remove(path) // before the unlock: a waiter that opened it meanwhile opens it again
				f.Close()
			}, nil
		}
		f.Close()
		reopen++
	}
	return nil, fmt.Errorf("cannot lock %s", path)
}

// readConfigText reads the config at p (missing is fine). It logs the
// error itself.
func readConfigText(log *slog.Logger, p string) (*configFile, bool) {
	var err error
	f := &configFile{path: p}
	f.old, err = os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return f, true
	}
	if err != nil {
		log.Error("cannot read config", "path", p, "err", err)
		return nil, false
	}
	if f.configured, err = config.DatasetNames(f.old); err != nil {
		log.Error("cannot read the datasets of the config", "path", p, "err", err)
		return nil, false
	}
	return f, true
}

func aborted(log *slog.Logger, out *ui.Out) int {
	if out != nil {
		out.Println("aborted")
	}
	log.Info("aborted")
	return 1
}

// cmdConfig shows the path and the global options of the config with
// their effective values, and points to the dataset command. It writes
// nothing, never asks and does not look at ZFS. With jsonOut, the
// overview is one JSON document on it.
func cmdConfig(log *slog.Logger, out *ui.Out, path string, jsonOut io.Writer) int {
	f, ok := openConfigFile(log, path)
	if !ok {
		return 1
	}
	if f.old == nil && jsonOut != nil {
		return writeDoc(log, jsonOut, configDocOf(f.path, nil, time.Now()))
	}
	if f.old == nil {
		if out != nil {
			out.Printf("%s\n  %s\n", noConfigMsg(f.path), NoConfigFix)
		} else {
			log.Info(noConfigMsg(f.path), "fix", NoConfigFix)
		}
		return 0
	}
	cfg, err := config.Parse(f.old)
	if err != nil {
		log.Error("invalid config", "path", f.path, "err", err, "fix", InvalidConfigFix)
		return 1
	}
	if jsonOut != nil {
		return writeDoc(log, jsonOut, configDocOf(f.path, cfg, time.Now()))
	}
	if out == nil {
		logConfig(log, f.path, cfg)
	} else {
		printConfig(out, f.path, cfg)
	}
	return 0
}

// Human forms of the global options, the same for both output modes.

func batchText(b config.Batch) string {
	return fmt.Sprintf("%s / %ds, open %s", b.MaxBytes, b.MaxSeconds,
		strconv.FormatFloat(b.OpenRatio()*100, 'f', -1, 64)+"%")
}

func emergencyText(e config.Emergency) string {
	if !e.IsEnabled() {
		return ui.YesNo(false)
	}
	return fmt.Sprintf("yes, %s → %s, min_age %s, cooldown %s", e.StartAt, e.StopAt, *e.MinAge, *e.Cooldown)
}

func rewriteText(r config.Rewrite) string {
	return "physical " + r.Physical + ", skip_cloned " + r.SkipCloned
}

// hookList are the hooks of cfg that are set: name and path.
func hookList(cfg *config.Config) [][2]string {
	var hs [][2]string
	for _, h := range [][2]string{{hooks.Before, cfg.Hooks.Before}, {hooks.After, cfg.Hooks.After}} {
		if h[1] != "" {
			hs = append(hs, h)
		}
	}
	return hs
}

// printConfig prints the path, the global options, the hooks and a
// pointer to the datasets.
func printConfig(out *ui.Out, path string, cfg *config.Config) {
	out.Printf("config: %s\n", path)
	for _, kv := range [][2]string{
		{"schedule", cfg.Schedule.String()},
		{"batch", batchText(cfg.Batch)},
		{"emergency", emergencyText(cfg.Emergency)},
		{"rewrite_flags", rewriteText(cfg.RewriteFlags)},
	} {
		out.Printf("  %-13s  %s\n", kv[0], kv[1])
	}
	for _, h := range hookList(cfg) {
		out.Printf("  %-13s  %s, timeout %s\n", "hooks."+h[0], h[1], *cfg.Hooks.Timeout)
	}
	if l := cfg.Metrics.Listen; l != "" {
		out.Printf("  %-13s  %s\n", "metrics", metricsURL(l))
	}
	if cfg.Off() {
		out.Printf("  %-13s  %s\n    %s\n", "datasets", "none", config.OffFix)
		return
	}
	out.Printf("  %-13s  %s\n", "datasets", datasetNames(cfg.Names(), 80-len("  datasets       ")))
}

// datasetNames is "2: tank/a, tank/b", cut to width columns with ", …".
func datasetNames(names []string, width int) string {
	t := strconv.Itoa(len(names)) + ":"
	for i, n := range names {
		sep := " "
		if i > 0 {
			sep = ", "
		}
		if i < len(names)-1 && utf8.RuneCountInString(t+sep+n+", …") > width ||
			i == len(names)-1 && utf8.RuneCountInString(t+sep+n) > width {
			if i == 0 {
				return t + " …"
			}
			return t + ", …"
		}
		t += sep + n
	}
	return t
}

// logConfig is printConfig as log records.
func logConfig(log *slog.Logger, path string, cfg *config.Config) {
	b, e := cfg.Batch, cfg.Emergency
	log.Info("config", "path", path, "schedule", cfg.Schedule.String(),
		"batch_max_bytes", uint64(b.MaxBytes), "batch_max_seconds", b.MaxSeconds, "batch_max_open_ratio", b.OpenRatio(),
		"emergency_enabled", e.IsEnabled(), "emergency_start_at", e.StartAt.String(), "emergency_stop_at", e.StopAt.String(),
		"emergency_min_age", e.MinAge.String(), "emergency_cooldown", e.Cooldown.String(),
		"rewrite_physical", cfg.RewriteFlags.Physical, "rewrite_skip_cloned", cfg.RewriteFlags.SkipCloned,
		"datasets", len(cfg.Datasets))
	for _, h := range hookList(cfg) {
		log.Info("configured hook", "hook", h[0], "path", h[1], "timeout", cfg.Hooks.Timeout.String())
	}
	if l := cfg.Metrics.Listen; l != "" {
		log.Info("metrics", "url", metricsURL(l))
	}
}

// writeConfig validates text as a config and writes it atomically,
// keeping the mode and owner of an existing file, and makes the daemon
// read it.
func writeConfig(log *slog.Logger, f *configFile, text []byte) int {
	perm := os.FileMode(0o644)
	var owner *syscall.Stat_t
	if fi, err := os.Stat(f.path); err == nil {
		perm = fi.Mode().Perm()
		owner, _ = fi.Sys().(*syscall.Stat_t)
	}
	if err := fsx.WriteAtomic(f.path, text, perm); err != nil {
		log.Error("cannot write config", "path", f.path, "err", err)
		return 1
	}
	if owner != nil {
		if err := keepOwner(f.path, owner); err != nil {
			log.Warn("cannot keep the owner of the config", "path", f.path, "err", err)
		}
	}
	tellDaemon(log, f.path)
	return 0
}

// keepOwner gives path the owner of old if the new file has another.
func keepOwner(path string, old *syscall.Stat_t) error {
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Uid == old.Uid && st.Gid == old.Gid {
		return nil
	}
	return os.Chown(path, int(old.Uid), int(old.Gid))
}

// nextSteps names what to run next; writeConfig told the daemon.
func nextSteps(log *slog.Logger, out *ui.Out) {
	const next = "next: zfs-tierd check, zfs-tierd run-once --dry-run"
	if out != nil {
		out.Println(next)
	} else {
		log.Info(next)
	}
}

// readLine reads one line from r; it returns when ctx ends (the reader
// is left behind, the process exits right after).
func readLine(ctx context.Context, r io.Reader) (string, error) {
	type result struct {
		s   string
		err error
	}
	ch := make(chan result, 1)
	go func() {
		s, err := bufio.NewReader(r).ReadString('\n')
		ch <- result{s, err}
	}()
	select {
	case res := <-ch:
		if errors.Is(res.err, io.EOF) {
			res.err = nil
		}
		return res.s, res.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}
