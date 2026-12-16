package main

import (
	"os"
	"path/filepath"

	"zfs-tierd/internal/config"
)

// Build-time defaults for packages, set with
//
//	go build -ldflags "-X main.defaultConfig=/etc/zfs-tierd/config.yaml -X main.defaultStateDir=/var/lib/zfs-tierd"
//
// Empty (a plain build): config.yaml and the state files live next to the
// binary, so a standalone installation in one directory is self-contained.
var (
	defaultConfig   string
	defaultStateDir string
)

// Set by release builds (tools/release/package.sh): the version, and "deb" when
// the package manager owns the binary (a self-update must refuse then).
var (
	version     = "dev"
	installedBy string
)

// binaryDir is the directory of the running binary (symlinks resolved).
func binaryDir() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return "", err
	}
	return filepath.Dir(exe), nil
}

// configPath returns path (--config), else the build-time default, else
// config.yaml next to the binary.
func configPath(path string) (string, error) {
	if path != "" {
		return path, nil
	}
	if defaultConfig != "" {
		return defaultConfig, nil
	}
	dir, err := binaryDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, config.FileName), nil
}

// stateDirPath returns dir (--state-dir), else the build-time default,
// else the directory of the binary. It never follows --config: the state
// belongs to the installation, not to a config file.
func stateDirPath(dir string) (string, error) {
	if dir != "" {
		return dir, nil
	}
	if defaultStateDir != "" {
		return defaultStateDir, nil
	}
	return binaryDir()
}

// defaultConfigText and defaultStateDirText describe the defaults in the
// help texts.
func defaultConfigText() string {
	if defaultConfig != "" {
		return defaultConfig
	}
	return "config.yaml next to the binary"
}

func defaultStateDirText() string {
	if defaultStateDir != "" {
		return defaultStateDir
	}
	return "next to the binary"
}
