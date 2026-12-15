package mdrender

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/yuin/goldmark/ast"
)

// RoffOptions control Roff.
type RoffOptions struct {
	// Link maps a link target to a man page (shown as "name(8)") or to
	// the URL shown after the link text. Nil shows the target as it is.
	Link func(dest string) (man, url string)
}

// Roff renders Markdown as the body of a man page (man macros): "##"
// becomes .SH, "###" .SS; the "#" title is dropped, the caller writes
// .TH and NAME. A list item "`term`: text" becomes a tagged paragraph.
// Characters beyond ASCII become \[uXXXX].
func Roff(md []byte, o RoffOptions) (string, error) {
	r := &roffRenderer{src: md, o: o}
	for n := parse(md).FirstChild(); n != nil; n = n.NextSibling() {
		if err := r.block(n, ""); err != nil {
			return "", err
		}
	}
	return r.b.String(), nil
}

type roffRenderer struct {
	src []byte
	o   RoffOptions
	b   strings.Builder
}

// block renders n; macro starts its first paragraph (.PP if empty).
func (r *roffRenderer) block(n ast.Node, macro string) error {
	if isComment(n, r.src) {
		return nil
	}
	switch n := n.(type) {
	case *ast.Heading:
		s, err := r.inline(n)
		if err != nil {
			return err
		}
		switch n.Level {
		case 1:
		case 2:
			fmt.Fprintf(&r.b, ".SH %s\n", strings.ToUpper(s))
		case 3:
			fmt.Fprintf(&r.b, ".SS %s\n", s)
		default:
			return unsupported(n, r.src)
		}
	case *ast.Paragraph, *ast.TextBlock:
		if macro == "" {
			macro = ".PP"
		}
		s, err := r.inline(n)
		if err != nil {
			return err
		}
		r.b.WriteString(macro + "\n")
		r.lines(s)
	case *ast.FencedCodeBlock, *ast.CodeBlock:
		if macro != "" && macro != ".PP" {
			r.b.WriteString(macro + "\n")
		}
		r.b.WriteString(".PP\n.RS 4\n.nf\n")
		for _, l := range codeLines(n, r.src) {
			r.b.WriteString(roffLine(RoffCode(l)) + "\n")
		}
		r.b.WriteString(".fi\n.RE\n")
	case *ast.List:
		num := n.Start
		for item := n.FirstChild(); item != nil; item = item.NextSibling() {
			m, indent := `.IP \(bu 2`, 2
			if n.IsOrdered() {
				m, indent = ".IP "+strconv.Itoa(num)+". 4", 4
				num++
			}
			for c := item.FirstChild(); c != nil; c = c.NextSibling() {
				if t, ok := r.term(c); ok && c == item.FirstChild() && !n.IsOrdered() {
					// "`--flag`: text" is a term and its description.
					s, err := r.inline(c)
					if err != nil {
						return err
					}
					r.b.WriteString(".TP\n" + roffLine(t) + "\n")
					r.lines(strings.TrimPrefix(s, t+": "))
				} else if err := r.block(c, m); err != nil {
					return err
				}
				m = ".IP \"\" " + strconv.Itoa(indent)
			}
		}
	default:
		return unsupported(n, r.src)
	}
	return nil
}

// term returns the code span of a list item that starts "`term`: ".
func (r *roffRenderer) term(n ast.Node) (string, bool) {
	if _, ok := n.(*ast.Paragraph); !ok {
		if _, ok := n.(*ast.TextBlock); !ok {
			return "", false
		}
	}
	cs, ok := n.FirstChild().(*ast.CodeSpan)
	if !ok {
		return "", false
	}
	t, ok := cs.NextSibling().(*ast.Text)
	if !ok || !strings.HasPrefix(string(t.Segment.Value(r.src)), ": ") {
		return "", false
	}
	return `\fB` + RoffCode(codeSpanText(cs, r.src)) + `\fR`, true
}

// hardBreak marks a hard line break in inline text, a line of its own.
const hardBreak = "\x00br"

// lines writes inline text, keeping lines from starting a request.
func (r *roffRenderer) lines(s string) {
	for _, l := range strings.Split(s, "\n") {
		if l == hardBreak {
			r.b.WriteString(".br\n")
			continue
		}
		r.b.WriteString(roffLine(strings.TrimLeft(l, " ")) + "\n")
	}
}

// inline renders the inline children of n; soft line breaks stay line
// breaks of the source.
func (r *roffRenderer) inline(n ast.Node) (string, error) {
	var b strings.Builder
	for c := n.FirstChild(); c != nil; c = c.NextSibling() {
		switch c := c.(type) {
		case *ast.Text:
			b.WriteString(RoffText(textValue(c, r.src)))
			switch {
			case c.HardLineBreak():
				b.WriteString("\n" + hardBreak + "\n")
			case c.SoftLineBreak():
				b.WriteString("\n")
			}
		case *ast.String:
			b.WriteString(RoffText(string(c.Value)))
		case *ast.CodeSpan:
			b.WriteString(`\fB` + RoffCode(codeSpanText(c, r.src)) + `\fR`)
		case *ast.Emphasis:
			s, err := r.inline(c)
			if err != nil {
				return "", err
			}
			if c.Level == 2 {
				b.WriteString(`\fB` + strings.ReplaceAll(s, "-", `\-`) + `\fR`)
			} else {
				b.WriteString(`\fI` + s + `\fR`)
			}
		case *ast.Link:
			dest := string(c.Destination)
			man, url := "", dest
			if r.o.Link != nil {
				man, url = r.o.Link(dest)
			}
			if man != "" {
				b.WriteString(`\fB` + RoffCode(man) + `\fR(8)`)
				continue
			}
			s, err := r.inline(c)
			if err != nil {
				return "", err
			}
			b.WriteString(s + " <" + RoffText(url) + ">")
		case *ast.AutoLink:
			b.WriteString(RoffText(string(c.URL(r.src))))
		case *ast.RawHTML:
			if !isComment(c, r.src) {
				return "", unsupported(c, r.src)
			}
		default:
			return "", unsupported(c, r.src)
		}
	}
	return b.String(), nil
}

// RoffText escapes prose for roff; characters beyond ASCII become \[uXXXX].
func RoffText(s string) string {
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

// RoffCode escapes code for roff: hyphens stay ASCII minus signs for copy
// and paste.
func RoffCode(s string) string { return strings.ReplaceAll(RoffText(s), "-", `\-`) }

// roffLine keeps a line from starting a request.
func roffLine(l string) string {
	if strings.HasPrefix(l, ".") || strings.HasPrefix(l, "'") {
		return `\&` + l
	}
	return l
}
