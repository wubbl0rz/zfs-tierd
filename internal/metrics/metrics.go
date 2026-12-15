// Package metrics writes the metrics file for node_exporter's textfile
// collector: the last mover run of each kind and the SSD fill of each
// pool, in the Prometheus text format. No server: node_exporter reads
// the file.
package metrics

import (
	"fmt"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"zfs-tierd/internal/fsx"
	"zfs-tierd/internal/runlog"
)

// FileName is the metrics file in the textfile directory. The collector
// reads only *.prom files, so the temporary file of the atomic write is
// never read half-written.
const FileName = "zfs_tierd.prom"

// Data is what the file shows.
type Data struct {
	Version string
	// Runs are the last run of each kind (runlog.Kind*).
	Runs []runlog.Run
	// Pools are the pools with an enabled dataset.
	Pools []Pool
}

// Pool is the SSD of one pool.
type Pool struct {
	Name string
	// HasFill: Used and Limit were read (a special vdev, read now).
	HasFill     bool
	Used, Limit uint64
	// HasFullDays: the forecast of days until the SSD is full is known.
	HasFullDays bool
	FullDays    float64
	// EmergencyRuns counts the emergency runs of the last 7 days.
	EmergencyRuns int
}

// Results lists every run result; zfs_tierd_last_run_result has one
// series per result, 1 for the run's.
var Results = []string{runlog.ResultOK, runlog.ResultPartial, runlog.ResultFailed, runlog.ResultStopped}

// family is one metric with its samples.
type family struct {
	name, help string
	samples    []sample
}

type sample struct {
	labels []string // name, value, name, value …
	value  string
}

// Format returns d in the Prometheus text format. Metrics without a
// sample are left out.
func Format(d Data) []byte {
	fams := []*family{{name: "zfs_tierd_build_info", help: "Version of zfs-tierd that wrote this file.",
		samples: []sample{{labels: []string{"version", d.Version}, value: "1"}}}}
	add := func(name, help string) *family {
		f := &family{name: name, help: help}
		fams = append(fams, f)
		return f
	}
	end := add("zfs_tierd_last_run_timestamp_seconds", "End of the last mover run, Unix time.")
	dur := add("zfs_tierd_last_run_duration_seconds", "Duration of the last mover run.")
	res := add("zfs_tierd_last_run_result", "Result of the last mover run: 1 for its result, 0 for the others.")
	files := add("zfs_tierd_last_run_moved_files", "Files the last mover run moved to the HDDs.")
	bytes := add("zfs_tierd_last_run_moved_bytes", "Bytes the last mover run moved to the HDDs.")
	corr := add("zfs_tierd_last_run_corrected_files", "Files the last mover run brought back to the SSD.")
	skip := add("zfs_tierd_last_run_skipped_files", "Files the last mover run skipped.")
	warn := add("zfs_tierd_last_run_warnings", "WARN lines the last mover run logged.")
	errs := add("zfs_tierd_last_run_errors", "ERROR lines the last mover run logged.")
	for _, r := range d.Runs {
		k := []string{"kind", r.Kind}
		end.add(k, unix(r.Ended))
		dur.add(k, float(r.Duration().Round(time.Millisecond).Seconds()))
		for _, x := range Results {
			v := "0"
			if r.Result == x {
				v = "1"
			}
			res.add([]string{"kind", r.Kind, "result", x}, v)
		}
		files.add(k, strconv.Itoa(r.Files))
		bytes.add(k, strconv.FormatUint(r.Bytes, 10))
		corr.add(k, strconv.Itoa(r.Corrected))
		skip.add(k, strconv.Itoa(r.Skipped))
		warn.add(k, strconv.Itoa(r.Warnings))
		errs.add(k, strconv.Itoa(r.Errors))
	}
	used := add("zfs_tierd_ssd_used_bytes", "Bytes allocated on the SSD (special vdevs).")
	limit := add("zfs_tierd_ssd_data_limit_bytes", "Data limit of the SSD: its size less the metadata reserve.")
	full := add("zfs_tierd_ssd_full_days", "Forecast: days until the fill after the nightly runs reaches the data limit.")
	em := add("zfs_tierd_emergency_runs_7d", "Emergency runs in the last 7 days.")
	for _, p := range d.Pools {
		l := []string{"pool", p.Name}
		if p.HasFill {
			used.add(l, strconv.FormatUint(p.Used, 10))
			limit.add(l, strconv.FormatUint(p.Limit, 10))
		}
		if p.HasFullDays {
			full.add(l, float(math.Round(p.FullDays*100)/100))
		}
		em.add(l, strconv.Itoa(p.EmergencyRuns))
	}

	var b strings.Builder
	for _, f := range fams {
		if len(f.samples) == 0 {
			continue
		}
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s gauge\n", f.name, f.help, f.name)
		for _, s := range f.samples {
			b.WriteString(f.name)
			if len(s.labels) > 0 {
				b.WriteByte('{')
				for i := 0; i < len(s.labels); i += 2 {
					if i > 0 {
						b.WriteByte(',')
					}
					fmt.Fprintf(&b, "%s=\"%s\"", s.labels[i], escape(s.labels[i+1]))
				}
				b.WriteByte('}')
			}
			b.WriteString(" " + s.value + "\n")
		}
	}
	return []byte(b.String())
}

func (f *family) add(labels []string, value string) {
	f.samples = append(f.samples, sample{labels: labels, value: value})
}

func unix(t time.Time) string { return strconv.FormatInt(t.Unix(), 10) }

func float(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

// escape escapes a label value: backslash, double quote and newline.
func escape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s)
}

// Write writes data to FileName in dir atomically, mode 0644
// (node_exporter does not run as root).
func Write(dir string, data []byte) error {
	return fsx.WriteAtomic(filepath.Join(dir, FileName), data, 0o644)
}
