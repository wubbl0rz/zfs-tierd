// Package mdrender renders the guide pages (CommonMark) as text for a
// terminal and as roff for the man pages. It knows the Markdown the guide
// pages use: headings, paragraphs, lists, fenced code blocks, code spans,
// emphasis, links and HTML comments (dropped). Anything else is an error,
// so that a guide page never shows up half rendered.
package mdrender

import (
	"fmt"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

func parse(src []byte) ast.Node {
	return goldmark.New().Parser().Parse(text.NewReader(src))
}

// textValue is the text of a Text node with escapes and entities resolved.
func textValue(t *ast.Text, src []byte) string {
	v := t.Segment.Value(src)
	if !t.IsRaw() {
		v = util.ResolveEntityNames(util.ResolveNumericReferences(util.UnescapePunctuations(v)))
	}
	s := string(v)
	if t.SoftLineBreak() || t.HardLineBreak() {
		s = strings.TrimRight(s, " ")
	}
	return s
}

// codeSpanText is the raw text of a code span.
func codeSpanText(n ast.Node, src []byte) string {
	var b strings.Builder
	for c := n.FirstChild(); c != nil; c = c.NextSibling() {
		switch c := c.(type) {
		case *ast.Text:
			b.Write(c.Segment.Value(src))
		case *ast.String:
			b.Write(c.Value)
		}
	}
	return b.String()
}

// codeLines are the lines of a code block, without line ends.
func codeLines(n ast.Node, src []byte) []string {
	var ls []string
	lines := n.Lines()
	for i := 0; i < lines.Len(); i++ {
		seg := lines.At(i)
		ls = append(ls, strings.TrimRight(string(seg.Value(src)), "\r\n"))
	}
	return ls
}

// isComment tells whether n is an HTML comment, such as the markers of
// the generated blocks.
func isComment(n ast.Node, src []byte) bool {
	switch n := n.(type) {
	case *ast.HTMLBlock:
		return n.HTMLBlockType == ast.HTMLBlockType2
	case *ast.RawHTML:
		var b strings.Builder
		for i := 0; i < n.Segments.Len(); i++ {
			seg := n.Segments.At(i)
			b.Write(seg.Value(src))
		}
		s := b.String()
		return strings.HasPrefix(s, "<!--") && strings.HasSuffix(s, "-->")
	}
	return false
}

// hasScheme tells whether a link target is a URL rather than a path
// relative to the page.
func hasScheme(dest string) bool {
	return strings.Contains(dest, "://") || strings.HasPrefix(dest, "mailto:")
}

// unsupported is the error for Markdown the renderers cannot show.
func unsupported(n ast.Node, src []byte) error {
	line := 1
	for p := n; p != nil; p = p.Parent() {
		if p.Type() == ast.TypeBlock && p.Lines().Len() > 0 {
			line += strings.Count(string(src[:p.Lines().At(0).Start]), "\n")
			break
		}
	}
	return fmt.Errorf("line %d: Markdown the guide renderer cannot show: %s", line, n.Kind())
}
