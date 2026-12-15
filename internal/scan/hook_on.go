//go:build testhook

package scan

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// The directories of UnreadableHookEnv fail with EIO (integration
// tests of a damaged directory).
func init() {
	v := os.Getenv(UnreadableHookEnv)
	if v == "" {
		return
	}
	dirs := strings.Split(v, ":")
	readDirFault = func(abs string) error {
		if slices.Contains(dirs, filepath.Clean(abs)) {
			return syscall.EIO
		}
		return nil
	}
}
