package main

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/fsx"
)

// ownerUID may own the config, the state directory and the binary
// besides root (unit tests: the user running them).
var ownerUID uint32

// checkConfig refuses a config file that somebody other than root can
// change, through the file or a directory above it:
// it decides what root does with the pools.
func checkConfig(path string) error {
	return allowUnsafe(fsx.CheckOwner("config file", path, ownerUID))
}

// checkStateDir refuses a state directory others can change (the keep
// list, the night journals).
func checkStateDir(dir string) error {
	return allowUnsafe(fsx.CheckOwner("state directory", dir, ownerUID))
}

// UnsafeAllowedMsg is the warning that replaces the refusal of an
// unsafe config or state directory with --allow-unsafe-paths.
const UnsafeAllowedMsg = "unsafe path used anyway (--allow-unsafe-paths)"

// allowUnsafePaths is --allow-unsafe-paths (test setups owned by a
// normal user); unsafeLog takes its warnings.
var (
	allowUnsafePaths bool
	unsafeLog        *slog.Logger
)

// allowUnsafe turns an unsafe path into a warning with
// --allow-unsafe-paths; other errors pass.
func allowUnsafe(err error) error {
	if _, ok := errors.AsType[*fsx.UnsafeError](err); !ok || !allowUnsafePaths {
		return err
	}
	if unsafeLog != nil {
		unsafeLog.Warn(UnsafeAllowedMsg, "err", err)
	}
	return nil
}

// UnsafeFlagHint is the fix of a refused config or state directory in a
// test setup; a real one belongs to root and needs no hint.
const UnsafeFlagHint = "for tests: --allow-unsafe-paths"

// NoConfigFix is the fix of a missing config: it lists the datasets
// that can be added.
const NoConfigFix = "zfs-tierd dataset"

// noConfigMsg is the line of every command that finds no config at path.
func noConfigMsg(path string) string { return (&config.NotFoundError{Path: path}).Error() }

// InvalidConfigFix is the fix of a config that cannot be parsed or
// validated.
const InvalidConfigFix = "zfs-tierd config edit"

// configFix returns the fix of an error loading the config or the state
// directory, "" if there is no single one.
func configFix(err error) string {
	if _, ok := errors.AsType[*fsx.UnsafeError](err); ok {
		return UnsafeFlagHint
	}
	if _, ok := errors.AsType[*config.NotFoundError](err); ok {
		return NoConfigFix
	}
	if _, ok := errors.AsType[*config.InvalidError](err); ok {
		return InvalidConfigFix
	}
	return ""
}

// fixAttrs are attrs plus "fix" if err has one (configFix).
func fixAttrs(err error, attrs ...any) []any {
	if f := configFix(err); f != "" {
		attrs = append(attrs, "fix", f)
	}
	return attrs
}

// daemonLoadFix is the fix of a config the daemon cannot load (start
// or reload): configFix, else a reload once the cause is fixed.
func daemonLoadFix(err error) string {
	if f := configFix(err); f != "" {
		return f
	}
	return "systemctl reload zfs-tierd"
}

// logConfigErr logs a config or state directory that cannot be used:
// the cause is the message (the same in every command), the fix its
// own attr.
func logConfigErr(log *slog.Logger, err error) {
	log.Error(err.Error(), fixAttrs(err)...)
}

// BinaryUnsafeMsg is the warning about a binary others can replace.
const BinaryUnsafeMsg = "unsafe binary"

// binaryOnce: the binary is checked once per process.
var binaryOnce sync.Once

// warnBinary warns once per process if the running binary, or a
// directory above it, can be changed by another user than root. Only a
// warning: whoever can replace it has done so before this check runs.
func warnBinary(log *slog.Logger) {
	binaryOnce.Do(func() {
		exe, err := os.Executable()
		if err == nil {
			exe, err = filepath.EvalSymlinks(exe)
		}
		if err != nil {
			log.Debug("cannot check who can change the binary", "err", err)
			return
		}
		checkBinary(log, exe)
	})
}

// checkBinary logs BinaryUnsafeMsg if others can change exe.
func checkBinary(log *slog.Logger, exe string) {
	err := fsx.CheckOwner("binary", exe, ownerUID)
	if u, ok := errors.AsType[*fsx.UnsafeError](err); ok {
		log.Warn(BinaryUnsafeMsg, "err", u)
	} else if err != nil {
		log.Debug("cannot check who can change the binary", "err", err)
	}
}
