package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"

	"zfs-tierd/internal/check"
	"zfs-tierd/internal/config"
	"zfs-tierd/internal/fsx"
	"zfs-tierd/internal/lock"
	"zfs-tierd/internal/logx"
	"zfs-tierd/internal/ui"
)

const (
	// configMarkName is the file next to the daemon lock that tells
	// status and the commands which config the daemon read last.
	configMarkName = "zfs-tierd-config.json"
	// reloadFix makes the daemon read the config again.
	reloadFix = "systemctl reload zfs-tierd"
	// configChangedMsg: the file differs from the one the daemon uses.
	configChangedMsg = "config changed since the daemon read it"
)

// fileSum is the sha256 of the file at path ("": unreadable).
func fileSum(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// configFileSum is the absolute path of the config (cfgPath "": the
// default) and its fileSum.
func configFileSum(cfgPath string) (path, sum string) {
	p, err := configPath(cfgPath)
	if err != nil {
		return "", ""
	}
	if a, err := filepath.Abs(p); err == nil {
		p = a
	}
	return p, fileSum(p)
}

// loadConfig loads the config (start, SIGHUP) and tells status which
// file version it read and whether it is invalid.
func (d *daemon) loadConfig(prev *config.Config) (*config.Config, error) {
	if d.configFile != nil {
		d.mark.Path, d.mark.Sum = d.configFile()
	}
	c, err := d.load()
	if err != nil {
		if d.mark.Since.IsZero() {
			d.mark.Since = d.clock.Now()
		}
		d.mark.Fix, d.mark.RecoverOnly = configFix(err), prev == nil
	} else {
		d.mark.Since, d.mark.Fix, d.mark.RecoverOnly = time.Time{}, "", false
	}
	d.writeMark()
	return c, err
}

// reload reads the config again (SIGHUP); a broken one keeps cfg. It
// returns the config to use, whether an unfinished night must be
// corrected now and whether it loaded a new config (logReloaded logs
// it once the zone was read again).
func (d *daemon) reload(cfg *config.Config) (*config.Config, bool, bool) {
	c, err := d.loadConfig(cfg)
	if err != nil {
		d.log.Error("config reload failed: keeping the previous config", fixAttrs(err, "err", err)...)
		return cfg, false, false
	}
	// Broken at the start, fixed now: the unfinished night is corrected
	// right away, as at a start with a good config.
	correct := !active(cfg) && active(c) && d.pending != nil && d.pending(c)
	return c, correct, true
}

// logReloaded logs a reloaded config c, after checkZone so a time zone
// changed with the reload shows, and what changed since prev (nil:
// none was loaded), one record per change.
func (d *daemon) logReloaded(prev, c *config.Config, now time.Time) {
	var changes []config.Change
	if prev != nil {
		changes = config.Diff(prev, c)
	}
	if c.Off() {
		d.log.Info("config reloaded", "changes", len(changes), "datasets", 0)
	} else {
		d.log.Info("config reloaded", "changes", len(changes), "schedule", c.Schedule.String(),
			"time_zone", d.cur.describe(now), "datasets", len(c.Datasets))
	}
	for _, ch := range changes {
		d.log.Info("config changed", ch.Attrs()...)
	}
	if c.Off() {
		d.logOff()
	}
}

// configMark is what the daemon tells status and the commands about
// its config file: the version it read last and whether it is invalid.
type configMark struct {
	// Path is the file, Sum its fileSum when the daemon read it.
	Path string `json:"path"`
	Sum  string `json:"sum"`
	// Since: the file is invalid since then (zero: valid).
	Since time.Time `json:"since,omitzero"`
	Fix   string    `json:"fix,omitempty"`
	// RecoverOnly: there is no previous config to keep.
	RecoverOnly bool `json:"recover_only,omitempty"`
}

// writeMark writes d.mark to the marker file.
func (d *daemon) writeMark() {
	if d.markPath == "" {
		return
	}
	b, err := json.Marshal(d.mark)
	if err == nil {
		err = fsx.WriteAtomic(d.markPath, append(b, '\n'), 0o600)
	}
	if err != nil {
		d.log.Warn("cannot update the config state for status", "path", d.markPath, "err", err)
	}
}

// removeMark removes the marker file at the daemon's exit.
func (d *daemon) removeMark() {
	if d.markPath == "" {
		return
	}
	if err := os.Remove(d.markPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		d.log.Warn("cannot update the config state for status", "path", d.markPath, "err", err)
	}
}

// configMarkPath is the marker next to the daemon lock of lockPath.
func configMarkPath(lockPath string) string {
	return filepath.Join(filepath.Dir(lockPath), configMarkName)
}

// readConfigMark reads the marker at path; ok is false without one.
func readConfigMark(path string) (m configMark, ok bool) {
	b, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(b, &m) != nil {
		return configMark{}, false
	}
	return m, true
}

// invalid reports whether the daemon's config file is invalid.
func (m configMark) invalid() bool { return !m.Since.IsZero() }

// state is the daemon line of status: "running, config invalid since
// Wed 16 Dec 14:02".
func (m configMark) state(now time.Time) string {
	s := "running"
	if m.RecoverOnly {
		s = "recover-only"
	}
	return s + ", config invalid since " + ui.WhenAt(m.Since.In(now.Location()), now)
}

// logDaemonMark follows the config error of status: whether the running
// daemon keeps a previous config (holder reads the daemon lock).
func logDaemonMark(log *slog.Logger, holder func(path string) (int, bool), lockPath string) {
	if _, running := holder(filepath.Join(filepath.Dir(lockPath), daemonLockName)); !running {
		return
	}
	m, ok := readConfigMark(configMarkPath(lockPath))
	if !ok || !m.invalid() {
		return
	}
	msg := "daemon keeps the previous config"
	if m.RecoverOnly {
		msg = "daemon runs recover-only"
	}
	log.Warn(msg, "config_invalid_since", m.Since.Format(logx.Minute))
}

// sameFile reports whether the config paths a and b name the same file.
func sameFile(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	absA, errA := filepath.Abs(a)
	absB, errB := filepath.Abs(b)
	if errA == nil && errB == nil && absA == absB {
		return true
	}
	// A symlink to the file (or to a directory above it) names it too.
	sa, errA := os.Stat(a)
	sb, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(sa, sb)
}

// daemonConfigChanged reports whether the daemon of lockPath runs with
// another version of the config file at path than the one there now.
// A daemon that reads another file does not count.
func daemonConfigChanged(log *slog.Logger, lockPath, path string) bool {
	if lockPath == "" || path == "" {
		return false
	}
	if _, running := runActive(log, filepath.Join(filepath.Dir(lockPath), daemonLockName)); !running {
		return false
	}
	m, ok := readConfigMark(configMarkPath(lockPath))
	return ok && sameFile(m.Path, path) && m.Sum != fileSum(path)
}

// configFindings are check's findings about the daemon's config:
// changed is daemonConfigChanged.
func configFindings(changed bool) []check.Finding {
	if !changed {
		return nil
	}
	return []check.Finding{{Level: slog.LevelWarn, Msg: configChangedMsg, Fix: []string{reloadFix}}}
}

// logConfigFindings logs what check reports about the daemon's config
// (the runs at their start).
func logConfigFindings(ctx context.Context, log *slog.Logger, cfg *config.Config, lockPath string) {
	r := &check.Report{Findings: configFindings(daemonConfigChanged(log, lockPath, cfg.Path))}
	r.Log(ctx, log)
}

// writerLock is --lock of a command that writes the config: its
// daemon reads the written file at once ("": none to tell).
var writerLock string

// tellDaemon makes the running daemon read the config at path again
// after a command wrote it (SIGHUP). No daemon, one that reads another
// file or has not read one yet: nothing to do.
func tellDaemon(log *slog.Logger, path string) {
	if writerLock == "" {
		return
	}
	lockPath := filepath.Join(filepath.Dir(writerLock), daemonLockName)
	pid, held, err := lock.Holder(lockPath)
	// pid 0: the holder is outside our pid namespace; kill(0) would hit
	// our own process group.
	if err != nil || !held || pid <= 1 {
		return
	}
	if m, ok := readConfigMark(configMarkPath(writerLock)); !ok || !sameFile(m.Path, path) {
		return
	}
	if err := signalHolder(pid, lockPath, unix.SIGHUP); err != nil {
		log.Warn("cannot tell the daemon to read the config", "pid", pid, "err", err, "fix", reloadFix)
		return
	}
	log.Debug("daemon reads the config", "pid", pid)
}

// errNotHolder: the process has not the lock file open.
var errNotHolder = errors.New("process does not hold the daemon lock")

// signalHolder sends sig to pid if it has the lock file at path open.
// /proc/locks names the process that took a lock, which may have
// exited while a child keeps it, and its pid may be in use again.
func signalHolder(pid int, path string, sig unix.Signal) error {
	pfd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		return err
	}
	defer unix.Close(pfd)
	var want unix.Stat_t
	if err := unix.Stat(path, &want); err != nil {
		return err
	}
	// Checked after PidfdOpen: a pid reused since then gets no signal.
	dir := fmt.Sprintf("/proc/%d/fd", pid)
	fds, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, fd := range fds {
		var st unix.Stat_t
		if unix.Stat(filepath.Join(dir, fd.Name()), &st) == nil && st.Dev == want.Dev && st.Ino == want.Ino {
			return unix.PidfdSendSignal(pfd, sig, nil, 0)
		}
	}
	return errNotHolder
}
