package mover

import (
	"fmt"

	"zfs-tierd/internal/shell"
	"zfs-tierd/internal/zfs"
)

// SafetyPropNames are the properties the rewrite safety rules read; they
// are part of zfs.TreePropNames.
var SafetyPropNames = []string{"checksum", "compression", "dedup", "encryptionroot"}

// Safety holds what the rewrite safety rules depend on: the
// kernel module version (the bugs are in the module) and
// rewrite_flags.physical.
type Safety struct {
	Kmod     zfs.Version
	Physical string // auto, on, off; "" counts as auto
}

// Refusal says why the mover must not rewrite a filesystem.
type Refusal struct {
	Member string
	Msg    string   // full sentence for check and the log
	Short  string   // for status columns and the setup footer
	Fix    []string // suggested commands
}

// nopwriteChecksums are the checksums for which ZFS skips writing a block
// whose content is unchanged (nopwrite), if compression is on.
var nopwriteChecksums = map[string]bool{"sha256": true, "sha512": true, "skein": true, "edonr": true, "blake3": true}

// NoEffect returns why `zfs rewrite` cannot move the blocks of filesystem
// name with props, nil if it can. Measured on ZFS 2.4.4: with
// dedup other than off, and with a nopwrite checksum together
// with any compression other than off, rewrite exits 0 and every block
// stays where it was, with and without -P. After switching dedup off,
// checksum to on or compression off, rewrite moves the existing blocks.
func (s Safety) NoEffect(name string, props map[string]zfs.Prop) *Refusal {
	dedup := props["dedup"].Value
	if dedup != "" && dedup != "off" && !s.Kmod.Has(zfs.FixDedup) {
		return &Refusal{Member: name,
			Msg: fmt.Sprintf("zfs rewrite has no effect on %s: with dedup=%s rewritten blocks stay where they are "+
				"(OpenZFS PR #19389); the mover cannot move its files", name, dedup),
			Short: "dedup=" + dedup + ": zfs rewrite has no effect",
			Fix: []string{fmt.Sprintf("zfs set dedup=off %s   # affects only blocks written afterwards; zfs rewrite counts, "+
				"so the mover moves the existing files then (they lose deduplication)", shell.Quote(name))},
		}
	}
	ck, comp := props["checksum"].Value, props["compression"].Value
	if nopwriteChecksums[ck] && comp != "" && comp != "off" && !s.Kmod.Has(zfs.FixNopwrite) {
		return &Refusal{Member: name,
			Msg: fmt.Sprintf("zfs rewrite has no effect on %s: checksum=%s with compression=%s lets ZFS skip "+
				"unchanged blocks (nopwrite, OpenZFS #19372); the mover cannot move its files", name, ck, comp),
			Short: fmt.Sprintf("checksum=%s with compression: zfs rewrite has no effect (nopwrite)", ck),
			Fix: []string{fmt.Sprintf("zfs set checksum=on %s   # affects only blocks written afterwards; zfs rewrite counts, "+
				"so the mover moves the existing files then", shell.Quote(name))},
		}
	}
	return nil
}

// Encrypted reports whether a filesystem is encrypted (its encryptionroot
// is set).
func Encrypted(props map[string]zfs.Prop) bool {
	r := props["encryptionroot"].Value
	return r != "" && r != "-"
}

// NoPhysical reports whether -P must not be used on filesystem props:
// it is encrypted and the module lacks the fix for raw sends (OpenZFS
// #19366): with -P the next raw incremental send leaves the rewritten
// blocks out and the replica cannot be mounted.
func (s Safety) NoPhysical(props map[string]zfs.Prop) bool {
	return Encrypted(props) && !s.Kmod.Has(zfs.FixEncryptedPhysical)
}

// EncryptedPhysicalMsg explains why encrypted datasets never get -P.
const EncryptedPhysicalMsg = "zfs rewrite -P on an encrypted dataset breaks raw incremental sends on this ZFS " +
	"(the replica cannot be mounted, OpenZFS #19366, fixed in no release yet)"

// Refuse returns why the mover must not rewrite filesystem name at all,
// nil if it may: rewrite has no effect there, or rewrite_flags.physical
// is on and the filesystem is encrypted (-P is never used there, and on
// means -P or nothing).
func (s Safety) Refuse(name string, props map[string]zfs.Prop) *Refusal {
	if rf := s.NoEffect(name, props); rf != nil {
		return rf
	}
	if s.Physical == "on" && s.NoPhysical(props) {
		return &Refusal{Member: name,
			Msg: fmt.Sprintf("%s is encrypted and rewrite_flags.physical is on: %s, so the mover refuses it",
				name, EncryptedPhysicalMsg),
			Short: "encrypted, and rewrite_flags.physical is on",
			Fix:   []string{"set rewrite_flags.physical: auto in the config   # encrypted datasets are then moved without -P"},
		}
	}
	return nil
}
