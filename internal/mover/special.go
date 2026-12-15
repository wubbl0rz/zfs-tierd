package mover

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"

	"zfs-tierd/internal/zfs"
)

// ReserveParam is the module parameter with the share of the special
// class ZFS keeps for metadata: above 100 - it new data
// blocks go to the HDDs.
const ReserveParam = "zfs_special_class_metadata_reserve_pct"

// DefaultReservePct is ReserveParam's default (OpenZFS 2.4).
const DefaultReservePct = 25.0

// SysModuleParam reads /sys/module/zfs/parameters/<name>.
func SysModuleParam(name string) (string, error) {
	b, err := os.ReadFile("/sys/module/zfs/parameters/" + name)
	return strings.TrimSpace(string(b)), err
}

// ReservePct reads ReserveParam with read (nil or unreadable: the
// default).
func ReservePct(read func(string) (string, error)) float64 {
	if read != nil {
		if s, err := read(ReserveParam); err == nil {
			if v, err := strconv.ParseFloat(s, 64); err == nil && v >= 0 && v <= 100 {
				return v
			}
		}
	}
	return DefaultReservePct
}

// Special is the special class of a pool: size, allocated bytes and the
// metadata reserve.
type Special struct {
	Size, Alloc uint64
	ReservePct  float64
}

// SpecialOf sums the special top-level vdevs of vs.
func SpecialOf(vs []zfs.TopVdev, reservePct float64) Special {
	s := Special{ReservePct: reservePct}
	for _, v := range vs {
		if v.Class == "special" {
			s.Size += v.Size
			s.Alloc += v.Alloc
		}
	}
	return s
}

// DataLimit is how much of the special class data may fill.
func (s Special) DataLimit() uint64 {
	return uint64(float64(s.Size) * (100 - s.ReservePct) / 100)
}

// Full reports whether the special class reached its data limit: new
// data blocks, rewrites included, go to the HDDs.
func (s Special) Full() bool { return s.Size > 0 && s.Alloc >= s.DataLimit() }

// Attrs are the log attributes of s.
func (s Special) Attrs() []any {
	return []any{"special_used", HumanBytes(s.Alloc), "special_size", HumanBytes(s.Size),
		"data_limit", fmt.Sprintf("%s (%.0f%%, %s=%g)", HumanBytes(s.DataLimit()), 100-s.ReservePct, ReserveParam, s.ReservePct)}
}

// Messages about pinned data and the special class.
const (
	// CorrectionFullMsg: the correction run is skipped while the special
	// class is above its data limit; its rewrites would land on the HDDs
	// again, every night, each round pinning another copy in snapshots.
	CorrectionFullMsg = "pinned/window data does not fit on the SSD: the special vdev is above its data limit, " +
		"correction run skipped (its rewrites would land on the HDDs again)"
	// PinnedTooBigMsg: the pinned files alone need more than the data
	// limit of the special class.
	PinnedTooBigMsg = "pinned files do not fit on the SSD: they need more than the special vdev holds for data; " +
		"the correction run cannot keep them there"
)

// PinnedFixes are the suggestions for PinnedTooBigMsg and
// CorrectionFullMsg.
var PinnedFixes = []string{
	"pin less (rules.pinned), or add SSD space: zpool add <pool> special mirror <ssd1> <ssd2>",
}

// PinnedFit reports pinned bytes of dataset that do not fit the data
// limit of the special class: check --full (by file
// size) and every plan (by the inventory) say the same. nil if they fit.
func PinnedFit(dataset string, pinned uint64, sp Special) *PatternMsg {
	if sp.Size == 0 || pinned <= sp.DataLimit() {
		return nil
	}
	return &PatternMsg{Level: slog.LevelWarn, Msg: PinnedTooBigMsg,
		Attrs: append([]any{"dataset", dataset, "pinned", HumanBytes(pinned)}, sp.Attrs()...), Fix: PinnedFixes[0],
		Text: fmt.Sprintf("%s (pinned %s, special vdev %s, %.0f%% of it for data: %s)", PinnedTooBigMsg,
			HumanBytes(pinned), HumanBytes(sp.Size), 100-sp.ReservePct, HumanBytes(sp.DataLimit()))}
}

// specialFull reads the special class of p's pool now: true if it is
// above its data limit (the correction run is then skipped). A
// failing read is logged and counts as not full.
func (e *Env) specialFull(ctx context.Context, p *Plan) (Special, bool) {
	vs, err := e.ZFS.PoolVdevs(ctx, p.Pool)
	if err != nil {
		e.Log.Warn("cannot read the special vdev fill before the correction run", "pool", p.Pool, "err", err)
		return Special{}, false
	}
	sp := SpecialOf(vs, ReservePct(e.ModuleParam))
	return sp, sp.Full()
}
