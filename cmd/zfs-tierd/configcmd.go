package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"zfs-tierd/internal/check"
	"zfs-tierd/internal/config"
	"zfs-tierd/internal/fsx"
	"zfs-tierd/internal/hooks"
	"zfs-tierd/internal/logx"
	"zfs-tierd/internal/shell"
	"zfs-tierd/internal/ui"
	"zfs-tierd/internal/zfs"
)

// Replaced in tests.
var (
	isTerminal = logx.IsTerminal
	// confirmInput is where the answers to "[y/N]" questions come from.
	confirmInput io.Reader = os.Stdin
)

// configFile is the config file the config commands work on.
type configFile struct {
	path string
	old  []byte // nil: there is none yet
	// configured are the names in its datasets list.
	configured []string
}

// openConfigFile locates and reads the config (missing is fine). It
// logs the error itself.
func openConfigFile(log *slog.Logger, path string) (*configFile, bool) {
	p, err := configPath(path)
	if err != nil {
		log.Error("cannot locate default config path", "err", err)
		return nil, false
	}
	warnBinary(log)
	if err := checkConfig(p); err != nil {
		log.Error("refusing the config", errAttrs(err)...)
		return nil, false
	}
	f := &configFile{path: p}
	f.old, err = os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return f, true
	}
	if err != nil {
		log.Error("cannot read config", "path", p, "err", err)
		return nil, false
	}
	if f.configured, err = config.DatasetNames(f.old); err != nil {
		log.Error("cannot read the datasets of the config", "path", p, "err", err)
		return nil, false
	}
	return f, true
}

// scan lists the datasets of the pools with a special vdev, with a
// progress line on a terminal.
func scanPools(ctx context.Context, log *slog.Logger, out *ui.Out, c *zfs.Client) (*poolScan, int, bool) {
	showProgress(out, "checking pools and datasets ...")
	sc, err := scanCandidates(ctx, log, c, check.SystemEnv())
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

func aborted(log *slog.Logger, out *ui.Out) int {
	if out != nil {
		out.Println("aborted")
	}
	log.Info("aborted")
	return 1
}

// cmdConfig shows the config with its effective values, the pool
// findings and the datasets that can be added. It writes nothing and
// never asks.
func cmdConfig(ctx context.Context, log *slog.Logger, out *ui.Out, c *zfs.Client, path string) int {
	f, ok := openConfigFile(log, path)
	if !ok {
		return 1
	}
	var cfg *config.Config
	if f.old != nil {
		var err error
		if cfg, err = config.Parse(f.old); err != nil {
			log.Error("invalid config", "path", f.path, "err", err)
			return 1
		}
	}
	sc, code, ok := scanPools(ctx, log, out, c)
	if !ok {
		return code
	}
	if out == nil {
		logOverview(ctx, log, f.path, cfg, sc)
		return 0
	}
	if cfg == nil {
		out.Printf("no config yet (%s)\n\n", f.path)
	} else {
		printConfig(out, f.path, cfg, sc)
	}
	showPoolFindings(out, sc.pool)
	printAddable(out, sc, f.configured)
	if cfg == nil {
		out.Println("add one with: zfs-tierd config add DATASET")
	} else {
		out.Println("change: zfs-tierd config add|remove DATASET")
	}
	return 0
}

// Human forms of the global options, the same for both output modes.

func batchText(b config.Batch) string {
	return fmt.Sprintf("%s / %ds, open %s", spacedSize(b.MaxBytes), b.MaxSeconds,
		strconv.FormatFloat(b.OpenRatio()*100, 'f', -1, 64)+"%")
}

func emergencyText(e config.Emergency) string {
	if !e.IsEnabled() {
		return "off"
	}
	return fmt.Sprintf("on: %s → %s, min_age %s, cooldown %s", e.StartAt, e.StopAt, *e.MinAge, *e.Cooldown)
}

func rewriteText(r config.Rewrite) string {
	return "physical " + r.Physical + ", skip_cloned " + r.SkipCloned
}

// hookList are the hooks of cfg that are set: name and path.
func hookList(cfg *config.Config) [][2]string {
	var hs [][2]string
	for _, h := range [][2]string{{hooks.Before, cfg.Hooks.Before}, {hooks.After, cfg.Hooks.After}} {
		if h[1] != "" {
			hs = append(hs, h)
		}
	}
	return hs
}

// spacedSize is "512 MiB".
func spacedSize(s config.Size) string {
	t := s.String()
	i := strings.IndexFunc(t, func(r rune) bool { return r < '0' || r > '9' })
	if i <= 0 {
		return t
	}
	return t[:i] + " " + t[i:]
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
// or why it is not a tree root.
func treeText(sc *poolScan, name string) string {
	if d := sc.find(name); d != nil {
		return ui.Plural(len(d.members), "filesystem")
	}
	return sc.notRoot(name)
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// printConfig prints the path, the global options and the datasets.
func printConfig(out *ui.Out, path string, cfg *config.Config, sc *poolScan) {
	out.Printf("config: %s\n", path)
	for _, kv := range [][2]string{
		{"schedule", cfg.Schedule.String()},
		{"batch", batchText(cfg.Batch)},
		{"emergency", emergencyText(cfg.Emergency)},
		{"rewrite_flags", rewriteText(cfg.RewriteFlags)},
	} {
		out.Printf("  %-13s  %s\n", kv[0], kv[1])
	}
	for _, h := range hookList(cfg) {
		out.Printf("  %-13s  %s, timeout %s\n", "hooks."+h[0], h[1], *cfg.Hooks.Timeout)
	}
	out.Println("")
	if cfg.Off() {
		out.Println("no datasets: tiering is off")
		out.Println("")
		return
	}
	var rows [][]string
	for _, d := range cfg.Datasets {
		rows = append(rows, []string{d.Name, yesNo(d.IsEnabled()), d.SSDValue.ZFS(), d.Rules.MinAge.String(),
			sizeText(d.Rules), strings.Join(d.Rules.Pinned, " "), d.Rules.SnapshotShared, treeText(sc, d.Name)})
	}
	out.NewTable(ui.Col{Name: "DATASET"}, ui.Col{Name: "ENABLED"}, ui.Col{Name: "SSD_VALUE"}, ui.Col{Name: "MIN_AGE"},
		ui.Col{Name: "SIZE"}, ui.Col{Name: "PINNED"}, ui.Col{Name: "SNAPSHOTS"}, ui.Col{Name: "TREE"}).Rows(rows)
	out.Println("")
}

// addNote is the note of a candidate in the CAN BE ADDED list.
func addNote(d *candidate) string {
	switch {
	case d.state == stateSettable:
		return d.reason() + " (config add asks to set it)"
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
		out.Println("")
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
	out.Println("")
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

// logOverview is cmdConfig as log records.
func logOverview(ctx context.Context, log *slog.Logger, path string, cfg *config.Config, sc *poolScan) {
	if cfg == nil {
		log.Info("no config yet", "path", path, "fix", "zfs-tierd config add DATASET")
	} else {
		b, e := cfg.Batch, cfg.Emergency
		log.Info("config", "path", path, "schedule", cfg.Schedule.String(),
			"batch_max_bytes", uint64(b.MaxBytes), "batch_max_seconds", b.MaxSeconds, "batch_max_open_ratio", b.OpenRatio(),
			"emergency_enabled", e.IsEnabled(), "emergency_start_at", e.StartAt.String(), "emergency_stop_at", e.StopAt.String(),
			"emergency_min_age", e.MinAge.String(), "emergency_cooldown", e.Cooldown.String(),
			"rewrite_physical", cfg.RewriteFlags.Physical, "rewrite_skip_cloned", cfg.RewriteFlags.SkipCloned,
			"datasets", len(cfg.Datasets))
		for _, d := range cfg.Datasets {
			r := d.Rules
			attrs := []any{"dataset", d.Name, "enabled", d.IsEnabled(), "ssd_value", d.SSDValue.ZFS(),
				"min_age", r.MinAge.String(), "min_size", r.MinSize.ZFS(), "max_size", r.MaxSize.ZFS(),
				"pinned", strings.Join(r.Pinned, ","), "snapshot_shared", r.SnapshotShared}
			if t := sc.find(d.Name); t != nil {
				attrs = append(attrs, "filesystems", len(t.members))
			} else {
				attrs = append(attrs, "tree", sc.notRoot(d.Name))
			}
			log.Info("configured dataset", attrs...)
		}
		for _, h := range hookList(cfg) {
			log.Info("configured hook", "hook", h[0], "path", h[1], "timeout", cfg.Hooks.Timeout.String())
		}
	}
	(&check.Report{Findings: sc.pool}).Log(ctx, log)
	var configured []string
	if cfg != nil {
		configured = cfg.Names()
	}
	for _, d := range sc.cands {
		if slices.Contains(configured, d.name) {
			continue
		}
		if d.state == stateReady {
			log.Info("dataset can be added", "dataset", d.name, "filesystems", len(d.members))
			continue
		}
		reason, fixes := sc.whyNot(d.name)
		attrs := []any{"dataset", d.name, "reason", reason}
		for _, f := range fixes {
			attrs = append(attrs, "fix", f)
		}
		log.Info("dataset not ready for tiering", attrs...)
	}
}

// cmdConfigAdd adds ready datasets to the config, or writes a new one
// from the template with them. A dataset that only lacks
// special_small_blocks is set up after a confirmation (--yes: without
// one); any other dataset that is not ready refuses the whole call.
func cmdConfigAdd(ctx context.Context, log *slog.Logger, out *ui.Out, c *zfs.Client, path string, yes bool, args []string) int {
	f, ok := openConfigFile(log, path)
	if !ok {
		return 1
	}
	sc, code, ok := scanPools(ctx, log, out, c)
	if !ok {
		return code
	}
	var add []string
	var toSet []*candidate
	refused := 0
	for _, n := range args {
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
			add = append(add, n)
			if d.state == stateSettable {
				toSet = append(toSet, d)
			}
			continue
		}
		refused++
		reason, fixes := sc.whyNot(n)
		attrs := []any{"dataset", n, "reason", reason}
		for _, f := range fixes {
			attrs = append(attrs, "fix", f)
		}
		log.Error("not ready for tiering, not added", attrs...)
	}
	if refused > 0 {
		log.Error("nothing written", "path", f.path)
		return 1
	}
	if len(add) == 0 {
		if out != nil {
			out.Printf("nothing to add, %s left unchanged\n", f.path)
		}
		return 0
	}
	if len(toSet) > 0 && !yes && !stdinTerminal() {
		// The question needs a terminal; --yes answers it.
		log.Error(fmt.Sprintf("%s %s %s=%s; confirm with --yes", joinNames(candNames(toSet)), needVerb(len(toSet)),
			zfs.PropSpecialSmallBlocks, addSSB.ZFS()))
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
			log.Error("cannot edit the datasets of the config; nothing written", "path", f.path, "err", err)
			return 1
		}
	}
	if _, err := config.Parse(text); err != nil {
		log.Error("the new config would be invalid; nothing written", "path", f.path, "err", err)
		return 1
	}

	if len(toSet) > 0 {
		ok, err := confirmSSB(ctx, log, out, c, toSet, yes)
		if err != nil && ctx.Err() != nil {
			return aborted(log, out)
		}
		if err != nil {
			log.Error("cannot read the zvols of the datasets to set up; nothing changed", "err", err)
			return 1
		}
		if !ok {
			return aborted(log, out)
		}
		for _, d := range toSet {
			v := addSSB.ZFS()
			if err := c.SetProp(ctx, d.name, zfs.PropSpecialSmallBlocks, v); err != nil {
				log.Error("cannot set special_small_blocks; config not written", "dataset", d.name, "err", err)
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

// cmdConfigRemove removes datasets from the config, with the comment
// lines above their entries. It never changes ZFS and never asks.
func cmdConfigRemove(ctx context.Context, log *slog.Logger, out *ui.Out, c *zfs.Client, path string, args []string) int {
	f, ok := openConfigFile(log, path)
	if !ok {
		return 1
	}
	if f.old == nil {
		log.Error("no config yet, nothing to remove", "path", f.path)
		return 1
	}
	var remove []string
	unknown := 0
	for _, n := range args {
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
		log.Error("cannot edit the datasets of the config; nothing written", "path", f.path, "err", err)
		return 1
	}
	if _, err := config.Parse(text); err != nil {
		log.Error("the new config would be invalid; nothing written", "path", f.path, "err", err)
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
		v, src, err := c.GetProp(ctx, r, zfs.PropSpecialSmallBlocks)
		if n, _ := strconv.ParseUint(v, 10, 64); err != nil || n == 0 || (src != "local" && src != "received") {
			continue
		}
		fix := "zfs inherit " + zfs.PropSpecialSmallBlocks + " " + shell.Quote(r)
		if out != nil {
			out.Printf("%s still writes to the SSD; undo: %s\n", shell.Quote(r), fix)
		} else {
			log.Info("still writes to the SSD", "dataset", r, "fix", fix)
		}
	}
	nextSteps(log, out)
	return 0
}

// writeConfig validates text as a config and writes it atomically,
// keeping the mode and owner of an existing file.
func writeConfig(log *slog.Logger, f *configFile, text []byte) int {
	perm := os.FileMode(0o644)
	var owner *syscall.Stat_t
	if fi, err := os.Stat(f.path); err == nil {
		perm = fi.Mode().Perm()
		owner, _ = fi.Sys().(*syscall.Stat_t)
	}
	if err := fsx.WriteAtomic(f.path, text, perm); err != nil {
		log.Error("cannot write config", "path", f.path, "err", err)
		return 1
	}
	if owner != nil {
		if err := keepOwner(f.path, owner); err != nil {
			log.Warn("cannot keep the owner of the config", "path", f.path, "err", err)
		}
	}
	return 0
}

// keepOwner gives path the owner of old if the new file has another.
func keepOwner(path string, old *syscall.Stat_t) error {
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Uid == old.Uid && st.Gid == old.Gid {
		return nil
	}
	return os.Chown(path, int(old.Uid), int(old.Gid))
}

// nextSteps names what to run next. The config commands never reload
// the daemon: the change should pass check and a dry run first, and
// --config may name another file than the daemon's.
func nextSteps(log *slog.Logger, out *ui.Out) {
	const next = "next: zfs-tierd check, zfs-tierd run-once --dry-run, then " + reloadCmd
	if out != nil {
		out.Println(next)
	} else {
		log.Info(next)
	}
}

// reloadCmd makes a running daemon read the config again.
const reloadCmd = "systemctl reload zfs-tierd"

// confirmSSB shows what setting up toSet does (the zfs set commands,
// the filesystems that join a tree, zvols that would land on the SSD)
// and asks, unless yes. Only "y" or "yes" is yes. Without out the plan
// is logged and the question goes to stderr.
func confirmSSB(ctx context.Context, log *slog.Logger, out *ui.Out, c *zfs.Client, toSet []*candidate, yes bool) (bool, error) {
	v := addSSB.ZFS()
	p := func(format string, a ...any) {
		if out != nil {
			out.Printf(format, a...)
		}
	}
	p("config add will run:\n")
	for _, d := range toSet {
		cmd := fmt.Sprintf("zfs set %s=%s %s", zfs.PropSpecialSmallBlocks, v, shell.Quote(d.name))
		if d.ssb != "-" && d.ssb != "0" {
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
		p("%s %s below %s would inherit %s=%s and stay on the SSD. To exclude them first:\n",
			warn, ui.Plural(len(t.Volumes), "zvol"), shell.Quote(d.name), zfs.PropSpecialSmallBlocks, v)
		for _, z := range t.Volumes {
			fix := fmt.Sprintf("zfs set %s=0 %s", zfs.PropSpecialSmallBlocks, shell.Quote(z.Name))
			p("    %s\n", fix)
			if out == nil {
				log.Warn("zvol would inherit special_small_blocks and stay on the SSD",
					"dataset", d.name, "zvol", z.Name, "fix", fix)
			}
		}
	}
	if yes {
		return true, nil
	}
	if out != nil {
		out.Printf("Continue? [y/N] ")
	} else {
		fmt.Fprint(os.Stderr, "Continue? [y/N] ")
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

// readLine reads one line from r; it returns when ctx ends (the reader
// is left behind, the process exits right after).
func readLine(ctx context.Context, r io.Reader) (string, error) {
	type result struct {
		s   string
		err error
	}
	ch := make(chan result, 1)
	go func() {
		s, err := bufio.NewReader(r).ReadString('\n')
		ch <- result{s, err}
	}()
	select {
	case res := <-ch:
		if errors.Is(res.err, io.EOF) {
			res.err = nil
		}
		return res.s, res.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// joinNames lists dataset names for the terminal, quoted where needed.
func joinNames(ns []string) string {
	q := make([]string, len(ns))
	for i, n := range ns {
		q[i] = shell.Quote(n)
	}
	return strings.Join(q, ", ")
}
