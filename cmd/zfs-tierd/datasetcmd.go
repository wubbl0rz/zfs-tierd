package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"zfs-tierd/internal/check"
	"zfs-tierd/internal/config"
	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/shell"
	"zfs-tierd/internal/ui"
	"zfs-tierd/internal/zfs"
)

// datasetMountInfo is the mount table that resolves a path argument;
// replaced in tests.
var datasetMountInfo = scan.MountInfo

// cmdDataset shows the configured datasets with their rules, the pool
// findings and the datasets that can be added. It writes nothing and
// never asks. With jsonOut, the overview is one JSON document on it.
func cmdDataset(ctx context.Context, log *slog.Logger, out *ui.Out, c *zfs.Client, path string, jsonOut io.Writer) int {
	f, ok := openConfigFile(log, path)
	if !ok {
		return 1
	}
	var cfg *config.Config
	if f.old != nil {
		var err error
		if cfg, err = config.Parse(f.old); err != nil {
			log.Error("invalid config", "path", f.path, "err", err, "fix", InvalidConfigFix)
			return 1
		}
	}
	sc, code, ok := scanPools(ctx, log, out, c, nil)
	if !ok {
		return code
	}
	if jsonOut != nil {
		return writeDoc(log, jsonOut, datasetDocOf(f.path, cfg, sc, f.configured, time.Now()))
	}
	if out == nil {
		logDatasets(ctx, log, f.path, cfg, sc)
		return 0
	}
	switch {
	case cfg == nil:
		out.Printf("%s\n  %s\n\n", noConfigMsg(f.path), config.OffFix)
	case cfg.Off():
		out.Printf("%s\n  %s\n\n", config.OffMsg, config.OffFix)
	default:
		printDatasets(out, cfg, sc)
	}
	showPoolFindings(out, sc.pool)
	printAddable(out, sc, f.configured)
	if cfg != nil {
		out.Println("")
		out.Println("change: zfs-tierd dataset add|remove DATASET")
	}
	return 0
}

// printDatasets prints the configured datasets with their rules.
func printDatasets(out *ui.Out, cfg *config.Config, sc *poolScan) {
	var rows [][]string
	var fixLines []string
	for _, d := range cfg.Datasets {
		tree, fixes := treeText(sc, d.Name, cfg.Names())
		rows = append(rows, []string{d.Name, ui.YesNo(d.IsEnabled()), d.SSDValue.ZFS(), d.Rules.MinAge.String(),
			sizeText(d.Rules), strings.Join(d.Rules.Pinned, " "), d.Rules.SnapshotShared, d.Rules.CloneShared, tree})
		if len(fixes) > 0 {
			fixLines = append(fixLines, ui.Safe(d.Name)+": "+tree)
			for _, f := range fixes {
				fixLines = append(fixLines, "  "+f)
			}
		}
	}
	out.NewTable(ui.Col{Name: "DATASET"}, ui.Col{Name: "ENABLED"}, ui.Col{Name: "SSD_VALUE"}, ui.Col{Name: "MIN_AGE"},
		ui.Col{Name: "FILE SIZE"}, ui.Col{Name: "PINNED"}, ui.Col{Name: "SNAPSHOT_SHARED"}, ui.Col{Name: "CLONE_SHARED"},
		ui.Col{Name: "TREE"}).Rows(rows)
	if len(fixLines) > 0 {
		out.Println("")
		for _, l := range fixLines {
			out.Println(l)
		}
	}
	out.Println("")
}

// logDatasets is cmdDataset as log records.
func logDatasets(ctx context.Context, log *slog.Logger, path string, cfg *config.Config, sc *poolScan) {
	var configured []string
	if cfg == nil {
		log.Info(noConfigMsg(path), "fix", config.OffFix)
	} else {
		configured = cfg.Names()
		if cfg.Off() {
			log.Info(config.OffMsg, "path", path, "fix", config.OffFix)
		}
		for _, d := range cfg.Datasets {
			r := d.Rules
			attrs := []any{"dataset", d.Name, "enabled", d.IsEnabled(), "ssd_value", d.SSDValue.ZFS(),
				"min_age", r.MinAge.String(), "min_size", r.MinSize.ZFS(), "max_size", r.MaxSize.ZFS(),
				"pinned", strings.Join(r.Pinned, ","), "snapshot_shared", r.SnapshotShared,
				"clone_shared", r.CloneShared}
			if t := sc.find(d.Name); t != nil {
				attrs = append(attrs, "filesystems", len(t.members))
			} else {
				reason, fixes := sc.whyNotAdd(d.Name, configured)
				attrs = append(attrs, "tree", reason)
				for _, f := range fixes {
					attrs = append(attrs, "fix", f)
				}
			}
			log.Info("configured dataset", attrs...)
		}
	}
	(&check.Report{Findings: sc.pool}).Log(ctx, log)
	for _, d := range sc.cands {
		if slices.Contains(configured, d.name) {
			continue
		}
		if d.state == stateReady {
			log.Info("dataset can be added", "dataset", d.name, "filesystems", len(d.members))
			continue
		}
		reason, fixes := d.whyNot()
		attrs := []any{"dataset", d.name, "reason", reason}
		for _, f := range fixes {
			attrs = append(attrs, "fix", f)
		}
		log.Info("dataset not ready for tiering", attrs...)
	}
}

// datasetArgs turns the arguments of dataset add, dataset remove and
// config set into dataset names: a trailing "/" goes, a path ("/…") is
// the dataset mounted there. It logs what it cannot resolve.
func datasetArgs(log *slog.Logger, args []string) ([]string, bool) {
	names := make([]string, 0, len(args))
	ok := true
	for _, a := range args {
		n, err := datasetArg(a)
		if err != nil {
			log.Error(err.Error(), "dataset", a)
			ok = false
			continue
		}
		names = append(names, n)
	}
	return names, ok
}

// datasetArg is datasetArgs for one argument.
func datasetArg(a string) (string, error) {
	if !strings.HasPrefix(a, "/") {
		return strings.TrimRight(a, "/"), nil
	}
	p := filepath.Clean(a)
	point, src, fstype, found, err := scan.MountUnder(datasetMountInfo, p)
	if err != nil {
		return "", fmt.Errorf("cannot read the mount table: %w", err)
	}
	if found && fstype == "zfs" && point == p {
		return src, nil
	}
	if _, err := os.Stat(p); err != nil {
		return "", errors.New("no such file or directory")
	}
	if found && fstype == "zfs" {
		return "", fmt.Errorf("not a dataset mountpoint, inside %s", src)
	}
	return "", fmt.Errorf("not a dataset mountpoint")
}

// scanPools lists the datasets of the pools with a special vdev (only:
// of these pools, see scanCandidates), with a progress line on a
// terminal.
func scanPools(ctx context.Context, log *slog.Logger, out *ui.Out, c *zfs.Client, only map[string]bool) (*poolScan, int, bool) {
	showProgress(out, "checking pools and datasets ...")
	sc, err := scanCandidates(ctx, log, c, check.SystemEnv(), only)
	showProgress(out, "")
	if err != nil && ctx.Err() != nil {
		return nil, aborted(log, out), false
	}
	if err != nil {
		log.Error("cannot list datasets", "err", err)
		return nil, 1, false
	}
	return sc, 0, true
}

// sizeText combines min_size and max_size: "any", "≥ 1M", "≤ 4G", "1M–4G".
func sizeText(r config.Rules) string {
	switch {
	case r.MinSize == 0 && r.MaxSize == 0:
		return "any"
	case r.MaxSize == 0:
		return "≥ " + r.MinSize.ZFS()
	case r.MinSize == 0:
		return "≤ " + r.MaxSize.ZFS()
	}
	return r.MinSize.ZFS() + "–" + r.MaxSize.ZFS()
}

// treeText is the TREE column: the filesystems of a configured dataset,
// or why it is no tree root (as dataset add says it), with the fix
// commands; configured are the names in the config.
func treeText(sc *poolScan, name string, configured []string) (string, []string) {
	if d := sc.find(name); d != nil {
		return ui.Plural(len(d.members), "filesystem"), nil
	}
	return sc.whyNotAdd(name, configured)
}

// addNote is the note of a candidate in the CAN BE ADDED list.
func addNote(d *candidate) string {
	switch {
	case d.state == stateSettable:
		return "ready, sets special_small_blocks"
	case !strings.Contains(d.name, "/"):
		return "ready, the whole pool"
	case len(d.members) > 1:
		return "ready, " + ui.Plural(len(d.members), "filesystem")
	}
	return "ready"
}

// printAddable lists the candidates that are not configured: ready and
// settable ones first, then the others with reason and fix.
func printAddable(out *ui.Out, sc *poolScan, configured []string) {
	var ok, other []*candidate
	for _, d := range sc.cands {
		switch {
		case slices.Contains(configured, d.name):
		case d.state == stateHidden:
			other = append(other, d)
		default:
			ok = append(ok, d)
		}
	}
	if len(ok)+len(other) == 0 {
		out.Println("CAN BE ADDED: none")
		return
	}
	w := 0
	for _, d := range append(slices.Clone(ok), other...) {
		w = max(w, len(ui.Safe(d.name)))
	}
	out.Println("CAN BE ADDED")
	for _, d := range ok {
		out.Printf("  %-*s  %s\n", w, ui.Safe(d.name), addNote(d))
	}
	shown := map[string]bool{} // a fix shared by datasets once
	for _, d := range other {
		name := ui.Safe(d.name)
		for _, f := range d.findings {
			reason := f.Short
			if reason == "" {
				reason = f.Text()
			}
			out.Printf("  %-*s  %s\n", w, name, reason)
			name = ""
			for _, fix := range f.Fix {
				if !shown[fix] {
					out.Printf("  %-*s  %s\n", w, "", fix)
				}
				shown[fix] = true
			}
		}
	}
}

// showPoolFindings prints the pool warnings (and errors) of check.
func showPoolFindings(out *ui.Out, fs []check.Finding) {
	for _, f := range fs {
		reason := f.Short
		if reason == "" {
			reason = f.Text()
		}
		out.Printf("%s: %s\n", f.Scope, reason)
		for _, fix := range f.Fix {
			out.Printf("  %s\n", fix)
		}
	}
	if len(fs) > 0 {
		out.Println("")
	}
}

// cmdDatasetAdd adds ready datasets to the config, or writes a new one
// from the template with them. A dataset that only lacks
// special_small_blocks is set up after a confirmation (--yes: without
// one); any other dataset that is not ready refuses the whole call.
func cmdDatasetAdd(ctx context.Context, log *slog.Logger, out *ui.Out, c *zfs.Client, path string, yes bool, args []string) int {
	again := "zfs-tierd dataset add "
	if yes {
		again += "--yes "
	}
	f, unlock, ok := openConfigForWrite(log, path, again+quoteArgs(args))
	if !ok {
		return 1
	}
	defer unlock()
	names, argsOK := datasetArgs(log, args)
	sc, code, ok := scanPools(ctx, log, out, c, poolsOf(names...))
	if !ok {
		return code
	}
	var add []string
	var toSet []*candidate
	refused := 0
	if !argsOK {
		refused++
	}
	for _, n := range names {
		if slices.Contains(add, n) {
			continue
		}
		if slices.Contains(f.configured, n) {
			if out != nil {
				out.Printf("%s: already configured\n", shell.Quote(n))
			} else {
				log.Info("already configured", "dataset", n)
			}
			continue
		}
		d := sc.find(n)
		if d != nil && d.state != stateHidden {
			if inner := configuredIn(d, f.configured); len(inner) > 0 {
				refused++
				verb := "is"
				if len(inner) > 1 {
					verb = "are"
				}
				attrs := []any{"dataset", n}
				for _, fix := range treeFixes(d, f.configured) {
					attrs = append(attrs, "fix", fix)
				}
				log.Error(joinNames(inner)+" "+verb+" in its tree", attrs...)
				continue
			}
			add = append(add, n)
			if d.state == stateSettable {
				toSet = append(toSet, d)
			}
			continue
		}
		refused++
		reason, fixes := sc.whyNotAdd(n, f.configured)
		attrs := []any{"dataset", n}
		for _, f := range fixes {
			attrs = append(attrs, "fix", f)
		}
		log.Error(reason, attrs...)
	}
	if refused > 0 {
		log.Error("nothing written", "path", f.path)
		return 1
	}
	if len(add) == 0 {
		if out != nil {
			out.Println("nothing to add: nothing written")
		}
		return 0
	}
	if len(toSet) > 0 && !yes && !stdinTerminal() {
		// The question needs a terminal; --yes answers it.
		log.Error(fmt.Sprintf("%s %s %s=%s, no terminal to ask", joinNames(candNames(toSet)), needVerb(len(toSet)),
			zfs.PropSpecialSmallBlocks, addSSB.ZFS()), "fix", "zfs-tierd dataset add --yes "+quoteArgs(args))
		return 2
	}

	// The new text first: an invalid config must not leave ZFS changed.
	entries := func() []config.TemplateDataset {
		es := make([]config.TemplateDataset, len(add))
		for i, n := range add {
			d := sc.find(n)
			es[i] = config.TemplateDataset{Name: n, SSDValue: d.ssdValue, Members: d.members}
			if d.state == stateSettable {
				es[i].SSDValue = addSSB
			}
		}
		return es
	}()
	var text []byte
	if f.old == nil {
		text = []byte(config.TemplateTrees(entries))
	} else {
		var err error
		if text, err = config.EditDatasets(f.old, nil, entries); err != nil {
			log.Error("cannot edit the datasets of the config: nothing written", "path", f.path, "err", err)
			return 1
		}
	}
	if _, err := config.Parse(text); err != nil {
		log.Error("the new config would be invalid: nothing written", "path", f.path, "err", err)
		return 1
	}

	if len(toSet) > 0 {
		ok, err := confirmSSB(ctx, log, out, c, toSet, len(add), yes)
		if err != nil && ctx.Err() != nil {
			return aborted(log, out)
		}
		if err != nil {
			log.Error("cannot read the zvols of the datasets to set up: nothing changed", "err", err)
			return 1
		}
		if !ok {
			return aborted(log, out)
		}
		for _, d := range toSet {
			v := addSSB.ZFS()
			if err := c.SetProp(ctx, d.name, zfs.PropSpecialSmallBlocks, v); err != nil {
				log.Error("cannot set special_small_blocks: config not written", "dataset", d.name, "err", err)
				return 1
			}
			log.Info("changed zfs property", "dataset", d.name, "property", zfs.PropSpecialSmallBlocks, "value", v)
			if out != nil {
				out.Printf("set %s=%s on %s\n", zfs.PropSpecialSmallBlocks, v, shell.Quote(d.name))
			}
		}
	}
	if rc := writeConfig(log, f, text); rc != 0 {
		return rc
	}
	n := len(f.configured) + len(add)
	if out != nil {
		verb := "added " + joinNames(add) + " to"
		if f.old == nil {
			verb = "wrote"
		}
		out.Printf("%s %s (%s)\n", verb, f.path, ui.Plural(n, "dataset"))
	} else {
		log.Info("config written", "path", f.path, "added", strings.Join(add, ","), "datasets", n)
	}
	nextSteps(log, out)
	return 0
}

func candNames(ds []*candidate) []string {
	ns := make([]string, len(ds))
	for i, d := range ds {
		ns[i] = d.name
	}
	return ns
}

func needVerb(n int) string {
	if n == 1 {
		return "needs"
	}
	return "need"
}

// cmdDatasetRemove removes datasets from the config, with the comment
// lines above their entries. It never changes ZFS and never asks.
func cmdDatasetRemove(ctx context.Context, log *slog.Logger, out *ui.Out, c *zfs.Client, path string, args []string) int {
	f, unlock, ok := openConfigForWrite(log, path, "zfs-tierd dataset remove "+quoteArgs(args))
	if !ok {
		return 1
	}
	defer unlock()
	if f.old == nil {
		log.Error(noConfigMsg(f.path), "fix", NoConfigFix)
		return 1
	}
	names, argsOK := datasetArgs(log, args)
	var remove []string
	unknown := 0
	if !argsOK {
		unknown++
	}
	for _, n := range names {
		switch {
		case slices.Contains(remove, n):
		case slices.Contains(f.configured, n):
			remove = append(remove, n)
		default:
			unknown++
			log.Error("not in the config", "dataset", n, "path", f.path)
		}
	}
	if unknown > 0 {
		log.Error("nothing written", "path", f.path)
		return 1
	}
	text, err := config.EditDatasets(f.old, remove, nil)
	if err != nil {
		log.Error("cannot edit the datasets of the config: nothing written", "path", f.path, "err", err)
		return 1
	}
	if _, err := config.Parse(text); err != nil {
		log.Error("the new config would be invalid: nothing written", "path", f.path, "err", err)
		return 1
	}
	if rc := writeConfig(log, f, text); rc != 0 {
		return rc
	}
	n := len(f.configured) - len(remove)
	if out != nil {
		out.Printf("removed %s from %s (%s)\n", joinNames(remove), f.path, ui.Plural(n, "dataset"))
	} else {
		log.Info("config written", "path", f.path, "removed", strings.Join(remove, ","), "datasets", n)
	}
	// ZFS stays as it is: name the command that undoes the SSD setting.
	for _, r := range remove {
		// A window left open by a crash keeps special_small_blocks at 0;
		// without the dataset in the config only --all closes it. One of
		// a run in progress is closed by that run.
		if _, src, err := c.GetProp(ctx, r, zfs.PropWindow); err == nil && src == "local" {
			if _, busy := runActive(log, writerLock); busy {
				fix := "zfs inherit " + zfs.PropSpecialSmallBlocks + " " + shell.Quote(r) + "   # after the run"
				if out != nil {
					out.Printf("%s: %s\n  %s\n", shell.Quote(r), check.RunningWindowMsg, fix)
				} else {
					log.Info(check.RunningWindowMsg, "dataset", r, "fix", fix)
				}
				continue
			}
			if out != nil {
				out.Printf("warning: %s still has an open window\n  %s\n", shell.Quote(r), zfs.AllFix)
			} else {
				log.Warn("removed dataset still has an open window", "dataset", r, "fix", zfs.AllFix)
			}
			continue
		}
		v, src, err := c.GetProp(ctx, r, zfs.PropSpecialSmallBlocks)
		if n, _ := strconv.ParseUint(v, 10, 64); err != nil || n == 0 || (src != "local" && src != "received") {
			continue
		}
		fix := "zfs inherit " + zfs.PropSpecialSmallBlocks + " " + shell.Quote(r)
		if out != nil {
			out.Printf("%s still writes to the SSD\n  %s\n", shell.Quote(r), fix)
		} else {
			log.Info("still writes to the SSD", "dataset", r, "fix", fix)
		}
	}
	nextSteps(log, out)
	return 0
}

// confirmSSB shows what setting up toSet does (the zfs set commands,
// the filesystems that join a tree, zvols that would land on the SSD)
// and asks, unless yes, before adds datasets are added. Only "y" or
// "yes" is yes. Without out the plan is logged and the question goes to
// stderr.
func confirmSSB(ctx context.Context, log *slog.Logger, out *ui.Out, c *zfs.Client, toSet []*candidate, adds int, yes bool) (bool, error) {
	v := addSSB.ZFS()
	p := func(format string, a ...any) {
		if out != nil {
			out.Printf(format, a...)
		}
	}
	p("dataset add will run:\n")
	for _, d := range toSet {
		cmd := fmt.Sprintf("zfs set %s=%s %s", zfs.PropSpecialSmallBlocks, v, shell.Quote(d.name))
		if d.ssb != "-" && d.ssb != ui.Prop(0) {
			cmd += "   # now " + d.ssb
		}
		p("  %s\n", cmd)
		if out == nil {
			log.Info("will run", "command", cmd)
		}
	}
	for _, d := range toSet {
		if joined := d.members[1:]; len(joined) > 0 && !d.root {
			p("%s: %s %s its tree:\n", shell.Quote(d.name), ui.Plural(len(joined), "child filesystem"), joinVerb(len(joined)))
			for _, m := range joined {
				p("    %s\n", shell.Quote(m))
			}
			if out == nil {
				log.Info("child filesystems join the tree", "dataset", d.name, "filesystems", strings.Join(joined, ","))
			}
		}
		t, err := c.DatasetTree(ctx, d.name)
		if err != nil {
			return false, err
		}
		if len(t.Volumes) == 0 {
			continue
		}
		warn := "warning:"
		if out != nil {
			warn = out.Red(warn)
		}
		p("%s %s below %s would stay on the SSD:\n", warn, ui.Plural(len(t.Volumes), "zvol"), shell.Quote(d.name))
		for _, z := range t.Volumes {
			fix := fmt.Sprintf("zfs set %s=0 %s", zfs.PropSpecialSmallBlocks, shell.Quote(z.Name))
			p("    %s\n", fix)
			if out == nil {
				log.Warn("zvol would stay on the SSD",
					"dataset", d.name, "zvol", z.Name, "fix", fix)
			}
		}
	}
	if yes {
		return true, nil
	}
	q := fmt.Sprintf("Set %s and add %s? [y/N] ", zfs.PropSpecialSmallBlocks, ui.Plural(adds, "dataset"))
	if out != nil {
		out.Printf("%s", q)
	} else {
		fmt.Fprint(os.Stderr, q)
	}
	ans, err := readLine(ctx, confirmInput)
	if err != nil && ctx.Err() != nil {
		if out != nil {
			out.Println("")
		}
		return false, err
	}
	ans = strings.ToLower(strings.TrimSpace(ans))
	return ans == "y" || ans == "yes", nil
}

func joinVerb(n int) string {
	if n == 1 {
		return "joins"
	}
	return "join"
}

// joinNames lists dataset names for the terminal, quoted where needed.
func joinNames(ns []string) string {
	q := make([]string, len(ns))
	for i, n := range ns {
		q[i] = shell.Quote(n)
	}
	return strings.Join(q, ", ")
}
