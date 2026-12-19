// Package metrics renders what the daemon serves on /metrics in the
// Prometheus text exposition format 0.0.4, and keeps the running totals
// of the mover runs (Totals) that its counters come from.
package metrics

import (
	"math"
	"slices"
	"strconv"
	"strings"
)

// ContentType is the media type of Format's output.
const ContentType = "text/plain; version=0.0.4; charset=utf-8"

// Tiers and directions as the labels name them.
const (
	TierSSD = "ssd"
	TierHDD = "hdd"
	ToHDD   = "to_hdd"
	ToSSD   = "to_ssd"
)

// Data is one scrape.
type Data struct {
	Version  string
	Pools    []Pool
	Datasets []Dataset
	// Runs are the last run of each kind, in the order to show.
	Runs []Run
	// Totals are the running totals of the mover runs.
	Totals *Totals
	// Problems are the warnings and errors of the last run (nil: none
	// recorded).
	Problems *Problems
	// Pinned counts the entries of the keep list.
	Pinned int
}

// Pool is what a scrape read of one pool.
type Pool struct {
	Name string
	// HasSpace: the vdevs were read; HasSSD: the pool has a special vdev
	// with a data limit.
	HasSpace, HasSSD  bool
	SSDUsed, SSDLimit uint64
	HDDUsed, HDDSize  uint64
	// HasFullDays: the forecast is known; +Inf when the SSD does not fill.
	HasFullDays bool
	FullDays    float64
	// OpenWindows counts the open windows of the pool's filesystems.
	OpenWindows int
	// WindowsOnly: no configured dataset is on the pool, only an open
	// window.
	WindowsOnly bool
}

// Dataset is where the data of an enabled dataset was after the last
// run that planned it.
type Dataset struct {
	Pool, Name string
	SSD, HDD   uint64
	// At is the start of that run, Unix seconds.
	At int64
}

// Run is the last run of one kind.
type Run struct {
	Kind string
	// Ended is the end of the run, Unix seconds; Duration in seconds.
	Ended    int64
	Duration float64
	OK       bool
}

// Problems are the counts of the last run's WARN and ERROR lines.
type Problems struct{ Warnings, Errors int }

// family is one metric with its samples.
type family struct {
	name, help, typ string
	samples         []sample
}

type sample struct {
	labels []string // name, value, name, value …
	value  string
}

func (f *family) add(value string, labels ...string) {
	f.samples = append(f.samples, sample{labels: labels, value: value})
}

// Format returns d in the text exposition format. A metric without a
// sample is left out.
func Format(d Data) []byte {
	var fams []*family
	add := func(name, typ, help string) *family {
		f := &family{name: name, typ: typ, help: help}
		fams = append(fams, f)
		return f
	}
	gauge := func(name, help string) *family { return add(name, "gauge", help) }
	counter := func(name, help string) *family { return add(name, "counter", help) }

	gauge("zfs_tierd_build_info", "Version of the running zfs-tierd, always 1.").add("1", "version", d.Version)

	ssdUsed := gauge("zfs_tierd_ssd_used_bytes", "Bytes on the SSD (special vdevs).")
	ssdLimit := gauge("zfs_tierd_ssd_limit_bytes", "Data limit of the SSD: its size less the metadata reserve.")
	hddUsed := gauge("zfs_tierd_hdd_used_bytes", "Bytes on the HDDs (normal vdevs).")
	hddSize := gauge("zfs_tierd_hdd_size_bytes", "Size of the HDDs (normal vdevs).")
	full := gauge("zfs_tierd_ssd_full_days", "Forecast: days until the SSD is full after the nightly runs; +Inf: not growing.")
	windows := gauge("zfs_tierd_open_windows", "Open windows: filesystems whose writes go to the HDDs now.")
	for _, p := range d.Pools {
		l := []string{"pool", p.Name}
		if p.HasSpace {
			if p.HasSSD {
				ssdUsed.add(num(p.SSDUsed), l...)
				ssdLimit.add(num(p.SSDLimit), l...)
			}
			hddUsed.add(num(p.HDDUsed), l...)
			hddSize.add(num(p.HDDSize), l...)
		}
		if p.HasFullDays {
			full.add(flt(p.FullDays), l...)
		}
		windows.add(strconv.Itoa(p.OpenWindows), l...)
	}

	dsBytes := gauge("zfs_tierd_dataset_bytes", "Data of a dataset on each tier after the last run that planned it.")
	dsAt := gauge("zfs_tierd_dataset_placement_timestamp_seconds", "Start of the run that recorded zfs_tierd_dataset_bytes, Unix time.")
	for _, ds := range d.Datasets {
		dsBytes.add(num(ds.SSD), "pool", ds.Pool, "dataset", ds.Name, "tier", TierSSD)
		dsBytes.add(num(ds.HDD), "pool", ds.Pool, "dataset", ds.Name, "tier", TierHDD)
		dsAt.add(strconv.FormatInt(ds.At, 10), "pool", ds.Pool, "dataset", ds.Name)
	}

	runAt := gauge("zfs_tierd_last_run_timestamp_seconds", "End of the last run of this kind, Unix time.")
	runOK := gauge("zfs_tierd_last_run_success", "1 if the last run of this kind ended ok, 0 if it failed or was stopped.")
	runDur := gauge("zfs_tierd_last_run_duration_seconds", "Duration of the last run of this kind.")
	for _, r := range d.Runs {
		runAt.add(strconv.FormatInt(r.Ended, 10), "kind", r.Kind)
		ok := "0"
		if r.OK {
			ok = "1"
		}
		runOK.add(ok, "kind", r.Kind)
		runDur.add(flt(r.Duration), "kind", r.Kind)
	}

	files := counter("zfs_tierd_moved_files_total", "Files moved, by pool and direction.")
	bytes := counter("zfs_tierd_moved_bytes_total", "Bytes moved, by pool and direction.")
	skipped := gauge("zfs_tierd_skipped_files", "Files the last run skipped, by pool and reason.")
	emergency := counter("zfs_tierd_emergency_runs_total", "Emergency runs, by pool.")
	t := d.Totals
	if t == nil {
		t = &Totals{}
	}
	// The counters of the configured pools start at 0, so the first
	// run shows in increase().
	moved := t.sortedMoved()
	var runs []string
	for _, p := range d.Pools {
		if p.WindowsOnly {
			continue
		}
		runs = append(runs, p.Name)
		for _, dir := range []string{ToHDD, ToSSD} {
			if !slices.ContainsFunc(moved, func(m Moved) bool { return m.Pool == p.Name && m.Direction == dir }) {
				moved = append(moved, Moved{Pool: p.Name, Direction: dir})
			}
		}
	}
	slices.SortStableFunc(moved, compareMoved)
	for _, m := range moved {
		files.add(num(m.Files), "pool", m.Pool, "direction", m.Direction)
		bytes.add(num(m.Bytes), "pool", m.Pool, "direction", m.Direction)
	}
	for _, pool := range sortedKeys(t.EmergencyRuns) {
		if !slices.Contains(runs, pool) {
			runs = append(runs, pool)
		}
	}
	slices.Sort(runs)
	for _, pool := range runs {
		emergency.add(num(t.EmergencyRuns[pool]), "pool", pool)
	}
	{
		if t.Skipped != nil {
			for _, pool := range sortedKeys(t.Skipped.Pools) {
				for _, reason := range sortedKeys(t.Skipped.Pools[pool]) {
					skipped.add(strconv.Itoa(t.Skipped.Pools[pool][reason]), "pool", pool, "reason", reason)
				}
			}
		}
	}

	problems := gauge("zfs_tierd_problems", "WARN and ERROR lines of the last run.")
	if p := d.Problems; p != nil {
		problems.add(strconv.Itoa(p.Warnings), "level", "warn")
		problems.add(strconv.Itoa(p.Errors), "level", "error")
	}
	gauge("zfs_tierd_pinned_entries", "Entries of the keep list: pins and paths kept by move --to ssd.").add(strconv.Itoa(d.Pinned))

	var b strings.Builder
	for _, f := range fams {
		if len(f.samples) == 0 {
			continue
		}
		b.WriteString("# HELP " + f.name + " " + escapeHelp(f.help) + "\n")
		b.WriteString("# TYPE " + f.name + " " + f.typ + "\n")
		for _, s := range f.samples {
			b.WriteString(f.name)
			if len(s.labels) > 0 {
				b.WriteByte('{')
				for i := 0; i < len(s.labels); i += 2 {
					if i > 0 {
						b.WriteByte(',')
					}
					b.WriteString(s.labels[i] + `="` + escapeLabel(s.labels[i+1]) + `"`)
				}
				b.WriteByte('}')
			}
			b.WriteString(" " + s.value + "\n")
		}
	}
	return []byte(b.String())
}

// num formats v.
func num(v uint64) string { return strconv.FormatUint(v, 10) }

// flt formats v as the exposition format writes floats.
func flt(v float64) string {
	switch {
	case math.IsInf(v, 1):
		return "+Inf"
	case math.IsInf(v, -1):
		return "-Inf"
	case math.IsNaN(v):
		return "NaN"
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}

var (
	labelEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
	helpEscaper  = strings.NewReplacer(`\`, `\\`, "\n", `\n`)
)

func escapeLabel(s string) string { return labelEscaper.Replace(s) }
func escapeHelp(s string) string  { return helpEscaper.Replace(s) }

// Label returns s as a label value in snake case: "kept on SSD" is
// kept_on_ssd.
func Label(s string) string {
	var b strings.Builder
	under := false
	for _, r := range strings.ToLower(s) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			if under && b.Len() > 0 {
				b.WriteByte('_')
			}
			under = false
			b.WriteRune(r)
			continue
		}
		under = true
	}
	return b.String()
}

func sortedKeys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	slices.Sort(ks)
	return ks
}
