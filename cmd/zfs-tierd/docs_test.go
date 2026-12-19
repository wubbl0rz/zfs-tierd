package main

// The guide pages (guide/*.md) come from the command table: the synopsis
// and flag block of every guide page is generated from it. After a change
// of the table, regenerate them with:
//
//	go test ./cmd/zfs-tierd -run TestGuides -update
//
// The man pages are the guide pages in roff. They are not kept in the
// repository: a package build writes them with its own default paths
// (tools/release/package.sh), and the test only checks that they convert cleanly:
//
//	go test -ldflags "-X zfs-tierd/cmd/zfs-tierd.defaultConfig=..." ./cmd/zfs-tierd -run '^TestManPages$' -args -man-out DIR

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/mdrender"
)

var (
	update = flag.Bool("update", false, "rewrite the generated blocks of guide/*.md")
	manOut = flag.String("man-out", "", "write the man pages into this directory, from the guide pages with "+
		"the generated blocks of this build")
)

const (
	guideDir = "../../guide"
	// overviewPage is the guide page of zfs-tierd itself (man zfs-tierd).
	overviewPage = "README.md"
	regenerate   = "go test ./cmd/zfs-tierd -run TestGuides -update"
	// manGenerate writes the man pages (tools/release/package.sh).
	manGenerate = "go test ./cmd/zfs-tierd -run '^TestManPages$' -args -man-out DIR"
	// programSummary is the NAME line of man zfs-tierd.
	programSummary = "move files from the SSD special vdev of a ZFS pool to its HDDs"
	// guideURL is where links to guide pages without a man page point.
	guideURL = "https://github.com/wubbl0rz/zfs-tierd/blob/HEAD/guide/"
)

// otherGuides are guide pages that belong to no command and have no man
// page.
var otherGuides = []string{"install.md"}

// docPage is one guide page and the man page made from it.
type docPage struct {
	file    string // in guide/
	title   string // the page's first line
	man     string // man page name, section 8
	summary string // the NAME line of the man page
	// blocks are the generated parts: name, text.
	blocks [][2]string
}

func docPages() []docPage {
	ps := []docPage{{file: overviewPage, title: "# zfs-tierd", man: "zfs-tierd", summary: programSummary,
		blocks: [][2]string{{"synopsis", synopsisBlock([]string{generalUsage})}, {"commands", overviewBlock()}}}}
	for i := range commands {
		c := &commands[i]
		ps = append(ps, docPage{file: c.name + ".md", title: "# zfs-tierd " + c.name,
			man: "zfs-tierd-" + c.name, summary: c.short,
			blocks: [][2]string{{"synopsis", synopsisBlock(c.usageLines())}, {"flags", c.flagsBlock()}}})
		if c.name == "config" {
			last := &ps[len(ps)-1]
			last.blocks = append(last.blocks, [2]string{"file", configFileBlock()})
		}
	}
	return ps
}

// configFileBlock shows the layout of the config: the template with one
// dataset, without its comments.
func configFileBlock() string {
	var b strings.Builder
	b.WriteString("```yaml\n")
	blank := false
	for _, l := range strings.Split(config.Template([]string{"tank/data"}), "\n") {
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "#") {
			continue
		}
		if t == "" {
			blank = b.Len() > len("```yaml\n")
			continue
		}
		if blank {
			b.WriteString("\n")
			blank = false
		}
		b.WriteString(l + "\n")
	}
	b.WriteString("```\n")
	return b.String()
}

// mdFlags lists flags as a Markdown list.
func mdFlags(b *strings.Builder, flags []flagSpec) {
	for _, f := range flags {
		fmt.Fprintf(b, "- `%s`: %s\n", f.spell(), f.desc)
	}
}

// synopsisBlock shows usage lines.
func synopsisBlock(usage []string) string {
	return "## Synopsis\n\n```\n" + strings.Join(usage, "\n") + "\n```\n"
}

// overviewBlock lists the commands and global flags for guide/README.md.
func overviewBlock() string {
	var b strings.Builder
	b.WriteString("## Commands\n")
	for _, g := range groups {
		b.WriteString("\n### " + g + "\n\n")
		for _, c := range commands {
			if c.group == g {
				fmt.Fprintf(&b, "- [`%s`](%s.md): %s\n", c.name, c.name, c.short)
			}
		}
	}
	b.WriteString("\n## Global flags\n\nThey go before or after the command.\n\n")
	mdFlags(&b, globalFlags)
	return b.String()
}

// flagsBlock lists the flags of the help for guide/COMMAND.md; with
// subcommands, those of each under its name.
func (c *command) flagsBlock() string {
	var b strings.Builder
	b.WriteString("## Flags\n\n")
	n := 0
	for _, s := range c.withSubs() {
		if len(s.flags) == 0 {
			continue
		}
		if n > 0 {
			b.WriteString("\n")
		}
		if s.parent != nil || len(c.subs) > 0 {
			fmt.Fprintf(&b, "`%s`:\n\n", s.fullName())
		}
		mdFlags(&b, s.flags)
		n++
	}
	if n == 0 {
		b.WriteString("No flags of its own.\n")
	}
	var g []string
	for _, f := range globalFlags {
		g = append(g, "`--"+f.name+"`")
	}
	fmt.Fprintf(&b, "\nGlobal flags: %s; see [zfs-tierd](%s).\n", strings.Join(g, ", "), overviewPage)
	return b.String()
}

// replaceBlock puts block between the markers named name in page.
func replaceBlock(page, name, block string) (string, error) {
	begin := "<!-- BEGIN GENERATED " + name + ": go test ./cmd/zfs-tierd -run TestGuides -update -->\n"
	end := "<!-- END GENERATED " + name + " -->\n"
	i := strings.Index(page, begin)
	j := strings.Index(page, end)
	if i < 0 || j < i {
		return "", fmt.Errorf("no generated block %s: add the lines\n%s%s", name, begin, end)
	}
	return page[:i] + begin + block + end + page[j+len(end):], nil
}

// lineDiff shows the first lines that differ.
func lineDiff(got, want string) string {
	g, w := strings.Split(got, "\n"), strings.Split(want, "\n")
	for i := 0; i < max(len(g), len(w)); i++ {
		var gl, wl string
		if i < len(g) {
			gl = g[i]
		}
		if i < len(w) {
			wl = w[i]
		}
		if gl != wl || i >= len(g) || i >= len(w) {
			return fmt.Sprintf("line %d:\n  file:      %q\n  generated: %q", i+1, gl, wl)
		}
	}
	return ""
}

// checkExtra fails for files in dir with suffix that no page makes.
func checkExtra(t *testing.T, dir, suffix string, want []string) {
	t.Helper()
	fs, err := filepath.Glob(filepath.Join(dir, "*"+suffix))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range fs {
		if !slices.Contains(want, filepath.Base(f)) {
			t.Errorf("%s belongs to no command: remove it", f)
		}
	}
}

// Every command's guide page has the sections of STYLE.md: Synopsis and
// Description first, Examples, What it changes, Exit status and See also
// last, the topics (Environment too) in between.
func TestGuideSections(t *testing.T) {
	first := []string{"Synopsis", "Description"}
	last := []string{"Examples", "What it changes", "Exit status", "See also"}
	for _, p := range docPages() {
		if findCommand(strings.TrimSuffix(p.file, ".md")) == nil {
			continue
		}
		b, err := os.ReadFile(filepath.Join(guideDir, p.file))
		if err != nil {
			t.Fatal(err)
		}
		var hs []string
		for _, l := range strings.Split(string(b), "\n") {
			if h, ok := strings.CutPrefix(l, "## "); ok {
				hs = append(hs, h)
			}
		}
		if len(hs) < len(first)+len(last) || !slices.Equal(hs[:len(first)], first) || !slices.Equal(hs[len(hs)-len(last):], last) {
			t.Errorf("%s: sections %q, want %q first and %q last", p.file, hs, first, last)
		}
	}
}

// Every command has a guide page; its synopsis and flags are the help's,
// and the help's examples are in it.
func TestGuides(t *testing.T) {
	var files []string
	for _, p := range docPages() {
		files = append(files, p.file)
		path := filepath.Join(guideDir, p.file)
		old, err := os.ReadFile(path)
		if err != nil {
			t.Errorf("guide page missing: %v", err)
			continue
		}
		if !strings.HasPrefix(string(old), p.title+"\n") {
			t.Errorf("%s: first line must be %q", path, p.title)
		}
		page := string(old)
		for _, bl := range p.blocks {
			if page, err = replaceBlock(page, bl[0], bl[1]); err != nil {
				break
			}
		}
		if err != nil {
			t.Errorf("%s: %v", path, err)
			continue
		}
		if page != string(old) {
			if *update {
				if err := os.WriteFile(path, []byte(page), 0o644); err != nil {
					t.Fatal(err)
				}
			} else {
				t.Errorf("%s is not current; regenerate it with: "+regenerate+"\n%s",
					path, lineDiff(string(old), page))
			}
		}
		if c := findCommand(strings.TrimSuffix(p.file, ".md")); c != nil {
			lines := strings.Split(page, "\n")
			for _, s := range c.withSubs() {
				for _, e := range s.examples {
					if !slices.Contains(lines, e) {
						t.Errorf("%s lacks the example of the help as a line of its own: %q", path, e)
					}
				}
			}
		}
	}
	checkExtra(t, guideDir, ".md", append(files, otherGuides...))
}

// Every guide page has a man page made from it.
func TestManPages(t *testing.T) {
	for _, p := range docPages() {
		src, err := os.ReadFile(filepath.Join(guideDir, p.file))
		if err != nil {
			t.Errorf("guide page missing: %v", err)
			continue
		}
		if *manOut != "" {
			// The generated blocks show this build's defaults.
			page := string(src)
			for _, bl := range p.blocks {
				if page, err = replaceBlock(page, bl[0], bl[1]); err != nil {
					t.Fatalf("%s: %v", p.file, err)
				}
			}
			src = []byte(page)
		}
		roff, err := manPage(p, string(src))
		if err != nil {
			t.Errorf("%s: %v", p.file, err)
			continue
		}
		lintMan(t, p.man, roff)
		if *manOut != "" {
			if err := os.WriteFile(filepath.Join(*manOut, p.man+".8"), []byte(roff), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// The man page of help: header, synopsis as a code block, the flag as a
// term, links to guide pages as man pages.
func TestManPageContent(t *testing.T) {
	var p docPage
	for _, q := range docPages() {
		if q.file == "help.md" {
			p = q
		}
	}
	src, err := os.ReadFile(filepath.Join(guideDir, p.file))
	if err != nil {
		t.Fatal(err)
	}
	roff, err := manPage(p, string(src))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		".\\\" Generated from guide/help.md by: " + manGenerate + "\n" +
			".TH ZFS-TIERD-HELP 8 \"\" \"zfs-tierd\" \"System Administration\"\n.nh\n" +
			".SH NAME\nzfs\\-tierd\\-help \\- show ",
		".SH SYNOPSIS\n.PP\n.RS 4\n.nf\nzfs\\-tierd help [FLAGS] [COMMAND]\n.fi\n.RE\n",
		".TP\n\\fB\\-\\-guide\\fR\nshow the guide pages of all commands or of COMMAND\n",
		"see \\fBzfs\\-tierd\\fR(8).\n",
	} {
		if !strings.Contains(roff, want) {
			t.Errorf("man page of help lacks %q:\n%s", want, roff)
		}
	}
	if strings.Contains(roff, "<!--") || strings.Contains(roff, "```") {
		t.Errorf("man page of help contains Markdown:\n%s", roff)
	}
}

// lintMan formats the page with groff when it is installed and fails on
// its warnings.
func lintMan(t *testing.T, name, roff string) {
	t.Helper()
	if _, err := exec.LookPath("groff"); err != nil {
		return
	}
	cmd := exec.Command("groff", "-man", "-Tutf8", "-ww", "-z")
	cmd.Stdin = strings.NewReader(roff)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil || stderr.Len() > 0 {
		t.Errorf("groff on %s.8: %v\n%s", name, err, stderr.String())
	}
}

// manPage turns a guide page into a man page (section 8).
func manPage(p docPage, md string) (string, error) {
	if !strings.HasPrefix(md, p.title+"\n") {
		return "", fmt.Errorf("first line must be %q", p.title)
	}
	body, err := mdrender.Roff([]byte(md), mdrender.RoffOptions{Link: manLink})
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, ".\\\" Generated from guide/%s by: %s\n", p.file, manGenerate)
	fmt.Fprintf(&b, ".TH %s 8 \"\" \"zfs-tierd\" \"System Administration\"\n", strings.ToUpper(p.man))
	b.WriteString(".nh\n") // no hyphenation: names and commands stay whole
	fmt.Fprintf(&b, ".SH NAME\n%s \\- %s\n", mdrender.RoffCode(p.man), mdrender.RoffText(p.summary))
	b.WriteString(body)
	return b.String(), nil
}

// manLink maps a link of a guide page: a guide page with a man page
// becomes that man page, other targets a URL.
func manLink(dest string) (man, url string) {
	if slices.Contains(otherGuides, dest) {
		return "", guideURL + dest
	}
	if strings.HasSuffix(dest, ".md") && !strings.Contains(dest, "/") {
		if dest == overviewPage {
			return "zfs-tierd", ""
		}
		return "zfs-tierd-" + strings.TrimSuffix(dest, ".md"), ""
	}
	return "", dest
}

// Every --help is short: at most 48 lines for zfs-tierd --help and 24
// for a command, of at most 80 columns, placeholders in upper case, 1–3
// examples per command.
func TestHelpShape(t *testing.T) {
	const general = "zfs-tierd --help"
	texts := map[string]string{general: usageText()}
	for _, c := range allCommands() {
		texts["zfs-tierd "+c.fullName()+" --help"] = c.helpText()
		if n := len(c.examples); n < 1 || n > 3 {
			t.Errorf("%s: %d examples, want 1–3", c.fullName(), n)
		}
	}
	placeholder := regexp.MustCompile(`<[a-z|]+>|\[[a-z]+[ .]`)
	for name, text := range texts {
		lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
		limit := 24
		if name == general {
			limit = 48
		}
		if len(lines) > limit {
			t.Errorf("%s: %d lines, want at most %d:\n%s", name, len(lines), limit, text)
		}
		for _, l := range lines {
			if n := utf8.RuneCountInString(l); n > 80 {
				t.Errorf("%s: %d columns, want at most 80: %q", name, n, l)
			}
			if strings.Contains(l, "\t") {
				t.Errorf("%s: tab in %q", name, l)
			}
		}
		if m := placeholder.FindString(text); m != "" {
			t.Errorf("%s: placeholder %q, write it in upper case (PATH, DATASET)", name, m)
		}
	}
}

// Every command is in a group of the general help, so a new one is
// listed; subcommands are not.
func TestCommandGroups(t *testing.T) {
	for _, c := range allCommands() {
		switch {
		case c.parent == nil && !slices.Contains(groups, c.group):
			t.Errorf("%s: group %q, want one of %q", c.name, c.group, groups)
		case c.parent != nil && c.group != "":
			t.Errorf("%s: subcommand with group %q", c.fullName(), c.group)
		}
	}
	u := usageText()
	for _, c := range commands {
		if !strings.Contains(u, "\n  "+c.name+" ") {
			t.Errorf("zfs-tierd --help does not list %s:\n%s", c.name, u)
		}
	}
}

// A flag has the same words in every command that takes it.
func TestFlagWordsSame(t *testing.T) {
	seen := map[string]flagSpec{}
	for _, f := range globalFlags {
		seen[f.name] = f
	}
	for _, c := range allCommands() {
		for _, f := range c.flags {
			if s, ok := seen[f.name]; ok && s != f {
				t.Errorf("--%s differs between commands: %+v and %+v", f.name, s, f)
			}
			seen[f.name] = f
			if f.arg != "" && f.arg != strings.ToUpper(f.arg) && !strings.Contains(f.arg, "|") {
				t.Errorf("--%s: placeholder %q not in upper case", f.name, f.arg)
			}
		}
	}
}

// The overview page names every command that takes --json, and each
// such command's page has a JSON section.
func TestJSONCommandsListed(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(guideDir, overviewPage))
	if err != nil {
		t.Fatal(err)
	}
	var bullet string
	for _, p := range strings.Split(string(b), "\n- ") {
		if strings.HasPrefix(p, "`--json`") {
			bullet = p
		}
	}
	if bullet == "" {
		t.Fatalf("%s: no list item starting with `--json`", overviewPage)
	}
	for _, c := range allCommands() {
		if !slices.Contains(c.flags, flagJSON) {
			continue
		}
		if !strings.Contains(bullet, "`"+c.fullName()) {
			t.Errorf("%s: the `--json` item does not name %s", overviewPage, c.fullName())
		}
		page, err := os.ReadFile(filepath.Join(guideDir, c.root().name+".md"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(page), "\n## JSON\n") {
			t.Errorf("%s.md: no section JSON for %s --json", c.root().name, c.fullName())
		}
	}
}

// exampleArgs returns the arguments of a zfs-tierd example line,
// without the program, a "# note", a pipe or a redirection; ok is false
// for a line that does not run zfs-tierd.
func exampleArgs(line string) (args []string, ok bool) {
	line, _, _ = strings.Cut(line, "#")
	fs := strings.Fields(line)
	if len(fs) == 0 || fs[0] != "zfs-tierd" {
		return nil, false
	}
	for _, f := range fs[1:] {
		if f == "|" || strings.HasPrefix(f, ">") {
			break
		}
		args = append(args, strings.Trim(f, `"'`))
	}
	return args, true
}

// Every example of the help and of the Examples section of the guide
// pages is a valid command line: no usage error.
func TestExamplesParse(t *testing.T) {
	var lines []string
	for _, c := range allCommands() {
		lines = append(lines, c.examples...)
	}
	for _, p := range docPages() {
		b, err := os.ReadFile(filepath.Join(guideDir, p.file))
		if err != nil {
			t.Fatal(err)
		}
		_, ex, ok := strings.Cut(string(b), "\n## Examples\n")
		if !ok {
			continue
		}
		ex, _, _ = strings.Cut(ex, "\n## ")
		lines = append(lines, strings.Split(ex, "\n")...)
	}
	n := 0
	for _, l := range lines {
		args, ok := exampleArgs(l)
		if !ok {
			continue
		}
		n++
		for i := range args {
			// A date of --until must lie ahead: the example stays valid.
			if _, err := time.Parse(time.DateOnly, args[i]); err == nil && i > 0 && args[i-1] == "--until" {
				args[i] = time.Now().AddDate(0, 1, 0).Format(time.DateOnly)
			}
		}
		if _, code, done, _, errs := parse(args...); done && code != 0 {
			t.Errorf("example %q: exit %d: %s", l, code, strings.SplitN(errs, "\n", 2)[0])
		}
	}
	if n < 20 {
		t.Errorf("only %d examples found", n)
	}
}

// The exit status of every command stopped by a signal (stoppedExit; not
// the daemon, completion and help) names 129, 130 and 143.
func TestGuideExitSignals(t *testing.T) {
	for _, p := range docPages() {
		name := strings.TrimSuffix(p.file, ".md")
		if findCommand(name) == nil || slices.Contains([]string{"daemon", "completion", "help"}, name) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(guideDir, p.file))
		if err != nil {
			t.Fatal(err)
		}
		_, exit, _ := strings.Cut(string(b), "\n## Exit status\n")
		exit, _, _ = strings.Cut(exit, "\n## ")
		if !strings.Contains(exit, "- 129, 130 or 143: stopped by SIGHUP") {
			t.Errorf("%s: the exit status does not name 129, 130 and 143", p.file)
		}
	}
}
