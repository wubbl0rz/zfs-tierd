// Package config loads and validates the YAML configuration.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	"go.yaml.in/yaml/v3"
)

// Config is the PoC configuration.
type Config struct {
	Schedule     Schedule  `yaml:"schedule"`
	Batch        Batch     `yaml:"batch"`
	RewriteFlags Rewrite   `yaml:"rewrite_flags"`
	Emergency    Emergency `yaml:"emergency"`
	Hooks        Hooks     `yaml:"hooks"`
	Metrics      Metrics   `yaml:"metrics"`
	Datasets     []Dataset `yaml:"datasets"`

	// Path is the file the config was loaded from ("" if parsed from
	// memory).
	Path string `yaml:"-"`
	// StateDir holds the state files pool-health.json and
	// night-<pool>.jsonl. Not a config option: set by the command line
	// (--state-dir, build-time default, next to the binary). "" keeps
	// nothing (tests).
	StateDir string `yaml:"-"`
}

// Batch limits how long a window stays open.
type Batch struct {
	MaxBytes     Size     `yaml:"max_bytes"`
	MaxSeconds   int      `yaml:"max_seconds"`
	MaxOpenRatio *float64 `yaml:"max_open_ratio"`
}

// Rewrite selects optional `zfs rewrite` flags.
type Rewrite struct {
	Physical string `yaml:"physical"` // -P: auto, on, off
}

// Emergency configures the emergency run: outside the schedule window the
// daemon moves the oldest files of a pool whose special class fill
// reached StartAt (percent of its data limit: its size less the metadata
// reserve) until it is below StopAt.
type Emergency struct {
	Enabled *bool `yaml:"enabled"` // default true
	// StartAt and StopAt are percentages of the data limit of the
	// special class (its size less the metadata reserve).
	StartAt Percent `yaml:"start_at"`
	StopAt  Percent `yaml:"stop_at"`
	// MinAge: files younger than this are never moved, even in an
	// emergency (it replaces rules.min_age of every dataset of the pool
	// for the emergency run).
	MinAge *Duration `yaml:"min_age"`
	// Cooldown: at most one emergency run per pool within this time.
	Cooldown *Duration `yaml:"cooldown"`
}

// Hooks are the user's scripts run before and after every mover run
// (internal/hooks). "" = none.
type Hooks struct {
	Before  string    `yaml:"before"`
	After   string    `yaml:"after"`
	Timeout *Duration `yaml:"timeout"` // default DefaultHookTimeout
}

// Metrics configures the Prometheus endpoint of the daemon.
type Metrics struct {
	// Listen is the HOST:PORT the daemon serves /metrics on; "" = off.
	Listen string `yaml:"listen"`
}

// Limits of hooks.timeout.
const (
	DefaultHookTimeout = Duration(time.Minute)
	MaxHookTimeout     = Duration(time.Hour)
)

// IsEnabled defaults to true.
func (e Emergency) IsEnabled() bool { return e.Enabled == nil || *e.Enabled }

// Defaults of the emergency run.
const (
	DefaultEmergencyStartAt  = Percent(90)
	DefaultEmergencyStopAt   = Percent(75)
	DefaultEmergencyMinAge   = Duration(time.Hour)
	DefaultEmergencyCooldown = Duration(2 * time.Hour)
)

// Dataset is one tier dataset.
type Dataset struct {
	Name     string `yaml:"name"`
	Enabled  *bool  `yaml:"enabled"`
	SSDValue Size   `yaml:"ssd_value"`
	Rules    Rules  `yaml:"rules"`
}

// IsEnabled defaults to true.
func (d Dataset) IsEnabled() bool { return d.Enabled == nil || *d.Enabled }

// Pool returns the pool name of the dataset.
func (d Dataset) Pool() string {
	p, _, _ := strings.Cut(d.Name, "/")
	return p
}

// Pools returns the pools of all configured datasets, enabled or not: the
// pools recover may touch.
func (c *Config) Pools() map[string]bool {
	m := map[string]bool{}
	for _, d := range c.Datasets {
		m[d.Pool()] = true
	}
	return m
}

// OffMsg and OffFix: a config without datasets is valid and means tiering
// is off (the default config of the package). The daemon only closes
// windows left open by a crash then; check warns, the runs do nothing.
const (
	OffMsg = "no datasets configured: tiering is off"
	OffFix = "zfs-tierd dataset add DATASET"
)

// Off reports whether no dataset is configured.
func (c *Config) Off() bool { return len(c.Datasets) == 0 }

// Names returns the names of all configured datasets, enabled or not.
func (c *Config) Names() []string {
	ns := make([]string, len(c.Datasets))
	for i, d := range c.Datasets {
		ns[i] = d.Name
	}
	return ns
}

// Rules select the files to move.
type Rules struct {
	MinAge  Duration `yaml:"min_age"`
	MinSize Size     `yaml:"min_size"`
	MaxSize Size     `yaml:"max_size"` // 0 = unlimited
	// Pinned files stay on the SSD: never moved, and blocks of them that
	// reach the HDDs are brought back.
	Pinned []string `yaml:"pinned"`
	// SnapshotShared says what happens to blocks still shared with a
	// snapshot: "move" (default; the SSD copy stays until the snapshot
	// expires, the HDD copy is extra) or "skip" (blocks born at or before
	// the newest snapshot of the filesystem stay on the SSD, like zfs
	// rewrite -S, on every version).
	SnapshotShared string `yaml:"snapshot_shared"`
	// CloneShared says what happens to block-cloned (cp --reflink)
	// blocks: "move" (default; rewritten per file, so the clones are
	// copied apart on the HDDs) or "skip" (left out of the rewritten
	// ranges, they stay on the SSD; zfs rewrite -C is never passed).
	CloneShared string `yaml:"clone_shared"`
}

// Values of Rules.SnapshotShared.
const (
	SnapshotMove = "move"
	SnapshotSkip = "skip"
)

// Values of Rules.CloneShared.
const (
	CloneMove = "move"
	CloneSkip = "skip"
)

// SkipClones reports whether block-cloned blocks stay on the SSD.
func (r Rules) SkipClones() bool { return r.CloneShared == CloneSkip }

// Defaults.
const (
	DefaultMaxBytes     = 512 << 20
	DefaultMaxSeconds   = 5
	DefaultMaxOpenRatio = 0.5
	DefaultSSDValue     = 16 << 20
	// DefaultMinAge keeps a day of writes on the SSD: a file written at
	// 22:00 is only 4 h old at a 02:00 run and moves the night after.
	DefaultMinAge = Duration(24 * time.Hour)
	FileName      = "config.yaml"
)

// NotFoundError says that there is no config file at Path.
type NotFoundError struct{ Path string }

func (e *NotFoundError) Error() string { return "no config yet: " + e.Path }

func (e *NotFoundError) Unwrap() error { return os.ErrNotExist }

// InvalidError says that the file at Path is no valid config.
type InvalidError struct {
	Path string
	Err  error
}

func (e *InvalidError) Error() string { return e.Path + ": " + e.Err.Error() }

func (e *InvalidError) Unwrap() error { return e.Err }

// Load reads and validates the file at path.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, &NotFoundError{Path: path}
	}
	if err != nil {
		return nil, err
	}
	c, err := Parse(data)
	if err != nil {
		return nil, &InvalidError{Path: path, Err: err}
	}
	c.Path = path
	return c, nil
}

// Parse decodes YAML strictly (unknown keys are errors, so typos surface),
// applies defaults and validates.
func Parse(data []byte) (*Config, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var c Config
	if err := dec.Decode(&c); err != nil {
		return nil, keyed(data, err)
	}
	// min_age's default is not 0: tell "min_age: 0" from a missing one.
	var set struct {
		Datasets []struct {
			Rules struct {
				MinAge *Duration `yaml:"min_age"`
			} `yaml:"rules"`
		} `yaml:"datasets"`
	}
	if err := yaml.Unmarshal(data, &set); err != nil {
		return nil, err
	}
	for i := range c.Datasets {
		if i < len(set.Datasets) && set.Datasets[i].Rules.MinAge == nil {
			c.Datasets[i].Rules.MinAge = DefaultMinAge
		}
	}
	c.applyDefaults()
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

// keyed names the key of a value that cannot be read: "line 22:
// batch.max_bytes: 512MiB, write it as 512M".
func keyed(data []byte, err error) error {
	ne, ok := errors.AsType[*nodeError](err)
	if !ok {
		return err
	}
	var doc yaml.Node
	if yaml.Unmarshal(data, &doc) != nil {
		return err
	}
	if k := keyAt(&doc, ne.Line, ne.Column, ""); k != "" {
		return fmt.Errorf("line %d: %s: %w", ne.Line, k, ne.Err)
	}
	return err
}

// keyAt returns the key of the value at line and column below n,
// prefixed with path: "batch.max_bytes", "datasets[0] (tank/a):
// rules.min_size" (as Validate names a dataset's keys).
func keyAt(n *yaml.Node, line, col int, path string) string {
	switch n.Kind {
	case yaml.DocumentNode:
		for _, c := range n.Content {
			if k := keyAt(c, line, col, path); k != "" {
				return k
			}
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			key, v := n.Content[i].Value, n.Content[i+1]
			if path != "" && !strings.HasSuffix(path, ": ") {
				key = path + "." + key
			} else {
				key = path + key
			}
			if v.Line == line && v.Column == col {
				return key
			}
			if k := keyAt(v, line, col, key); k != "" {
				return k
			}
		}
	case yaml.SequenceNode:
		for i, c := range n.Content {
			p := fmt.Sprintf("%s[%d]", path, i)
			if c.Kind == yaml.MappingNode {
				for j := 0; j+1 < len(c.Content); j += 2 {
					if c.Content[j].Value == "name" {
						p += " (" + c.Content[j+1].Value + ")"
					}
				}
				p += ": "
			}
			if c.Line == line && c.Column == col {
				return strings.TrimSuffix(p, ": ")
			}
			if k := keyAt(c, line, col, p); k != "" {
				return k
			}
		}
	}
	return ""
}

func (c *Config) applyDefaults() {
	if c.Batch.MaxBytes == 0 {
		c.Batch.MaxBytes = DefaultMaxBytes
	}
	if c.Batch.MaxSeconds == 0 {
		c.Batch.MaxSeconds = DefaultMaxSeconds
	}
	if c.Batch.MaxOpenRatio == nil {
		r := DefaultMaxOpenRatio
		c.Batch.MaxOpenRatio = &r
	}
	if c.RewriteFlags.Physical == "" {
		c.RewriteFlags.Physical = "auto"
	}
	e := &c.Emergency
	if e.StartAt == 0 {
		e.StartAt = DefaultEmergencyStartAt
	}
	if e.StopAt == 0 {
		e.StopAt = DefaultEmergencyStopAt
	}
	if e.MinAge == nil {
		d := DefaultEmergencyMinAge
		e.MinAge = &d
	}
	if e.Cooldown == nil {
		d := DefaultEmergencyCooldown
		e.Cooldown = &d
	}
	if c.Hooks.Timeout == nil {
		d := DefaultHookTimeout
		c.Hooks.Timeout = &d
	}
	for i := range c.Datasets {
		if c.Datasets[i].SSDValue == 0 {
			c.Datasets[i].SSDValue = DefaultSSDValue
		}
		if c.Datasets[i].Rules.SnapshotShared == "" {
			c.Datasets[i].Rules.SnapshotShared = SnapshotMove
		}
		if c.Datasets[i].Rules.CloneShared == "" {
			c.Datasets[i].Rules.CloneShared = CloneMove
		}
	}
}

// Validate checks values and cross-field rules.
func (c *Config) Validate() error {
	var errs []error
	// Without datasets tiering is off (Off): nothing runs on a schedule.
	if !c.Schedule.set && len(c.Datasets) > 0 {
		errs = append(errs, errors.New("schedule: missing (e.g. \"02:00-06:00\")"))
	}
	if c.Batch.MaxSeconds < 1 {
		errs = append(errs, errors.New("batch.max_seconds: must be at least 1"))
	}
	if r := *c.Batch.MaxOpenRatio; r <= 0 || r > 1 {
		errs = append(errs, fmt.Errorf("batch.max_open_ratio: %v not in (0, 1]", r))
	}
	switch c.RewriteFlags.Physical {
	case "auto", "on", "off":
	default:
		errs = append(errs, fmt.Errorf("rewrite_flags.physical: %q, expected auto, on or off", c.RewriteFlags.Physical))
	}
	if e := c.Emergency; e.StartAt > 100 {
		errs = append(errs, fmt.Errorf("emergency.start_at: %s above 100%%", e.StartAt))
	} else if e.StopAt >= e.StartAt {
		errs = append(errs, fmt.Errorf("emergency.stop_at: %s must be below start_at (%s)", e.StopAt, e.StartAt))
	}
	for _, h := range []struct{ key, path string }{{"hooks.before", c.Hooks.Before}, {"hooks.after", c.Hooks.After}} {
		if h.path != "" && !filepath.IsAbs(h.path) {
			errs = append(errs, fmt.Errorf("%s: %q is not an absolute path", h.key, h.path))
		}
	}
	if t := *c.Hooks.Timeout; t < Duration(time.Second) || t > MaxHookTimeout {
		errs = append(errs, fmt.Errorf("hooks.timeout: %s not between 1s and %s", t, MaxHookTimeout))
	}
	if l := c.Metrics.Listen; l != "" {
		if err := ValidListen(l); err != nil {
			errs = append(errs, fmt.Errorf("metrics.listen: %w", err))
		}
	}
	seen := map[string]bool{}
	for i, d := range c.Datasets {
		where := fmt.Sprintf("datasets[%d] (%s)", i, d.Name)
		if err := ValidDatasetName(d.Name); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", where, err))
		}
		if seen[d.Name] {
			errs = append(errs, fmt.Errorf("%s: configured twice", where))
		}
		seen[d.Name] = true
		r := d.Rules
		switch r.SnapshotShared {
		case SnapshotMove, SnapshotSkip:
		default:
			errs = append(errs, fmt.Errorf("%s: rules.snapshot_shared: %q, expected move or skip", where, r.SnapshotShared))
		}
		switch r.CloneShared {
		case CloneMove, CloneSkip:
		default:
			errs = append(errs, fmt.Errorf("%s: rules.clone_shared: %q, expected move or skip", where, r.CloneShared))
		}
		if r.MaxSize != 0 && r.MaxSize < r.MinSize {
			errs = append(errs, fmt.Errorf("%s: rules.max_size below min_size", where))
		}
		for _, p := range r.Pinned {
			if err := ValidPattern(p); err != nil {
				errs = append(errs, fmt.Errorf("%s: rules.pinned: %w", where, err))
			}
		}
	}
	return errors.Join(errs...)
}

// ExampleListen is the metrics address the help and errors name.
const ExampleListen = "127.0.0.1:9567"

// ValidListen reports whether s is a HOST:PORT the daemon can listen
// on: a host (an address or a name) and a port from 1 to 65535.
func ValidListen(s string) error {
	host, port, err := net.SplitHostPort(s)
	if err == nil && host == "" {
		err = errors.New("no host")
	}
	if err == nil {
		if n, perr := strconv.Atoi(port); perr != nil || n < 1 || n > 65535 {
			err = errors.New("no port")
		}
	}
	if err != nil {
		return fmt.Errorf("%q is not HOST:PORT, write e.g. %s", s, ExampleListen)
	}
	return nil
}

// MaxOpenRatio returns the configured ratio.
func (b Batch) OpenRatio() float64 { return *b.MaxOpenRatio }

// MaxDuration is max_seconds as a duration.
func (b Batch) MaxDuration() time.Duration { return time.Duration(b.MaxSeconds) * time.Second }

// Limits of dataset names in OpenZFS (ZFS_MAX_DATASET_NAME_LEN,
// zfs_max_dataset_nesting).
const (
	maxDatasetNameLen = 255
	maxDatasetDepth   = 50
)

// ValidDatasetName reports whether name is a valid filesystem name as
// `zfs create` accepts it: dataset_namecheck of OpenZFS 2.4
// (module/zcommon/zfs_namecheck.c) without snapshots and bookmarks.
// Components are separated by "/", are not empty, "." or "..", and
// consist of letters, digits and "-_.: " (spaces are valid). '%' is
// refused as by libzfs for user-given names (it marks temporary
// receive datasets).
func ValidDatasetName(name string) error {
	switch {
	case name == "":
		return errors.New("invalid dataset name: empty")
	case len(name) > maxDatasetNameLen:
		return fmt.Errorf("invalid dataset name: longer than %d characters", maxDatasetNameLen)
	case strings.HasPrefix(name, "/"):
		return errors.New("invalid dataset name: leading \"/\" (a dataset name, not a mountpoint)")
	case strings.HasSuffix(name, "/"):
		return errors.New("invalid dataset name: trailing \"/\"")
	case strings.ContainsAny(name, "@#"):
		return errors.New("invalid dataset name: a snapshot or bookmark (\"@\", \"#\"), not a filesystem")
	}
	comps := strings.Split(name, "/")
	if len(comps)-1 >= maxDatasetDepth {
		return fmt.Errorf("invalid dataset name: nested deeper than %d levels", maxDatasetDepth-1)
	}
	for _, c := range comps {
		switch c {
		case "":
			return errors.New("invalid dataset name: empty component (\"//\")")
		case ".", "..":
			return fmt.Errorf("invalid dataset name: component %q", c)
		}
		for _, r := range c {
			if !validNameChar(r) {
				return fmt.Errorf("invalid dataset name: invalid character %q", r)
			}
		}
	}
	return nil
}

func validNameChar(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
		strings.ContainsRune("-_.: ", r)
}

// ValidPattern checks a pinned pattern: a doublestar glob relative to the
// mountpoint, a trailing "/" for directories only. Refused are what would
// silently match nothing or mean something else than in .gitignore: an
// absolute path, "./" or "../" components, empty components ("a//b"), and
// a leading "!" (negation is not supported).
func ValidPattern(p string) error {
	body := strings.TrimSuffix(p, "/")
	switch {
	case body == "":
		return fmt.Errorf("invalid pattern %q: empty", p)
	case strings.HasPrefix(p, "/"):
		return fmt.Errorf("invalid pattern %q: leading \"/\"", p)
	case strings.HasPrefix(p, "!"):
		return fmt.Errorf("invalid pattern %q: negation (\"!\") is not supported", p)
	}
	for _, c := range strings.Split(body, "/") {
		switch c {
		case ".":
			return fmt.Errorf("invalid pattern %q: write %q", p, strings.TrimPrefix(p, "./"))
		case "..":
			return fmt.Errorf("invalid pattern %q: \"..\" leaves the dataset", p)
		case "":
			return fmt.Errorf("invalid pattern %q: empty path component (\"//\")", p)
		}
	}
	if !doublestar.ValidatePattern(body) {
		return fmt.Errorf("invalid pattern %q: unclosed \"[\" or \"{\"", p)
	}
	return nil
}
