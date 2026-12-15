package main

import (
	"log/slog"

	"zfs-tierd/internal/check"
	"zfs-tierd/internal/config"
	"zfs-tierd/internal/fsx"
	"zfs-tierd/internal/hooks"
)

// hookRunner runs the hooks; tests replace Environ.
var hookRunner = func(log *slog.Logger) hooks.Runner {
	return hooks.Runner{Log: log, Safe: checkHook}
}

// checkHook refuses a hook script that somebody other than root can
// change, like the config (checkConfig).
func checkHook(path string) error {
	return allowUnsafe(fsx.CheckOwner("script", path, ownerUID))
}

// hookFindings are check's findings about the hooks of cfg: the
// warnings the runs log when a hook is skipped.
func hookFindings(cfg *config.Config) []check.Finding {
	var fs []check.Finding
	r := hookRunner(nil)
	for _, h := range []struct{ name, path string }{{hooks.Before, cfg.Hooks.Before}, {hooks.After, cfg.Hooks.After}} {
		if h.path == "" {
			continue
		}
		err := r.Validate(h.path)
		if err == nil {
			continue
		}
		f := check.Finding{Level: slog.LevelWarn, Msg: h.name + " " + hooks.SkippedMsg, Attrs: []any{"path", h.path, "err", err}}
		if fix := hooks.Fix(err); fix != "" {
			f.Fix = []string{fix}
		}
		fs = append(fs, f)
	}
	return fs
}
