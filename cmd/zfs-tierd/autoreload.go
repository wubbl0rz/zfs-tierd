package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/fsx"
	"zfs-tierd/internal/logx"
	"zfs-tierd/internal/ui"
)

const (
	// DefaultConfigPoll: how often the daemon looks whether the config
	// file changed. One stat; the file is read only after a change.
	DefaultConfigPoll = time.Minute
	// DefaultConfigSettle: a changed config file is loaded once it stayed
	// the same this long, so a half-written file is never loaded.
	DefaultConfigSettle = 5 * time.Second
	// configMarkName is the file next to the daemon lock that tells
	// status the daemon's config file is invalid.
	configMarkName = "zfs-tierd-config-invalid.json"
)

// fileStamp identifies one version of a file without reading it.
type fileStamp struct {
	mtime    int64
	size     int64
	dev, ino uint64
	// err: stat failed (missing file).
	err string
}

// statFile returns the stamp of path ("" : the default config).
func statFile(path string) fileStamp {
	p, err := configPath(path)
	if err != nil {
		return fileStamp{err: err.Error()}
	}
	fi, err := os.Stat(p)
	if err != nil {
		return fileStamp{err: err.Error()}
	}
	s := fileStamp{mtime: fi.ModTime().UnixNano(), size: fi.Size()}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		s.dev, s.ino = uint64(st.Dev), st.Ino
	}
	return s
}

// configChanged looks at the config file when its poll is due and
// reports whether to load it again: its stamp differs from the one of
// the last load and stayed the same for configSettle.
func (d *daemon) configChanged(now time.Time) bool {
	if d.stat == nil || now.Before(d.nextPoll) {
		return false
	}
	s := d.stat()
	switch {
	case s == d.seen:
		d.cand = nil
		d.nextPoll = now.Add(d.configPoll)
		return false
	case d.cand == nil || *d.cand != s:
		d.cand = &s
		d.nextPoll = now.Add(d.configSettle)
		return false
	}
	d.cand = nil
	d.nextPoll = now.Add(d.configPoll)
	return true
}

// loadConfig loads the config (start, SIGHUP, changed file) and
// remembers the file's stamp and whether it is invalid.
func (d *daemon) loadConfig(prev *config.Config) (*config.Config, error) {
	if d.stat != nil {
		d.seen, d.cand = d.stat(), nil
	}
	c, err := d.load()
	if err != nil {
		if d.invalidSince.IsZero() {
			d.invalidSince = d.clock.Now()
		}
		d.writeMark(configMark{Since: d.invalidSince, Fix: configFix(err), RecoverOnly: prev == nil})
		return nil, err
	}
	if !d.invalidSince.IsZero() {
		d.invalidSince = time.Time{}
		d.writeMark(configMark{})
	}
	return c, nil
}

// reload reads the config again (SIGHUP or a changed file); a broken
// one keeps cfg. It returns the config to use, whether an unfinished
// night must be corrected now and whether it loaded a new config
// (logReloaded logs it once the zone was read again).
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

// logReloaded logs a reloaded config with the zone in use, after
// checkZone, so a time zone changed with the reload shows.
func (d *daemon) logReloaded(c *config.Config, now time.Time) {
	if c.Off() {
		d.log.Info("config reloaded", "datasets", 0)
		d.logOff()
		return
	}
	d.log.Info("config reloaded", "schedule", c.Schedule.String(), "time_zone", d.cur.describe(now),
		"datasets", len(c.Datasets))
}

// configMark is what the daemon tells status about an invalid config
// file. The zero value: the config is fine.
type configMark struct {
	Since time.Time `json:"since"`
	Fix   string    `json:"fix,omitempty"`
	// RecoverOnly: there is no previous config to keep.
	RecoverOnly bool `json:"recover_only,omitempty"`
}

// writeMark writes m to the marker file, or removes it for the zero m.
func (d *daemon) writeMark(m configMark) {
	if d.markPath == "" {
		return
	}
	var err error
	if m.Since.IsZero() {
		err = os.Remove(d.markPath)
		if errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
	} else {
		var b []byte
		if b, err = json.Marshal(m); err == nil {
			err = fsx.WriteAtomic(d.markPath, append(b, '\n'), 0o644)
		}
	}
	if err != nil {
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
	if err != nil || json.Unmarshal(b, &m) != nil || m.Since.IsZero() {
		return configMark{}, false
	}
	return m, true
}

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
	if !ok {
		return
	}
	msg := "daemon keeps the previous config"
	if m.RecoverOnly {
		msg = "daemon runs recover-only"
	}
	log.Warn(msg, "config_invalid_since", m.Since.Format(logx.Minute))
}
