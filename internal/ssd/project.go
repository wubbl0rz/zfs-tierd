package ssd

import (
	"bufio"
	"bytes"
	"strconv"
	"strings"
)

// Bases of a projection.
const (
	// BasisWrites: the drive's wear per written byte so far, at the
	// current write rate of the pool (zpool iostat since the import).
	BasisWrites = "wear per written byte at the current write rate"
	// BasisAge: the average wear per power-on hour so far.
	BasisAge     = "average wear per power-on hour so far"
	BasisWornOut = "percentage used reached 100"
)

// MinPowerOnHours: below this the wear per hour says little.
const MinPowerOnHours = 30 * 24

// YearsLeft projects the remaining life of a drive with wear w that
// gets daily bytes per day (0 if unknown). ok is false when the wear
// tells nothing yet (percentage used unknown or 0: the value is an
// integer, a new drive reads 0 for months).
func YearsLeft(w Wear, daily float64) (years float64, basis string, ok bool) {
	pct := w.PercentUsed
	switch {
	case pct < 0 || pct == 0:
		return 0, "", false
	case pct >= 100:
		return 0, BasisWornOut, true
	case daily > 0 && w.Written > 0:
		perPct := float64(w.Written) / float64(pct)
		return float64(100-pct) * perPct / daily / 365, BasisWrites, true
	case w.PowerOnHours >= MinPowerOnHours:
		perPctHours := float64(w.PowerOnHours) / float64(pct)
		return float64(100-pct) * perPctHours / (24 * 365.25), BasisAge, true
	}
	return 0, "", false
}

// ParseIostat reads `zpool iostat -Hpv -P <pool>` (no interval: the
// averages since the import): the write bandwidth in bytes per second of
// every leaf vdev by its path. Interior vdevs (mirror-1, raidz2-0) and
// the pool line have no "/" in their name and are left out.
func ParseIostat(out []byte) map[string]float64 {
	m := map[string]float64{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		f := strings.Split(sc.Text(), "\t")
		if len(f) < 7 || !strings.HasPrefix(f[0], "/") {
			continue
		}
		if v, err := strconv.ParseFloat(f[6], 64); err == nil {
			m[f[0]] = v
		}
	}
	return m
}
