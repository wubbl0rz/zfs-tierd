package main

// The guide pages (guide/*.md) come from the command table: the synopsis
// and flag block of every guide page is generated from it. After a change
// of the table, regenerate them with:
//
//	go test ./cmd/zfs-tierd -run TestGuides -update
//
// The man pages are the guide pages in roff. They are not kept in the
// repository: a package build writes them with its own default paths
// (tools/release.sh), and the test only checks that they convert cleanly:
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
	"unicode/utf8"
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
	}
	return ps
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
	b.WriteString("## Commands\n\n")
	for _, c := range commands {
		fmt.Fprintf(&b, "- [`%s`](%s.md): %s\n", c.name, c.name, c.short)
	}
	b.WriteString("\n## Global flags\n\nThey go before or after the command.\n\n")
	mdFlags(&b, globalFlags)
	return b.String()
}

// flagsBlock lists the flags of the help for guide/COMMAND.md, those
// of the subcommands under their names.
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
		if s.parent != nil {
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

var (
	mdLink    = regexp.MustCompile(`\[([^\]]+)\]\(([^)]+)\)`)
	mdBold    = regexp.MustCompile(`(?s)\*\*(.+?)\*\*`)
	mdOrdered = regexp.MustCompile(`^(\d+)\. (.*)$`)
	mdTerm    = regexp.MustCompile("^- (`[^`]+`): (.*)$")
)

// manPage turns a guide page into a man page (section 8). It knows the
// Markdown the guide pages use: ## and ### headings, paragraphs, "- "
// and "1. " lists (continuation lines indented), fenced code blocks,
// `code`, **bold** and links; anything else is an error.
func manPage(p docPage, md string) (string, error) {
	var b strings.Builder
	fmt.Fprintf(&b, ".\\\" Generated from guide/%s by: go test ./cmd/zfs-tierd -run TestManPages -update\n", p.file)
	fmt.Fprintf(&b, ".TH %s 8 \"\" \"zfs-tierd\" \"System Administration\"\n", strings.ToUpper(p.man))
	b.WriteString(".nh\n") // no hyphenation: names and commands stay whole
	fmt.Fprintf(&b, ".SH NAME\n%s \\- %s\n", roffCode(p.man), roffText(p.summary))
	lines := strings.Split(strings.TrimSuffix(md, "\n"), "\n")
	if len(lines) == 0 || lines[0] != p.title {
		return "", fmt.Errorf("first line must be %q", p.title)
	}
	var para []string
	macro := ".PP"
	flush := func() {
		if len(para) == 0 {
			return
		}
		b.WriteString(macro + "\n")
		for _, l := range strings.Split(roffInline(strings.Join(para, "\n")), "\n") {
			b.WriteString(roffLine(l) + "\n")
		}
		para = nil
	}
	fence := false
	for n, l := range lines[1:] {
		switch {
		case fence && strings.HasPrefix(l, "```"):
			b.WriteString(".fi\n.RE\n")
			fence = false
		case fence:
			b.WriteString(roffLine(roffCode(l)) + "\n")
		case strings.HasPrefix(l, "```"):
			flush()
			b.WriteString(".PP\n.RS 4\n.nf\n")
			fence = true
		case strings.TrimSpace(l) == "":
			flush()
		case strings.HasPrefix(l, "<!--") && strings.HasSuffix(l, "-->"):
		case strings.HasPrefix(l, "## "):
			flush()
			fmt.Fprintf(&b, ".SH %s\n", strings.ToUpper(roffText(l[3:])))
		case strings.HasPrefix(l, "### "):
			flush()
			fmt.Fprintf(&b, ".SS %s\n", roffText(l[4:]))
		case mdTerm.MatchString(l):
			// "- `--flag ARG`: text" is a term and its description.
			flush()
			m := mdTerm.FindStringSubmatch(l)
			macro, para = ".TP\n"+roffLine(roffInline(m[1])), []string{m[2]}
		case strings.HasPrefix(l, "- "):
			flush()
			macro, para = `.IP \(bu 2`, []string{l[2:]}
		case mdOrdered.MatchString(l):
			flush()
			m := mdOrdered.FindStringSubmatch(l)
			macro, para = ".IP "+m[1]+". 4", []string{m[2]}
		case strings.HasPrefix(l, "#"), strings.HasPrefix(l, "|"), strings.HasPrefix(l, ">"),
			strings.HasPrefix(l, "* "), strings.HasPrefix(l, "    ") && len(para) == 0:
			return "", fmt.Errorf("line %d: Markdown the man page cannot show: %q", n+2, l)
		default:
			if len(para) == 0 {
				macro = ".PP"
			}
			para = append(para, strings.TrimSpace(l))
		}
	}
	if fence {
		return "", fmt.Errorf("code block not closed")
	}
	flush()
	return b.String(), nil
}

// roffText escapes prose; characters beyond ASCII become \[uXXXX].
func roffText(s string) string {
	var b strings.Builder
	for _, r := range strings.ReplaceAll(s, `\`, `\e`) {
		if r > 127 {
			fmt.Fprintf(&b, `\[u%04X]`, r)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// roffCode escapes code: hyphens stay ASCII minus signs for copy and paste.
func roffCode(s string) string { return strings.ReplaceAll(roffText(s), "-", `\-`) }

// roffLine keeps a line from starting a request.
func roffLine(l string) string {
	if strings.HasPrefix(l, ".") || strings.HasPrefix(l, "'") {
		return `\&` + l
	}
	return l
}

// roffInline converts links, `code` and **bold**. A link to a guide page
// becomes its man page; other links show their URL.
func roffInline(s string) string {
	s = mdLink.ReplaceAllStringFunc(s, func(m string) string {
		sm := mdLink.FindStringSubmatch(m)
		target := sm[2]
		if slices.Contains(otherGuides, target) {
			return sm[1] + " <" + guideURL + target + ">"
		}
		if strings.HasSuffix(target, ".md") && !strings.Contains(target, "/") {
			name := "zfs-tierd"
			if target != overviewPage {
				name += "-" + strings.TrimSuffix(target, ".md")
			}
			return "**" + name + "**(8)"
		}
		return sm[1] + " <" + target + ">"
	})
	var b strings.Builder
	for i, part := range strings.Split(s, "`") {
		if i%2 == 1 {
			b.WriteString(`\fB` + roffCode(part) + `\fR`)
			continue
		}
		b.WriteString(mdBold.ReplaceAllStringFunc(roffText(part), func(m string) string {
			return `\fB` + strings.ReplaceAll(m[2:len(m)-2], "-", `\-`) + `\fR`
		}))
	}
	return b.String()
}

// Every --help is short: at most 20 lines of at most 80 columns,
// placeholders in upper case, 1–3 examples per command.
func TestHelpShape(t *testing.T) {
	texts := map[string]string{"zfs-tierd --help": usageText()}
	for _, c := range allCommands() {
		texts["zfs-tierd "+c.fullName()+" --help"] = c.helpText()
		if n := len(c.examples); n < 1 || n > 3 {
			t.Errorf("%s: %d examples, want 1–3", c.fullName(), n)
		}
	}
	placeholder := regexp.MustCompile(`<[a-z|]+>|\[[a-z]+[ .]`)
	for name, text := range texts {
		lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
		if len(lines) > 20 {
			t.Errorf("%s: %d lines, want at most 20:\n%s", name, len(lines), text)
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
