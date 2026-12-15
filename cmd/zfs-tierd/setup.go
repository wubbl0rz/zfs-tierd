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

	"zfs-tierd/internal/check"
	"zfs-tierd/internal/config"
	"zfs-tierd/internal/fsx"
	"zfs-tierd/internal/logx"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/shell"
	"zfs-tierd/internal/ui"
	"zfs-tierd/internal/zfs"
)

// Replaced in tests.
var (
	isTerminal = logx.IsTerminal
	// runPicker shows the picker on the terminal.
	runPicker = func(ctx context.Context, p *ui.Picker, color bool) error {
		return ui.RunPicker(ctx, os.Stdin, os.Stdout, p, color)
	}
	// confirmInput is where the answer to "Continue? [y/N]" comes from.
	confirmInput io.Reader = os.Stdin
)

// setupSSB is the special_small_blocks setup sets on a dataset that is
// not ready: 16M, the maximum, covers every recordsize.
const setupSSB config.Size = config.DefaultSSDValue

// cmdSetup creates or edits config.yaml. Datasets come from the
// arguments (added, ready ones only) or from a checklist of the tree
// roots in pools with a special vdev. A new config is the template; an
// existing one keeps everything but the datasets list. Only a confirmed
// checklist selection of datasets that are not ready changes ZFS
// (special_small_blocks=16M); without a terminal setup never does.
// SetupNoTerminalMsg is the error of setup without a terminal, datasets
// or --yes.
const SetupNoTerminalMsg = "setup needs a terminal for its checklist: pass --yes to take every ready dataset, or name the datasets: zfs-tierd setup DATASET ..."

func cmdSetup(ctx context.Context, log *slog.Logger, out *ui.Out, c *zfs.Client, path string, yes bool, args []string) int {
	p, err := configPath(path)
	if err != nil {
		log.Error("cannot locate default config path", "err", err)
		return 1
	}
	warnBinary(log)
	if err := checkConfig(p); err != nil {
		log.Error("refusing to write the config", errAttrs(err)...)
		return 1
	}
	old, err := os.ReadFile(p)
	exists := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Error("cannot read config", "path", p, "err", err)
		return 1
	}
	// The default config of the package (tiering off, nothing else set)
	// is replaced like a missing one: the template explains every option.
	off := exists && config.OffFile(old)
	if off {
		exists, old = false, nil
	}
	var configured []string
	if exists {
		if configured, err = config.DatasetNames(old); err != nil {
			log.Error("cannot read the datasets of the existing config; fix it or delete it", "path", p, "err", err)
			return 1
		}
	}
	terminal := out != nil && isTerminal(os.Stdin) && isTerminal(os.Stdout)
	if len(args) == 0 && !yes && !terminal {
		// The checklist is a question: without a terminal it needs the
		// flag that answers it.
		log.Error(SetupNoTerminalMsg)
		return 2
	}
	if exists && len(args) == 0 && yes {
		if out != nil {
			out.Printf("%s exists, left unchanged (run zfs-tierd setup without --yes on a terminal to edit its datasets, or name datasets to add)\n", p)
		} else {
			log.Info("config exists, left unchanged; run setup without --yes on a terminal to edit its datasets, or name datasets to add", "path", p)
		}
		return 0
	}

	showProgress(out, "checking pools and datasets ...")
	sc, err := scanSetup(ctx, log, c, check.SystemEnv())
	showProgress(out, "")
	if err != nil && ctx.Err() != nil {
		return aborted(log, out)
	}
	if err != nil {
		log.Error("cannot list datasets", "err", err)
		return 1
	}
	w := &setupWrite{log: log, out: out, path: p, old: old, off: off, configured: configured, sc: sc}
	if len(args) > 0 {
		return w.fromArgs(args)
	}

	showPoolFindings(ctx, log, out, sc.pool)
	picker, rows := newSetupPicker(sc, configured, exists)
	if yes || !slices.ContainsFunc(picker.Items, selectable) {
		return w.fresh(sc.preselected(), false)
	}
	if err := runPicker(ctx, picker, out.Color()); err != nil {
		log.Error("dataset picker failed; name the datasets: zfs-tierd setup <dataset> ...", "err", err)
		return 1
	}
	if picker.Aborted {
		return aborted(log, out)
	}
	out.Println("")
	var sel []string
	for _, i := range picker.Selected() {
		sel = append(sel, rows[i])
	}
	if len(sel) == 0 {
		out.Println("no dataset selected, nothing written")
		return 1
	}
	if exists && slices.Equal(sortedCopy(sel), sortedCopy(configured)) {
		out.Printf("no changes, %s left unchanged\n", p)
		return 0
	}
	var toSet []*setupDataset
	for _, n := range sel {
		if d := sc.find(n); d != nil && d.state == stateSettable && !slices.Contains(configured, n) {
			toSet = append(toSet, d)
		}
	}
	if len(toSet) > 0 {
		yes, err := confirmSetup(ctx, out, c, toSet)
		if err != nil && ctx.Err() != nil {
			return aborted(log, out)
		}
		if err != nil {
			log.Error("cannot read the zvols of the datasets to set up; nothing changed", "err", err)
			return 1
		}
		if !yes {
			return aborted(log, out)
		}
		for _, d := range toSet {
			v := setupSSB.ZFS()
			if err := c.SetProp(ctx, d.name, zfs.PropSpecialSmallBlocks, v); err != nil {
				log.Error("cannot set special_small_blocks; config not written", "dataset", d.name, "err", err)
				return 1
			}
			log.Info("changed zfs property", "dataset", d.name, "property", zfs.PropSpecialSmallBlocks, "value", v)
			out.Printf("set %s=%s on %s\n", zfs.PropSpecialSmallBlocks, v, d.name)
			d.ssdValue, d.state = setupSSB, stateReady
		}
		out.Println("")
	}
	if !exists {
		return w.fresh(sel, true)
	}
	var add, remove []string
	for _, n := range sel {
		if !slices.Contains(configured, n) {
			add = append(add, n)
		}
	}
	for _, n := range configured {
		if !slices.Contains(sel, n) {
			remove = append(remove, n)
		}
	}
	return w.edit(add, remove)
}

func aborted(log *slog.Logger, out *ui.Out) int {
	if out != nil {
		out.Println("aborted")
	}
	log.Info("aborted")
	return 1
}

func selectable(it ui.PickItem) bool { return !it.Info && !it.Heading }

func sortedCopy(s []string) []string {
	s = slices.Clone(s)
	slices.Sort(s)
	return s
}

// setupWrite writes the config: new from the template or by editing the
// datasets list of the existing one.
type setupWrite struct {
	log        *slog.Logger
	out        *ui.Out
	path       string
	old        []byte // the existing config, nil if there is none
	off        bool   // the config is an off file (config.OffFile), old is nil
	configured []string
	sc         *setupScan
}

// entries are the config entries of datasets: ssd_value and tree as the
// scan saw them.
func (w *setupWrite) entries(names []string) []config.TemplateDataset {
	es := make([]config.TemplateDataset, len(names))
	for i, n := range names {
		es[i] = config.TemplateDataset{Name: n}
		if d := w.sc.find(n); d != nil {
			es[i].SSDValue, es[i].Members = d.ssdValue, d.members
		}
	}
	return es
}

// fresh writes a new config with datasets; none: the placeholder. Not
// picked (no terminal), it prints what it takes and what is not ready.
func (w *setupWrite) fresh(datasets []string, picked bool) int {
	log, out := w.log, w.out
	if w.old != nil {
		// Only reached with a terminal but nothing to pick.
		out.Printf("nothing to pick, %s left unchanged\n", w.path)
		return 0
	}
	if !picked {
		w.announce(datasets)
	}
	placeholder := len(datasets) == 0
	if placeholder && w.off {
		// A placeholder would turn a working off config into a broken one.
		if out != nil {
			out.Printf("no dataset ready for tiering, %s left unchanged (tiering stays off)\n", w.path)
		} else {
			log.Info("no dataset ready for tiering, config left unchanged (tiering stays off)", "path", w.path)
		}
		return 0
	}
	if placeholder {
		datasets = []string{config.PlaceholderDataset}
	}
	if rc := w.write([]byte(config.TemplateTrees(w.entries(datasets))), 0o644); rc != 0 {
		return rc
	}
	if out != nil {
		out.Printf("wrote %s (%s)\n", w.path, ui.Plural(len(datasets), "dataset"))
	} else {
		log.Info("config written", "path", w.path, "datasets", strings.Join(datasets, ","))
	}
	if placeholder {
		log.Warn("no dataset ready for tiering: replace the placeholder with your dataset", "path", w.path, "placeholder", config.PlaceholderDataset)
	}
	w.next()
	return 0
}

// announce prints (or logs) the datasets that are not ready, the ready
// pool roots that are not taken and the datasets taken.
func (w *setupWrite) announce(datasets []string) {
	log, out := w.log, w.out
	showHidden(log, out, w.sc.notReady())
	for _, d := range w.sc.cands {
		if d.state != stateReady || strings.Contains(d.name, "/") {
			continue
		}
		if out != nil {
			out.Printf("pool root %s is ready for tiering but not taken (its tree is the whole pool); to take it: zfs-tierd setup %s\n", d.name, d.name)
		} else {
			log.Info("pool root ready for tiering but not taken; name it to take it", "dataset", d.name)
		}
	}
	if len(datasets) == 0 {
		return
	}
	if out != nil {
		out.Println("taking the datasets ready for tiering:")
		for _, n := range datasets {
			out.Printf("  %s\n", n)
			if d := w.sc.find(n); d != nil {
				for _, m := range d.members[1:] {
					out.Printf("      %s\n", out.Dim(m))
				}
			}
		}
	} else {
		log.Info("taking the datasets ready for tiering", "datasets", strings.Join(datasets, ","))
	}
}

// edit adds and removes datasets in the existing config; everything else
// in the file stays.
func (w *setupWrite) edit(add, remove []string) int {
	log, out := w.log, w.out
	text, err := config.EditDatasets(w.old, remove, w.entries(add))
	if err != nil {
		log.Error("cannot edit the datasets of the config; nothing written", "path", w.path, "err", err)
		return 1
	}
	perm := os.FileMode(0o644)
	if fi, err := os.Stat(w.path); err == nil {
		perm = fi.Mode().Perm()
	}
	if rc := w.write(text, perm); rc != 0 {
		return rc
	}
	n := len(w.configured) + len(add) - len(remove)
	if out != nil {
		var what []string
		if len(add) > 0 {
			what = append(what, "added "+joinNames(add))
		}
		if len(remove) > 0 {
			what = append(what, "removed "+joinNames(remove))
		}
		out.Printf("updated %s: %s (%s)\n", w.path, strings.Join(what, "; "), ui.Plural(n, "dataset"))
	} else {
		log.Info("config updated", "path", w.path, "added", strings.Join(add, ","), "removed", strings.Join(remove, ","))
	}
	// Removing only edits the config: say how to undo the SSD setting.
	for _, r := range remove {
		pr, ok := w.sc.props[r]
		if !ok {
			continue
		}
		ssb := pr[zfs.PropSpecialSmallBlocks]
		if v, _ := strconv.ParseUint(ssb.Value, 10, 64); v == 0 || (ssb.Source != "local" && ssb.Source != "received") {
			continue
		}
		fix := "zfs inherit " + zfs.PropSpecialSmallBlocks + " " + shell.Quote(r)
		if out != nil {
			out.Printf("%s: removed from the config, ZFS unchanged (its new writes still go to the SSD); to undo that: %s\n", shell.Quote(r), fix)
		} else {
			log.Info("removed from the config, ZFS unchanged; to stop its writes going to the SSD run the fix", "dataset", r, "fix", fix)
		}
	}
	w.next()
	return 0
}

// write validates text as a config and writes it atomically.
func (w *setupWrite) write(text []byte, perm os.FileMode) int {
	if _, err := config.Parse(text); err != nil {
		w.log.Error("the new config would be invalid; nothing written", "path", w.path, "err", err)
		return 1
	}
	if err := fsx.WriteAtomic(w.path, text, perm); err != nil {
		w.log.Error("cannot write config", "path", w.path, "err", err)
		return 1
	}
	return 0
}

// next names the next steps. Setup never reloads the daemon itself: the
// new config should pass check and dry-run first, and --config may name
// another file than the daemon's.
func (w *setupWrite) next() {
	if w.out != nil {
		w.out.Println("next: zfs-tierd check, then zfs-tierd dry-run")
		w.out.Println("a running daemon reads the change after: " + reloadCmd)
	} else {
		w.log.Info("next: adjust schedule and rules, then run check and dry-run; a running daemon reads the change after: " + reloadCmd)
	}
}

// reloadCmd makes a running daemon read the config again.
const reloadCmd = "systemctl reload zfs-tierd"

// fromArgs adds the named datasets (ready ones only) to the config, or
// writes a new one with them. It never changes ZFS: datasets that are not
// ready are refused with the reason and the fix, and nothing is written.
func (w *setupWrite) fromArgs(args []string) int {
	log, out := w.log, w.out
	var add []string
	refused := 0
	for _, n := range args {
		if slices.Contains(add, n) {
			continue
		}
		if slices.Contains(w.configured, n) {
			if out != nil {
				out.Printf("%s: already configured\n", shell.Quote(n))
			} else {
				log.Info("already configured", "dataset", n)
			}
			continue
		}
		d := w.sc.find(n)
		if d != nil && d.state == stateReady {
			add = append(add, n)
			continue
		}
		refused++
		reason, fixes := w.sc.whyNot(n)
		attrs := []any{"dataset", n, "reason", reason}
		for _, f := range fixes {
			attrs = append(attrs, "fix", f)
		}
		log.Error("not ready for tiering, not added", attrs...)
	}
	if refused > 0 {
		log.Error("nothing written", "path", w.path)
		return 1
	}
	if len(add) == 0 {
		if out != nil {
			out.Printf("nothing to add, %s left unchanged\n", w.path)
		}
		return 0
	}
	if w.old != nil {
		return w.edit(add, nil)
	}
	if rc := w.write([]byte(config.TemplateTrees(w.entries(add))), 0o644); rc != 0 {
		return rc
	}
	if out != nil {
		out.Printf("wrote %s (%s)\n", w.path, ui.Plural(len(add), "dataset"))
	} else {
		log.Info("config written", "path", w.path, "datasets", strings.Join(add, ","))
	}
	w.next()
	return 0
}

// confirmSetup shows what setting up toSet does (the zfs set commands,
// the filesystems that join a tree, zvols that would land on the SSD)
// and asks. Only "y" or "yes" is yes.
func confirmSetup(ctx context.Context, out *ui.Out, c *zfs.Client, toSet []*setupDataset) (bool, error) {
	v := setupSSB.ZFS()
	out.Println("setup will run:")
	for _, d := range toSet {
		cmd := fmt.Sprintf("zfs set %s=%s %s", zfs.PropSpecialSmallBlocks, v, shell.Quote(d.name))
		if d.ssb != "-" && d.ssb != "0" {
			cmd += "   # now " + d.ssb
		}
		out.Printf("  %s\n", cmd)
	}
	for _, d := range toSet {
		if joined := d.members[1:]; len(joined) > 0 && !d.root {
			verb := "join"
			if len(joined) == 1 {
				verb = "joins"
			}
			out.Printf("%s: %s %s its tree (inheriting the new value, their new writes go to the SSD too):\n",
				d.name, ui.Plural(len(joined), "child filesystem"), verb)
			for _, m := range joined {
				out.Printf("    %s\n", m)
			}
		}
		t, err := c.DatasetTree(ctx, d.name)
		if err != nil {
			return false, err
		}
		if len(t.Volumes) == 0 {
			continue
		}
		out.Printf("%s %s below %s would inherit %s=%s: all their new writes land on the SSD and can never be moved to the HDDs (zfs rewrite works only on files):\n",
			out.Red("WARNING:"), ui.Plural(len(t.Volumes), "zvol"), d.name, zfs.PropSpecialSmallBlocks, v)
		for _, z := range t.Volumes {
			out.Printf("    %s\n", z.Name)
		}
		out.Println("  to keep them on the HDDs, answer N and run first:")
		for _, z := range t.Volumes {
			out.Printf("    zfs set %s=0 %s\n", zfs.PropSpecialSmallBlocks, shell.Quote(z.Name))
		}
	}
	out.Printf("Continue? [y/N] ")
	ans, err := readLine(ctx, confirmInput)
	if err != nil && ctx.Err() != nil {
		out.Println("")
		return false, err
	}
	ans = strings.ToLower(strings.TrimSpace(ans))
	return ans == "y" || ans == "yes", nil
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

// dsState is how setup sees a candidate dataset.
type dsState int

const (
	stateReady    dsState = iota // would pass check
	stateSettable                // only special_small_blocks keeps it out: setup can set it
	stateHidden                  // something else keeps it out (locked, not mounted, ...)
)

// setupDataset is a tree root (or unset child of a pool root) setup looked
// at.
type setupDataset struct {
	name    string
	used    uint64
	ssb, rs string // ZFS shorthand
	state   dsState
	// root: it is a tree root now (local special_small_blocks > 0).
	root     bool
	findings []check.Finding // at warning level or above
	// members are the filesystems of its tree, itself first.
	members []string
	// ssdValue is its special_small_blocks (the default for unset ones),
	// the ssd_value for the config.
	ssdValue config.Size
}

// setupScan is what setup found in the pools with a special vdev.
type setupScan struct {
	pool  []check.Finding // pool findings at warning level or above
	cands []*setupDataset // in zfs get order
	// props are the properties of every filesystem of these pools.
	props map[string]map[string]zfs.Prop
	// special: pools with a special vdev; pools: all imported pools;
	// vanished: pools exported or destroyed during the scan.
	special, pools, vanished map[string]bool
}

func (sc *setupScan) find(name string) *setupDataset {
	for _, d := range sc.cands {
		if d.name == name {
			return d
		}
	}
	return nil
}

// notReady returns the candidates that are not ready.
func (sc *setupScan) notReady() []*setupDataset {
	var ds []*setupDataset
	for _, d := range sc.cands {
		if d.state != stateReady {
			ds = append(ds, d)
		}
	}
	return ds
}

// preselected returns the ready datasets except pool roots.
func (sc *setupScan) preselected() []string {
	var ns []string
	for _, d := range sc.cands {
		if d.state == stateReady && strings.Contains(d.name, "/") {
			ns = append(ns, d.name)
		}
	}
	return ns
}

// whyNot says why name is not a ready tree root, with fix commands.
func (sc *setupScan) whyNot(name string) (reason string, fixes []string) {
	if d := sc.find(name); d != nil {
		var rs []string
		for _, f := range d.findings {
			r := f.Short
			if r == "" {
				r = f.Text()
			}
			rs = append(rs, r)
			fixes = append(fixes, f.Fix...)
		}
		if d.state == stateSettable {
			fixes = []string{fmt.Sprintf("zfs set %s=%s %s   # or run zfs-tierd setup on a terminal to set it up",
				zfs.PropSpecialSmallBlocks, setupSSB.ZFS(), shell.Quote(name))}
		}
		return strings.Join(rs, "; "), fixes
	}
	return sc.notRoot(name), nil
}

// notRoot is the note for a dataset that is not a candidate.
func (sc *setupScan) notRoot(name string) string {
	pool, _, _ := strings.Cut(name, "/")
	if pr, ok := sc.props[name]; ok {
		ssb := pr[zfs.PropSpecialSmallBlocks]
		if from, ok := strings.CutPrefix(ssb.Source, "inherited from "); ok {
			return "no longer a tree root (in the tree of " + from + ")"
		}
		if ssb.Value == "0" && (ssb.Source == "local" || ssb.Source == "received") {
			return "no longer a tree root (special_small_blocks=0)"
		}
		return "no longer a tree root"
	}
	if sc.pools[pool] && !sc.special[pool] {
		return "pool has no special vdev"
	}
	if sc.vanished[pool] {
		return "pool " + pool + " was exported or destroyed while setup was reading it"
	}
	return "missing"
}

// scanSetup runs the pool checks and the dataset rules of check on the
// tree roots of the pools with a special vdev: filesystems with a local
// special_small_blocks above 0 (the pool root too). Filesystems that
// inherit it are members of a tree, not roots of their own; filesystems
// with a local 0 opted out. Children of the pool root that set nothing
// are candidates too. A candidate is ready if it has no findings; else
// settable if it would be ready with special_small_blocks=16M, else
// hidden. The zdb probe is
// skipped. A pool exported or destroyed while it is read is skipped
// (INFO); fromArgs refuses the named datasets in it.
func scanSetup(ctx context.Context, log *slog.Logger, c *zfs.Client, env check.Env) (*setupScan, error) {
	pools, err := c.Pools(ctx)
	if err != nil {
		return nil, err
	}
	sc := &setupScan{props: map[string]map[string]zfs.Prop{}, special: map[string]bool{}, pools: map[string]bool{}, vanished: map[string]bool{}}
	// The rewrite safety rules depend on the module version; unknown: all
	// version gates closed. setup writes rewrite_flags.physical: auto.
	vs, _ := c.Versions(ctx)
	safety := mover.Safety{Kmod: vs.Kmod, Physical: "auto"}
	props := append(slices.Clone(check.DatasetPropNames), "used")
	// gone reports whether a pool whose read failed is no longer
	// imported; it is then skipped with everything the checks found.
	gone := func(pool string) bool {
		if ok, err := c.PoolExists(ctx, pool); err != nil || ok {
			return false
		}
		log.Info("pool gone while setup was reading it (exported or destroyed?), skipped", "pool", pool)
		sc.vanished[pool] = true
		delete(sc.pools, pool)
		delete(sc.special, pool)
		sc.pool = slices.DeleteFunc(sc.pool, func(f check.Finding) bool { return f.Scope == pool })
		return true
	}
	for _, pool := range pools {
		sc.pools[pool] = true
		vs, err := c.PoolVdevs(ctx, pool)
		if err != nil {
			if gone(pool) {
				continue
			}
			return nil, err
		}
		if !zfs.HasSpecial(vs) {
			continue
		}
		sc.special[pool] = true
		for _, f := range check.Pool(ctx, c, env, pool) {
			if f.Level >= slog.LevelWarn {
				sc.pool = append(sc.pool, f)
			}
		}
		names, m, err := c.FilesystemProps(ctx, pool, props...)
		if err != nil {
			if gone(pool) {
				continue
			}
			return nil, err
		}
		for _, n := range names {
			sc.props[n] = m[n]
		}
		for _, n := range names {
			pr := m[n]
			ssbProp := pr[zfs.PropSpecialSmallBlocks]
			ssb, _ := strconv.ParseUint(ssbProp.Value, 10, 64)
			root := (ssbProp.Source == "local" || ssbProp.Source == "received") && ssb > 0
			unset := ssbProp.Source == "default" && strings.Count(n, "/") == 1
			if !root && !unset {
				continue
			}
			d := &setupDataset{name: n, ssb: "-", rs: "-", ssdValue: config.DefaultSSDValue, root: root}
			d.used, _ = strconv.ParseUint(pr["used"].Value, 10, 64)
			if v, err := strconv.ParseUint(ssbProp.Value, 10, 64); err == nil {
				d.ssb = config.Size(v).ZFS()
			}
			if ssb > 0 {
				d.ssdValue = config.Size(ssb)
			}
			if v, err := strconv.ParseUint(pr["recordsize"].Value, 10, 64); err == nil {
				d.rs = config.Size(v).ZFS()
			}
			var nodes []zfs.TreeNode
			for _, x := range names {
				if zfs.InTree(n, x, m[x][zfs.PropSpecialSmallBlocks].Source) {
					d.members = append(d.members, x)
					nodes = append(nodes, zfs.TreeNode{Name: x, Props: m[x]})
				}
			}
			// Ready: special_small_blocks set and at least the recordsize
			// of every filesystem of the tree.
			d.findings = evalSetup(config.Dataset{Name: n, SSDValue: d.ssdValue}, pr, nodes, safety)
			switch {
			case len(d.findings) == 0:
				d.state = stateReady
			case len(evalSetup(config.Dataset{Name: n, SSDValue: setupSSB}, withSSB(pr, setupSSB), nodes, safety)) == 0:
				d.state = stateSettable
			default:
				d.state = stateHidden
			}
			sc.cands = append(sc.cands, d)
		}
	}
	return sc, nil
}

// evalSetup returns the findings of check at warning level or above for
// a dataset and its tree, the rewrite safety rules included (a tree where
// zfs rewrite has no effect is hidden).
func evalSetup(d config.Dataset, props map[string]zfs.Prop, nodes []zfs.TreeNode, safety mover.Safety) []check.Finding {
	var fs []check.Finding
	all := append(check.EvalDataset(d, props), check.TreeRecordsize(d, nodes)...)
	for _, f := range append(all, check.RewriteSafety(d, nodes, safety, false)...) {
		if f.Level >= slog.LevelWarn {
			fs = append(fs, f)
		}
	}
	return fs
}

// withSSB returns a copy of props with special_small_blocks set to v.
func withSSB(props map[string]zfs.Prop, v config.Size) map[string]zfs.Prop {
	m := make(map[string]zfs.Prop, len(props))
	for k, p := range props {
		m[k] = p
	}
	m[zfs.PropSpecialSmallBlocks] = zfs.Prop{Value: strconv.FormatUint(uint64(v), 10), Source: "local"}
	return m
}

// newSetupPicker builds the checklist (rows maps item indexes to dataset
// names):
//   - the ready datasets and every configured one, each followed by the
//     other filesystems of its tree as lines that cannot be selected.
//     With a config (edit) exactly the configured ones are selected,
//     those that are missing, no longer a tree root or not ready with a
//     note; without one all ready ones except pool roots (tiering a
//     whole pool is rarely meant).
//   - "not ready, select to set up:": the settable ones that are not
//     configured, with the note what setup would set.
//
// The other datasets that are not ready are the footer.
func newSetupPicker(sc *setupScan, configured []string, edit bool) (p *ui.Picker, rows map[int]string) {
	rows = map[int]string{}
	var items []ui.PickItem
	addRow := func(cells []string, selected bool, members []string) {
		rows[len(items)] = cells[0]
		items = append(items, ui.PickItem{Cells: cells, Selected: selected})
		for _, m := range members {
			items = append(items, ui.PickItem{Cells: []string{m}, Info: true})
		}
	}
	cells := func(d *setupDataset, note string) []string {
		return []string{d.name, shortSize(d.used), d.ssb, d.rs, strconv.Itoa(len(d.members)), note}
	}
	for _, d := range sc.cands {
		isConf := slices.Contains(configured, d.name)
		switch {
		case isConf && d.state == stateReady:
			addRow(cells(d, ""), true, d.members[1:])
		case isConf:
			var rs []string
			for _, f := range d.findings {
				rs = append(rs, f.Short)
			}
			addRow(cells(d, "not ready: "+strings.Join(rs, "; ")), true, d.members[1:])
		case d.state == stateReady:
			addRow(cells(d, ""), !edit && strings.Contains(d.name, "/"), d.members[1:])
		}
	}
	for _, n := range configured {
		if sc.find(n) != nil {
			continue
		}
		c := []string{n, "-", "-", "-", "-", sc.notRoot(n)}
		if pr, ok := sc.props[n]; ok {
			if v, err := strconv.ParseUint(pr["used"].Value, 10, 64); err == nil {
				c[1] = shortSize(v)
			}
			if v, err := strconv.ParseUint(pr[zfs.PropSpecialSmallBlocks].Value, 10, 64); err == nil {
				c[2] = config.Size(v).ZFS()
			}
			if v, err := strconv.ParseUint(pr["recordsize"].Value, 10, 64); err == nil {
				c[3] = config.Size(v).ZFS()
			}
		}
		addRow(c, true, nil)
	}
	var hidden []*setupDataset
	first := true
	for _, d := range sc.cands {
		if slices.Contains(configured, d.name) {
			continue
		}
		switch d.state {
		case stateSettable:
			if first {
				items = append(items, ui.PickItem{Heading: true, Cells: []string{""}},
					ui.PickItem{Heading: true, Cells: []string{"not ready, select to set up:"}})
				first = false
			}
			addRow(cells(d, fmt.Sprintf("will set %s=%s", zfs.PropSpecialSmallBlocks, setupSSB.ZFS())), false, d.members[1:])
		case stateHidden:
			hidden = append(hidden, d)
		}
	}
	cols := []string{"DATASET", "USED", "SSB", "RECORDSIZE", "FILESYSTEMS", "NOTE"}
	if !slices.ContainsFunc(items, func(it ui.PickItem) bool { return len(it.Cells) > 5 && it.Cells[5] != "" }) {
		cols = cols[:5]
	}
	return &ui.Picker{
		Title:   "Select datasets to tier  (space: toggle, a: all, enter: done, q: quit)",
		Columns: cols,
		Items:   items,
		Footer:  hiddenHint(hidden),
	}, rows
}

// hiddenHint lists the datasets that are not ready, each reason with its
// fix commands below.
func hiddenHint(hidden []*setupDataset) []string {
	if len(hidden) == 0 {
		return nil
	}
	w := 0
	for _, d := range hidden {
		w = max(w, len(d.name))
	}
	lines := []string{ui.Plural(len(hidden), "dataset") + " not shown, not ready for tiering:"}
	shown := map[string]bool{} // a fix shared by datasets once
	for _, d := range hidden {
		name := d.name
		for _, f := range d.findings {
			reason := f.Short
			if reason == "" {
				reason = f.Text()
			}
			lines = append(lines, fmt.Sprintf("  %-*s  %s", w, name, reason))
			name = ""
			for _, fix := range f.Fix {
				if !shown[fix] {
					lines = append(lines, fmt.Sprintf("  %-*s  %s", w, "", fix))
				}
				shown[fix] = true
			}
		}
	}
	return lines
}

// showPoolFindings prints the pool warnings (and errors) of check, as
// check does.
func showPoolFindings(ctx context.Context, log *slog.Logger, out *ui.Out, fs []check.Finding) {
	if out == nil {
		(&check.Report{Findings: fs}).Log(ctx, log)
		return
	}
	for _, f := range fs {
		out.Printf("%s: %s\n", f.Scope, f.Text())
		for _, fix := range f.Fix {
			out.Printf("  %s\n", fix)
		}
	}
	if len(fs) > 0 {
		out.Println("")
	}
}

// showHidden prints (or logs) the datasets that are not ready.
func showHidden(log *slog.Logger, out *ui.Out, hidden []*setupDataset) {
	if out != nil {
		for _, l := range hiddenHint(hidden) {
			out.Println(l)
		}
		if len(hidden) > 0 {
			out.Println("")
		}
		return
	}
	for _, d := range hidden {
		for _, f := range d.findings {
			attrs := []any{"dataset", d.name, "reason", f.Short}
			for _, fix := range f.Fix {
				attrs = append(attrs, "fix", fix)
			}
			log.Info("dataset not ready for tiering", attrs...)
		}
	}
}

// shortSize formats bytes like zfs list: "512B", "12G", "2.1T", "10.5T".
func shortSize(n uint64) string {
	if n < 1024 {
		return strconv.FormatUint(n, 10) + "B"
	}
	v, i := float64(n)/1024, 0
	for v >= 1024 && i < 4 {
		v /= 1024
		i++
	}
	s := strconv.FormatFloat(v, 'f', 1, 64)
	if v >= 100 {
		s = strconv.FormatFloat(v, 'f', 0, 64)
	}
	return strings.TrimSuffix(s, ".0") + string("KMGTP"[i])
}

// joinNames lists dataset names for the terminal, quoted where needed.
func joinNames(ns []string) string {
	q := make([]string, len(ns))
	for i, n := range ns {
		q[i] = shell.Quote(n)
	}
	return strings.Join(q, ", ")
}
