package check

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/emergency"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/shell"
	"zfs-tierd/internal/ssd"
	"zfs-tierd/internal/zfs"
)

// EnduranceWarnYears: an SSD of a special vdev projected to wear out
// sooner is a warning.
const EnduranceWarnYears = 3.0

// MinIostatUptime: the write rate of zpool iostat is an average since
// the pool's import; a shorter uptime tells too little about a day.
const MinIostatUptime = 24 * time.Hour

// Messages of the special vdev advisor.
const (
	WeakSpecialMsg = "the special vdev survives fewer failed disks than the data vdevs: it is the weakest part of the pool, " +
		"and losing it loses the whole pool"
	WearMsg           = "SSD wear of the special vdev"
	WearSoonMsg       = "an SSD of the special vdev wears out soon at the current write rate"
	WornOutMsg        = "an SSD of the special vdev reports its endurance used up (percentage used 100 or more): replace it"
	WearEarlyMsg      = "SSD wear of the special vdev: too little wear yet to project its life"
	NoWearToolMsg     = "cannot read the wear of the special vdev SSDs: smartctl (smartmontools) or nvme (nvme-cli) is not installed"
	WearUnreadableMsg = "cannot read the wear of a special vdev SSD"
	PLPMsg            = "power-loss protection of the special vdev SSDs cannot be detected reliably: SSDs with " +
		"power-loss protection (PLP) are recommended for special vdevs; check the datasheet"
)

// SpecialAdvice checks the special vdevs of pool (vs from zpool status
// -j) beyond what tiering needs: redundancy against the data vdevs, SSD
// wear and projected life at the current write rate, power-loss
// protection (a hint only), the fill trend and the emergency runs from
// the state directory of cfg. The nightly runs log the same findings:
// most users never run check after setup.
func SpecialAdvice(ctx context.Context, c *zfs.Client, pool string, vs []zfs.TopVdev, env Env, cfg *config.Config) []Finding {
	r := &Report{}
	redundancy(pool, vs, r)
	if env.Disks != nil {
		wear(ctx, c, pool, vs, env, r)
	}
	if cfg != nil && cfg.StateDir != "" {
		st, err := emergency.Load(emergency.Path(cfg.StateDir))
		if err == nil {
			var names []string
			for _, d := range cfg.Datasets {
				if d.Pool() == pool && d.IsEnabled() {
					names = append(names, d.Name)
				}
			}
			now := time.Now()
			if env.Now != nil {
				now = env.Now()
			}
			for _, n := range st.Notes(pool, names, now) {
				f := r.add(n.Level, pool, n.Msg, n.Attrs...)
				f.Fix, f.Note = n.Fix, n.Level == slog.LevelInfo
			}
		}
	}
	return r.Findings
}

// redundancy: a special vdev without redundancy is an error (losing it
// loses the pool); a mirror that survives fewer failed disks than the
// weakest data vdev a warning (raidz2 data with a 2-way special mirror).
func redundancy(pool string, vs []zfs.TopVdev, r *Report) {
	data := -1
	for _, v := range vs {
		if v.Class == "normal" && v.Type != "indirect" && v.Type != "hole" {
			if p := v.Parity(); data < 0 || p < data {
				data = p
			}
		}
	}
	for _, v := range vs {
		if v.Class != "special" {
			continue
		}
		dev := v.Name
		if len(v.Leaves) > 0 {
			dev = v.Leaves[0]
		}
		if v.Type != "mirror" {
			f := r.add(slog.LevelError, pool,
				fmt.Sprintf("special vdev %s (%s) has NO redundancy: if it fails, the WHOLE POOL is lost", v.Name, v.Type),
				"vdev", v.Name, "type", v.Type)
			f.Fix = []string{fmt.Sprintf("zpool attach %s %s <new-ssd>", shell.Quote(pool), shell.Quote(dev))}
			continue
		}
		if p := v.Parity(); data > p {
			f := r.add(slog.LevelWarn, pool, WeakSpecialMsg, "vdev", v.Name,
				"special_survives", fmt.Sprintf("%d failed disk(s)", p), "data_survives", fmt.Sprintf("%d failed disk(s)", data))
			f.Fix = []string{fmt.Sprintf("zpool attach %s %s <new-ssd>   # one more SSD in the mirror per disk the data vdevs survive",
				shell.Quote(pool), shell.Quote(dev))}
		}
	}
}

// uptime reads /proc/uptime.
func uptime() time.Duration {
	b, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0
	}
	f, _, _ := strings.Cut(string(b), " ")
	s, err := strconv.ParseFloat(f, 64)
	if err != nil {
		return 0
	}
	return time.Duration(s * float64(time.Second))
}

// wear reads the wear of the disks behind the special vdevs and projects
// their life at the write rate of zpool iostat (bytes written to the
// leaf since the import, averaged per day).
func wear(ctx context.Context, c *zfs.Client, pool string, vs []zfs.TopVdev, env Env, r *Report) {
	leaves := map[string][]string{} // disk → leaf paths
	for _, v := range vs {
		if v.Class != "special" {
			continue
		}
		for _, l := range v.Leaves {
			for _, d := range env.Disks.WholeDisks(l) {
				leaves[d] = append(leaves[d], l)
			}
		}
	}
	if len(leaves) == 0 {
		return // file vdevs (test pools)
	}
	disks := slices.Sorted(maps.Keys(leaves))
	if !env.Disks.HaveTool() {
		f := r.add(slog.LevelInfo, pool, NoWearToolMsg, "disks", strings.Join(disks, ","))
		f.Fix, f.Note = []string{ssd.InstallHint}, true
		return
	}
	var rates map[string]float64
	up := uptime()
	if env.Uptime != nil {
		up = env.Uptime()
	}
	if up >= MinIostatUptime {
		if out, err := c.R.Run(ctx, "zpool", "iostat", "-Hpv", "-P", pool); err == nil {
			rates = ssd.ParseIostat(out)
		}
	}
	var cache []string
	for _, d := range disks {
		w, err := env.Disks.Read(ctx, d)
		if err != nil {
			r.add(slog.LevelInfo, pool, WearUnreadableMsg, "disk", d, "err", err).Note = true
			continue
		}
		switch {
		case w.VolatileCache == nil:
			cache = append(cache, d+": unknown")
		case *w.VolatileCache:
			cache = append(cache, d+": yes")
		default:
			cache = append(cache, d+": no")
		}
		var daily float64
		for _, l := range leaves[d] {
			daily += rates[l] * 86400
		}
		attrs := []any{"disk", d, "model", w.Model}
		if w.PercentUsed >= 0 {
			attrs = append(attrs, "percentage_used", w.PercentUsed)
		}
		if w.Written > 0 {
			attrs = append(attrs, "written", mover.HumanBytes(w.Written))
		}
		if daily > 0 {
			attrs = append(attrs, "writes_per_day", mover.HumanBytes(uint64(daily)))
		}
		years, basis, ok := ssd.YearsLeft(w, daily)
		switch {
		case ok && basis == ssd.BasisWornOut:
			f := r.add(slog.LevelWarn, pool, WornOutMsg, attrs...)
			f.Fix = []string{fmt.Sprintf("zpool replace %s %s <new-ssd>", shell.Quote(pool), shell.Quote(leaves[d][0]))}
		case ok && years < EnduranceWarnYears:
			f := r.add(slog.LevelWarn, pool, WearSoonMsg, append(attrs, "years_left", fmt.Sprintf("%.1f", years), "basis", basis)...)
			f.Fix = []string{"plan the replacement; an SSD with a higher endurance rating (TBW/DWPD) for the special vdev",
				"rules.min_age: <shorter>   # in the config: data stays on the SSD for less time (it is written there once either way)"}
		case ok:
			f := r.add(slog.LevelInfo, pool, WearMsg, append(attrs, "years_left", fmt.Sprintf("%.0f", years), "basis", basis)...)
			f.Note = true
		case w.PercentUsed >= 0:
			r.add(slog.LevelInfo, pool, WearEarlyMsg, attrs...).Note = true
		default:
			r.add(slog.LevelInfo, pool, WearUnreadableMsg, append(attrs, "err", "the drive reports no wear indicator")...).Note = true
		}
	}
	if len(cache) > 0 {
		r.add(slog.LevelInfo, pool, PLPMsg, "volatile_write_cache", strings.Join(cache, ", ")).Note = true
	}
}
