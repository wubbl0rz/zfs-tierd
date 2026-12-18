package main

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/shell"
	"zfs-tierd/internal/ui"
)

// setArgs splits the arguments of config set: "KEY VALUE" sets a global
// option, "DATASET KEY VALUE ..." one of a dataset entry. A global key
// first wins. msg is a usage error.
func setArgs(args []string) (dataset string, k config.Key, values []string, msg string) {
	if len(args) >= 1 {
		if k, ok := config.FindKey(args[0], false); ok {
			if len(args) != 2 {
				return "", k, nil, k.Name + " takes one value"
			}
			return "", k, args[1:], ""
		}
	}
	if len(args) >= 2 {
		if k, ok := config.FindKey(args[1], true); ok {
			if k.Kind != config.KindList && len(args) != 3 {
				return "", k, nil, k.Name + " takes one value"
			}
			return args[0], k, args[2:], ""
		}
	}
	// Unknown: name the key the user most likely meant.
	key := args[0]
	if len(args) >= 3 || len(args) == 2 && strings.Contains(args[0], "/") {
		key = args[1]
	}
	if near := config.NearKeys(key); len(near) > 0 {
		return "", k, nil, fmt.Sprintf("unknown key %q; did you mean %s?", key, strings.Join(near, ", "))
	}
	return "", k, nil, fmt.Sprintf("unknown key %q; global keys: %s; dataset keys: %s", key,
		strings.Join(config.KeyNames(false), ", "), strings.Join(config.KeyNames(true), ", "))
}

// cmdConfigSet sets one option in the config text: only its value
// changes (or its line is added), comments and the rest stay. The result
// must pass the daemon's validation, else nothing is written. ZFS is
// never changed.
func cmdConfigSet(log *slog.Logger, out *ui.Out, path string, args []string) int {
	dataset, k, values, msg := setArgs(args)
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
	f, unlock, ok := openConfigForWrite(log, path, "zfs-tierd config set "+quoteArgs(args))
	if !ok {
		return 1
	}
	defer unlock()
	addFix := config.OffFix
	if dataset != "" {
		addFix = "zfs-tierd dataset add " + shell.Quote(dataset)
	}
	if f.old == nil {
		log.Error(noConfigMsg(f.path), "fix", NoConfigFix)
		return 1
	}
	value, err := config.FormatValue(k, values)
	if err != nil {
		log.Error(err.Error() + ": nothing written")
		return 1
	}
	text, err := config.SetValue(f.old, dataset, k, value)
	if errors.Is(err, config.ErrNoDataset) {
		log.Error("not in the config", "dataset", dataset, "path", f.path, "fix", addFix)
		return 1
	}
	if errors.Is(err, config.ErrInPlace) {
		log.Error(err.Error(), "path", f.path, "fix", InvalidConfigFix)
		return 1
	}
	if err != nil {
		log.Error("cannot edit the config: nothing written", "path", f.path, "err", err)
		return 1
	}
	newCfg, err := config.Parse(text)
	if err != nil {
		if _, oldErr := config.Parse(f.old); oldErr != nil {
			log.Error("invalid config: nothing written", "path", f.path, "err", oldErr, "fix", InvalidConfigFix)
			return 1
		}
		log.Error(fmt.Sprintf("%s: invalid value %s, expected %s: nothing written", k.Name, value, k.Form))
		log.Debug("config validation", "err", err)
		return 1
	}
	what := k.Name + " = " + value
	if dataset != "" {
		what += " (" + shell.Quote(dataset) + ")"
	}
	if string(text) == string(f.old) {
		if out != nil {
			out.Printf("%s already: nothing written\n", what)
		} else {
			log.Info("unchanged: nothing written", "key", k.Name, "value", value, "dataset", dataset, "path", f.path)
		}
		return 0
	}
	if rc := writeConfig(log, f, text); rc != 0 {
		return rc
	}
	old, now := oldNew(f.old, newCfg, dataset, k)
	if out != nil {
		name := k.Name
		if dataset != "" {
			name = shell.Quote(dataset) + " " + name
		}
		out.Printf("%s: %s → %s\n", name, old, now)
	} else {
		log.Info("config written", "key", k.Name, "value", value, "old", old, "dataset", dataset, "path", f.path)
	}
	return 0
}

// oldNew are the value of k before (in the config text old) and after
// the change, as config shows them: a key not set before shows its
// default, or "(unset)".
func oldNew(old []byte, newCfg *config.Config, dataset string, k config.Key) (before, after string) {
	after, _ = newCfg.Value(dataset, k)
	before = "(unset)"
	if c, err := config.Parse(old); err == nil {
		if v, ok := c.Value(dataset, k); ok {
			before = v
		}
	}
	return before, after
}

// keyList lists keys for the help, those of a block in braces
// ("batch.{max_bytes,max_seconds}"), wrapped at 80 columns after a
// label; further lines are indented by two.
func keyList(label string, keys []string) string {
	var groups []string
	var block string
	var inner []string
	flush := func() {
		switch {
		case len(inner) == 1:
			groups = append(groups, block+"."+inner[0])
		case len(inner) > 1:
			groups = append(groups, block+".{"+strings.Join(inner, ",")+"}")
		}
		inner = nil
	}
	for _, k := range keys {
		b, rest, ok := strings.Cut(k, ".")
		if !ok {
			flush()
			groups = append(groups, k)
			continue
		}
		if b != block || inner == nil {
			flush()
			block = b
		}
		inner = append(inner, rest)
	}
	flush()
	var s strings.Builder
	line := label
	for i, g := range groups {
		if i < len(groups)-1 {
			g += ","
		}
		if len(line)+1+len(g) > 80 {
			s.WriteString(line + "\n")
			line = " "
		}
		line += " " + g
	}
	s.WriteString(line)
	return s.String()
}

// setKeyWords are the keys of config set for the completions.
func setKeyWords() string {
	return strings.Join(append(config.KeyNames(false), config.KeyNames(true)...), " ")
}
