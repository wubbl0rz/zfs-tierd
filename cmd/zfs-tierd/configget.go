package main

import (
	"fmt"
	"io"
	"log/slog"
	"strings"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/shell"
)

// getArgs splits the arguments of config get: "KEY" names a global
// option, "DATASET KEY" one of a dataset entry. msg is a usage error.
func getArgs(args []string) (dataset string, k config.Key, msg string) {
	switch len(args) {
	case 1:
		if k, ok := config.FindKey(args[0], false); ok {
			return "", k, ""
		}
		if _, ok := config.FindKey(args[0], true); ok {
			return "", k, fmt.Sprintf("%s is a dataset key: give DATASET first", args[0])
		}
	case 2:
		if k, ok := config.FindKey(args[1], true); ok {
			return args[0], k, ""
		}
		if _, ok := config.FindKey(args[1], false); ok {
			return "", k, fmt.Sprintf("%s is a global key: leave out DATASET", args[1])
		}
	default:
		return "", k, fmt.Sprintf("config get takes [DATASET] KEY (got %q)", strings.Join(args, " "))
	}
	key := args[len(args)-1]
	if near := config.NearKeys(key); len(near) > 0 {
		return "", k, fmt.Sprintf("unknown key %q; did you mean %s?", key, strings.Join(near, ", "))
	}
	return "", k, fmt.Sprintf("unknown key %q; global keys: %s; dataset keys: %s", key,
		strings.Join(config.KeyNames(false), ", "), strings.Join(config.KeyNames(true), ", "))
}

// cmdConfigGet prints the value of one option in effect to w, as
// config set shows it, a list one item per line, nothing for an option
// without a value or default. Errors go to the log only.
func cmdConfigGet(log *slog.Logger, w io.Writer, path string, args []string) int {
	dataset, k, msg := getArgs(args)
	if msg != "" {
		// parseCLI refuses these first.
		log.Error(msg)
		return 2
	}
	if dataset != "" {
		n, err := datasetArg(dataset)
		if err != nil {
			log.Error(err.Error(), "dataset", dataset)
			return 1
		}
		dataset = n
	}
	f, ok := openConfigFile(log, path)
	if !ok {
		return 1
	}
	if f.old == nil {
		log.Error("no config yet", "path", f.path, "fix", config.OffFix)
		return 1
	}
	cfg, err := config.Parse(f.old)
	if err != nil {
		log.Error("invalid config", "path", f.path, "err", err, "fix", "zfs-tierd config edit")
		return 1
	}
	values, ok := cfg.Values(dataset, k)
	if !ok {
		log.Error("not in the config", "dataset", dataset, "path", f.path, "fix", "zfs-tierd dataset add "+shell.Quote(dataset))
		return 1
	}
	for _, v := range values {
		if _, err := fmt.Fprintln(w, v); err != nil {
			log.Error("cannot write the value", "err", err)
			return 1
		}
	}
	return 0
}
