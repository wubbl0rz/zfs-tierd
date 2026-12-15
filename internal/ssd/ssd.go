// Package ssd reads the wear of the SSDs behind a pool's special vdevs
// (SMART/NVMe health via smartctl or nvme-cli) and projects their
// remaining life from the write rate. It reads only; every value it
// cannot get is reported as unknown, never guessed.
package ssd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// Wear is what the drive reports about its wear.
type Wear struct {
	Device   string // /dev/nvme0n1, /dev/sda
	Protocol string // "NVMe" or "ATA" ("" if unknown)
	Model    string
	// PercentUsed is the drive's estimate of its used endurance (NVMe
	// "Percentage Used", ATA "Percentage Used Endurance Indicator" or a
	// vendor wear attribute); may exceed 100; -1 if unknown.
	PercentUsed int
	// Written is the bytes the host wrote to the drive over its life, 0
	// if unknown.
	Written uint64
	// PowerOnHours, 0 if unknown.
	PowerOnHours uint64
	// VolatileCache: the NVMe controller reports a volatile write cache
	// (nvme id-ctrl "vwc" bit 0); nil if unknown.
	VolatileCache *bool
	// Source names the tool the values came from ("smartctl", "nvme").
	Source string
}

// nvmeDataUnit is the unit of NVMe "Data Units Written": 1000 blocks of
// 512 bytes.
const nvmeDataUnit = 512 * 1000

// smartctlJSON is the part of `smartctl -j -a` used here (smartmontools
// 7.x JSON format).
type smartctlJSON struct {
	Smartctl struct {
		ExitStatus int `json:"exit_status"`
	} `json:"smartctl"`
	Device struct {
		Name     string `json:"name"`
		Protocol string `json:"protocol"`
	} `json:"device"`
	ModelName  string `json:"model_name"`
	ScsiModel  string `json:"scsi_model_name"`
	LogicalBS  uint64 `json:"logical_block_size"`
	NVMeHealth *struct {
		PercentageUsed   *int    `json:"percentage_used"`
		DataUnitsWritten *uint64 `json:"data_units_written"`
		PowerOnHours     uint64  `json:"power_on_hours"`
	} `json:"nvme_smart_health_information_log"`
	PowerOnTime struct {
		Hours uint64 `json:"hours"`
	} `json:"power_on_time"`
	EnduranceUsed *struct {
		CurrentPercent *int `json:"current_percent"`
	} `json:"endurance_used"`
	ATAAttrs *struct {
		Table []struct {
			ID    int    `json:"id"`
			Name  string `json:"name"`
			Value int    `json:"value"`
			Raw   struct {
				Value uint64 `json:"value"`
			} `json:"raw"`
		} `json:"table"`
	} `json:"ata_smart_attributes"`
	ATAStats *struct {
		Pages []struct {
			Number int `json:"number"`
			Table  []struct {
				Name  string `json:"name"`
				Value *int   `json:"value"`
			} `json:"table"`
		} `json:"pages"`
	} `json:"ata_device_statistics"`
}

// ParseSmartctl parses `smartctl -j -a <dev>`.
func ParseSmartctl(data []byte) (Wear, error) {
	var j smartctlJSON
	if err := json.Unmarshal(data, &j); err != nil {
		return Wear{}, fmt.Errorf("smartctl -j: %w", err)
	}
	w := Wear{Device: j.Device.Name, Protocol: j.Device.Protocol, Model: strings.TrimSpace(j.ModelName),
		PercentUsed: -1, PowerOnHours: j.PowerOnTime.Hours, Source: "smartctl"}
	if w.Model == "" {
		w.Model = strings.TrimSpace(j.ScsiModel)
	}
	if h := j.NVMeHealth; h != nil {
		if h.PercentageUsed != nil {
			w.PercentUsed = *h.PercentageUsed
		}
		if h.DataUnitsWritten != nil {
			w.Written = *h.DataUnitsWritten * nvmeDataUnit
		}
		if w.PowerOnHours == 0 {
			w.PowerOnHours = h.PowerOnHours
		}
	}
	if w.PercentUsed < 0 && j.EnduranceUsed != nil && j.EnduranceUsed.CurrentPercent != nil {
		w.PercentUsed = *j.EnduranceUsed.CurrentPercent
	}
	if w.PercentUsed < 0 && j.ATAStats != nil {
		// Device statistics page 7, "Percentage Used Endurance
		// Indicator" (ACS-3), the vendor-neutral ATA value.
		for _, p := range j.ATAStats.Pages {
			for _, e := range p.Table {
				if p.Number == 7 && strings.HasPrefix(e.Name, "Percentage Used Endurance") && e.Value != nil {
					w.PercentUsed = *e.Value
				}
			}
		}
	}
	if a := j.ATAAttrs; a != nil {
		bs := j.LogicalBS
		if bs == 0 {
			bs = 512
		}
		for _, e := range a.Table {
			switch {
			case e.ID == 241 && strings.Contains(e.Name, "LBA"):
				// Total_LBAs_Written: logical blocks (most vendors).
				w.Written = e.Raw.Value * bs
			case e.ID == 9 && w.PowerOnHours == 0:
				w.PowerOnHours = e.Raw.Value
			}
		}
		if w.PercentUsed < 0 {
			// Vendor wear attributes count the normalized value down
			// from 100: 177 Wear_Leveling_Count (Samsung), 231
			// SSD_Life_Left, 233 Media_Wearout_Indicator (Intel).
			for _, id := range []int{177, 231, 233} {
				for _, e := range a.Table {
					if e.ID == id && e.Value > 0 && e.Value <= 100 && w.PercentUsed < 0 {
						w.PercentUsed = 100 - e.Value
					}
				}
			}
		}
	}
	return w, nil
}

// ParseNvmeSmartLog parses `nvme smart-log -o json <dev>` (nvme-cli 1.x
// and 2.x name the wear "percent_used", some "percentage_used").
func ParseNvmeSmartLog(data []byte) (Wear, error) {
	var j map[string]any
	if err := json.Unmarshal(data, &j); err != nil {
		return Wear{}, fmt.Errorf("nvme smart-log: %w", err)
	}
	num := func(keys ...string) (uint64, bool) {
		for _, k := range keys {
			if v, ok := j[k].(float64); ok && v >= 0 {
				return uint64(v), true
			}
		}
		return 0, false
	}
	w := Wear{Protocol: "NVMe", PercentUsed: -1, Source: "nvme"}
	if v, ok := num("percent_used", "percentage_used"); ok {
		w.PercentUsed = int(v)
	}
	if v, ok := num("data_units_written"); ok {
		w.Written = v * nvmeDataUnit
	}
	w.PowerOnHours, _ = num("power_on_hours")
	return w, nil
}

// ParseNvmeIDCtrl reads model and the volatile write cache bit from
// `nvme id-ctrl -o json <dev>`.
func ParseNvmeIDCtrl(data []byte) (model string, volatile *bool, err error) {
	var j struct {
		MN  string   `json:"mn"`
		VWC *float64 `json:"vwc"`
	}
	if err := json.Unmarshal(data, &j); err != nil {
		return "", nil, fmt.Errorf("nvme id-ctrl: %w", err)
	}
	if j.VWC != nil {
		v := uint64(*j.VWC)&1 == 1
		volatile = &v
	}
	return strings.TrimSpace(j.MN), volatile, nil
}

// Runner runs a command and returns its stdout (zfs.Runner fits); on a
// non-zero exit the stdout is returned with the error.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

// Reader reads the wear of disks.
type Reader struct {
	R Runner
	// LookPath finds a tool (exec.LookPath, with /usr/sbin and /sbin).
	LookPath func(name string) (string, error)
	// SysBlock is /sys/class/block, DevDir /dev (tests use temporary
	// directories).
	SysBlock string
}

// ErrNoTool: neither smartctl nor nvme-cli is installed.
var ErrNoTool = errors.New("neither smartctl (smartmontools) nor nvme (nvme-cli) is installed")

// InstallHint says how to get the tools.
const InstallHint = "apt install smartmontools   # or nvme-cli for NVMe SSDs"

// LookPath is exec.LookPath falling back to /usr/sbin and /sbin (where
// smartctl lives on Debian, outside a normal user's PATH).
func LookPath(name string) (string, error) {
	if p, err := exec.LookPath(name); err == nil {
		return p, nil
	}
	for _, d := range []string{"/usr/sbin", "/sbin"} {
		p := filepath.Join(d, name)
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && st.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", exec.ErrNotFound
}

// HaveTool reports whether smartctl or nvme-cli is installed.
func (r *Reader) HaveTool() bool {
	_, e1 := r.LookPath("smartctl")
	_, e2 := r.LookPath("nvme")
	return e1 == nil || e2 == nil
}

// Read reads the wear of the whole disk dev: smartctl first, nvme-cli
// for NVMe drives when smartctl is missing or did not report the wear;
// the volatile write cache from nvme id-ctrl when nvme-cli is there.
func (r *Reader) Read(ctx context.Context, dev string) (Wear, error) {
	w := Wear{Device: dev, PercentUsed: -1}
	var errs []error
	got := false
	if p, err := r.LookPath("smartctl"); err == nil {
		out, err := r.R.Run(ctx, p, "-j", "-a", dev)
		// smartctl's exit status is a bit mask: bits 0 and 1 are a
		// command line error and a device that cannot be opened; the
		// others report the drive's state and still come with data.
		if sw, perr := ParseSmartctl(out); perr == nil && (err == nil || smartctlUsable(out)) {
			sw.Device = dev
			w, got = sw, true
		} else if err != nil {
			errs = append(errs, err)
		} else {
			errs = append(errs, perr)
		}
	}
	nvme := strings.HasPrefix(filepath.Base(dev), "nvme")
	if p, err := r.LookPath("nvme"); err == nil && nvme {
		if !got || w.PercentUsed < 0 {
			out, err := r.R.Run(ctx, p, "smart-log", "-o", "json", dev)
			if err == nil {
				if nw, perr := ParseNvmeSmartLog(out); perr == nil {
					nw.Device, nw.Model = dev, w.Model
					w, got = nw, true
				} else {
					errs = append(errs, perr)
				}
			} else {
				errs = append(errs, err)
			}
		}
		if out, err := r.R.Run(ctx, p, "id-ctrl", "-o", "json", dev); err == nil {
			if m, vwc, perr := ParseNvmeIDCtrl(out); perr == nil {
				w.VolatileCache = vwc
				if w.Model == "" {
					w.Model = m
				}
			}
		}
	}
	if !got {
		if len(errs) == 0 {
			return w, ErrNoTool
		}
		return w, errors.Join(errs...)
	}
	if w.Protocol == "" && nvme {
		w.Protocol = "NVMe"
	}
	return w, nil
}

// smartctlUsable: the exit status in the JSON has neither the command
// line bit nor the open-failed bit set.
func smartctlUsable(out []byte) bool {
	var j smartctlJSON
	if json.Unmarshal(out, &j) != nil {
		return false
	}
	return j.Smartctl.ExitStatus&3 == 0 && (j.NVMeHealth != nil || j.ATAAttrs != nil || j.EnduranceUsed != nil)
}

// WholeDisks returns the whole disks (/dev/sda, /dev/nvme0n1) behind a
// vdev path: a partition is resolved to its disk, a device-mapper
// device (LUKS, LVM) to the disks below it. Not a block device (a file
// vdev): nil.
func (r *Reader) WholeDisks(path string) []string {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil
	}
	st, err := os.Stat(real)
	if err != nil || st.Mode()&os.ModeDevice == 0 || st.Mode()&os.ModeCharDevice != 0 {
		return nil
	}
	var out []string
	r.disks(filepath.Base(real), &out, 0)
	return out
}

func (r *Reader) disks(name string, out *[]string, depth int) {
	if depth > 8 {
		return
	}
	sys := filepath.Join(r.SysBlock, name)
	if slaves, err := os.ReadDir(filepath.Join(sys, "slaves")); err == nil && len(slaves) > 0 {
		for _, s := range slaves {
			r.disks(s.Name(), out, depth+1)
		}
		return
	}
	disk := name
	if _, err := os.Stat(filepath.Join(sys, "partition")); err == nil {
		if real, err := filepath.EvalSymlinks(sys); err == nil {
			disk = filepath.Base(filepath.Dir(real))
		}
	}
	dev := "/dev/" + disk
	if !slices.Contains(*out, dev) {
		*out = append(*out, dev)
	}
}
