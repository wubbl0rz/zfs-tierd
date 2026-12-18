package config

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Size is a byte count, written as ZFS writes it: plain bytes ("4096")
// or a number with a binary unit B, K, M, G, T, P or E ("512M",
// "1.5G"), as `zfs set` reads it.
type Size uint64

// sizeRe is what zfs_nicestrtonum of OpenZFS accepts, without its
// "512MB" and "512MiB" spellings: a fraction is cut to whole bytes.
var sizeRe = regexp.MustCompile(`^(\d+\.?\d*|\.\d+)([BbKkMmGgTtPpEe]?)$`)

// sizeLikeRe is a size in another spelling: "512MiB", "512 MB", "1 g".
var sizeLikeRe = regexp.MustCompile(`^(\d+\.?\d*|\.\d+)\s*(?:([KkMmGgTtPpEe])\s*(?:[Ii]?[Bb])?|[Bb]|[Bb]ytes?)$`)

// SizeError is a size not written as ZFS writes it.
type SizeError struct {
	Value string
	// Want is the value in ZFS form, "" if there is none.
	Want string
}

func (e *SizeError) Error() string {
	if e.Want != "" {
		return fmt.Sprintf("%s, write it as %s", e.Value, e.Want)
	}
	return fmt.Sprintf("invalid size %q, write it as 512M, 1.5G or 4096", e.Value)
}

// ParseSize parses a size in ZFS form.
func ParseSize(s string) (Size, error) {
	m := sizeRe.FindStringSubmatch(s)
	if m == nil {
		e := &SizeError{Value: s}
		if l := sizeLikeRe.FindStringSubmatch(strings.TrimSpace(s)); l != nil {
			e.Want = l[1] + strings.ToUpper(l[2])
		}
		return 0, e
	}
	shift := 0
	if m[2] != "" {
		shift = 10 * strings.Index("BKMGTPE", strings.ToUpper(m[2]))
	}
	if !strings.Contains(m[1], ".") {
		n, err := strconv.ParseUint(m[1], 10, 64)
		if err != nil || n > math.MaxInt64>>shift {
			return 0, fmt.Errorf("size %q too large", s)
		}
		return Size(n << shift), nil
	}
	n, err := strconv.ParseFloat(m[1], 64)
	v := n * math.Pow(2, float64(shift))
	if err != nil || v >= math.MaxInt64 {
		return 0, fmt.Errorf("size %q too large", s)
	}
	return Size(v), nil
}

func (s *Size) UnmarshalYAML(n *yaml.Node) error {
	v, err := ParseSize(n.Value)
	if err != nil {
		return &nodeError{Line: n.Line, Column: n.Column, Err: err}
	}
	*s = v
	return nil
}

// String writes s as the config does (ZFS).
func (s Size) String() string { return s.ZFS() }

// ZFS returns the size in ZFS shorthand as `zfs set` accepts it: "1M",
// "512K", "2T". Sizes that are no exact multiple of a unit stay plain
// bytes ("12345"), never "1.5M".
func (s Size) ZFS() string {
	v := uint64(s)
	for i := 6; i > 0; i-- {
		if unit := uint64(1) << (10 * i); v != 0 && v%unit == 0 {
			return strconv.FormatUint(v/unit, 10) + "BKMGTPE"[i:i+1]
		}
	}
	return strconv.FormatUint(v, 10)
}

// nodeError is a value of the file that cannot be read; Parse names its
// key.
type nodeError struct {
	Line, Column int
	Err          error
}

func (e *nodeError) Error() string { return fmt.Sprintf("line %d: %v", e.Line, e.Err) }

func (e *nodeError) Unwrap() error { return e.Err }

// Percent is a percentage, written "90%" (or "90"), 0 < p <= 100 (the
// upper bound is checked by the option that uses it; a percentage of a
// limit may be 100).
type Percent float64

// ParsePercent parses "90%", "90", "87.5%".
func ParsePercent(s string) (Percent, error) {
	t := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s), "%"))
	v, err := strconv.ParseFloat(t, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, fmt.Errorf("invalid percentage %q (e.g. 90%%)", s)
	}
	if v <= 0 {
		return 0, fmt.Errorf("percentage %q must be above 0", s)
	}
	return Percent(v), nil
}

func (p *Percent) UnmarshalYAML(n *yaml.Node) error {
	v, err := ParsePercent(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: %w", n.Line, err)
	}
	*p = v
	return nil
}

// String writes p as "90%".
func (p Percent) String() string { return strconv.FormatFloat(float64(p), 'f', -1, 64) + "%" }

// Duration accepts Go durations plus days ("30d", "1d12h") and "0".
type Duration time.Duration

// ErrDurationTooLong: a duration does not fit into a Duration.
var ErrDurationTooLong = errors.New("too long")

// maxDays is the longest whole number of days a Duration holds.
const maxDays = math.MaxInt64 / int64(24*time.Hour)

// ParseDuration parses a duration with an optional leading day count.
func ParseDuration(s string) (Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("empty duration")
	}
	if s == "0" {
		return 0, nil
	}
	in := s
	var days int64
	if i := strings.IndexByte(s, 'd'); i > 0 {
		d, err := strconv.ParseInt(s[:i], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid duration %q", in)
		}
		days, s = d, s[i+1:]
	}
	var rest time.Duration
	if s != "" {
		var err error
		rest, err = time.ParseDuration(s)
		if err != nil {
			return 0, fmt.Errorf("invalid duration %q (e.g. 24h, 7d, 0)", s)
		}
	}
	if days < 0 || rest < 0 {
		return 0, fmt.Errorf("negative duration %q", in)
	}
	// time.Duration ends at about 292 years: more would wrap around.
	if days > maxDays || time.Duration(days)*24*time.Hour > math.MaxInt64-rest {
		return 0, fmt.Errorf("duration %q %w (at most %dd)", in, ErrDurationTooLong, maxDays)
	}
	return Duration(time.Duration(days)*24*time.Hour + rest), nil
}

// String writes d the way the config does: "0", "90s", "2h", "1h30m",
// "24h", "7d", "2d12h" (days from two days on; "24h" stays "24h").
func (d Duration) String() string {
	if d == 0 {
		return "0"
	}
	t := time.Duration(d)
	var s string
	if days := t / (24 * time.Hour); days >= 2 {
		s = strconv.FormatInt(int64(days), 10) + "d"
		t -= days * 24 * time.Hour
		if t == 0 {
			return s
		}
	}
	g := t.String()
	if strings.HasSuffix(g, "m0s") {
		g = strings.TrimSuffix(g, "0s")
	}
	if strings.HasSuffix(g, "h0m") {
		g = strings.TrimSuffix(g, "0m")
	}
	return s + g
}

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	v, err := ParseDuration(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: %w", n.Line, err)
	}
	*d = v
	return nil
}

// Schedule is a daily time window "HH:MM-HH:MM"; it may cross midnight.
type Schedule struct {
	Start, End time.Duration // since midnight
	set        bool
}

// ParseSchedule parses "02:00-06:00".
func ParseSchedule(s string) (Schedule, error) {
	a, b, ok := strings.Cut(strings.TrimSpace(s), "-")
	if !ok {
		return Schedule{}, fmt.Errorf("invalid schedule %q (e.g. \"02:00-06:00\")", s)
	}
	start, err1 := parseClock(a)
	end, err2 := parseClock(b)
	if err1 != nil || err2 != nil || start == end {
		return Schedule{}, fmt.Errorf("invalid schedule %q (e.g. \"02:00-06:00\")", s)
	}
	return Schedule{Start: start, End: end, set: true}, nil
}

func parseClock(s string) (time.Duration, error) {
	t, err := time.Parse("15:04", strings.TrimSpace(s))
	if err != nil {
		return 0, err
	}
	return time.Duration(t.Hour())*time.Hour + time.Duration(t.Minute())*time.Minute, nil
}

func (s *Schedule) UnmarshalYAML(n *yaml.Node) error {
	v, err := ParseSchedule(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: %w", n.Line, err)
	}
	*s = v
	return nil
}

func (s Schedule) String() string {
	f := func(d time.Duration) string { return fmt.Sprintf("%02d:%02d", int(d.Hours()), int(d.Minutes())%60) }
	return f(s.Start) + "-" + f(s.End)
}

// EndAfter returns when the window that contains t ends. ok is false if t
// lies outside the window.
func (s Schedule) EndAfter(t time.Time) (end time.Time, ok bool) {
	_, end, ok = s.Window(t)
	return end, ok
}

// Window returns the window that contains t. ok is false if t lies
// outside the window. A window crossing midnight started the day before.
//
// Start and end are wall-clock times of t's location, computed per day:
// on a DST change day the window keeps its configured end. A start that
// does not exist (spring forward, 02:00 in Europe/Berlin) normalizes
// forward (03:00 CEST: the window is an hour short); a start that exists
// twice (fall back) is the second one, as time.Date resolves it (02:00
// CET: the window keeps its usual length).
func (s Schedule) Window(t time.Time) (start, end time.Time, ok bool) {
	for _, day := range []int{-1, 0} {
		st := wallClock(t, day, s.Start)
		e := wallClock(t, day, s.End)
		if s.End <= s.Start {
			e = wallClock(t, day+1, s.End)
		}
		if !t.Before(st) && t.Before(e) {
			return st, e, true
		}
	}
	return time.Time{}, time.Time{}, false
}

// NextStart returns the first start of the window strictly after t.
func (s Schedule) NextStart(t time.Time) time.Time {
	st := wallClock(t, 0, s.Start)
	if !st.After(t) {
		st = wallClock(t, 1, s.Start)
	}
	return st
}

// wallClock returns the wall-clock time clock (since midnight) on the day of t
// plus day days, in t's location.
func wallClock(t time.Time, day int, clock time.Duration) time.Time {
	h, m := int(clock/time.Hour), int(clock%time.Hour/time.Minute)
	return time.Date(t.Year(), t.Month(), t.Day()+day, h, m, 0, 0, t.Location())
}
