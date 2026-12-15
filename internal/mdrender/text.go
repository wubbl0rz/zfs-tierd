package mdrender

import (
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/yuin/goldmark/ast"
)

// Layout of the text, like man: headings at the left margin, the body
// indented.
const (
	bodyIndent = 4
	subIndent  = 2 // ### headings
	codeIndent = 4 // code blocks, relative to the text around them
)

// TextOptions control Text.
type TextOptions struct {
	// Width is the column paragraphs wrap at; 0 means 78.
	Width int
	// Overstrike marks bold as "c\bc" and underline as "_\bc", which
	// less and more show as bold and underlined. Only for a pager.
	Overstrike bool
}

type style uint8

const (
	bold style = 1 << iota
	underline
	code // never broken at its spaces
)

// span is a piece of inline text in one style; "\n" is a hard break.
type span struct {
	s  string
	st style
}

type textRenderer struct {
	src   []byte
	o     TextOptions
	b     strings.Builder
	blank bool // a blank line goes before the next block
}

// Text renders Markdown as plain text for a terminal: headings, wrapped
// paragraphs, indented lists and code blocks, links as their text (with
// the URL for absolute links). HTML comments are dropped.
func Text(md []byte, o TextOptions) (string, error) {
	if o.Width <= 0 {
		o.Width = 78
	}
	r := &textRenderer{src: md, o: o}
	for n := parse(md).FirstChild(); n != nil; n = n.NextSibling() {
		if err := r.block(n, bodyIndent, ""); err != nil {
			return "", err
		}
	}
	return r.b.String(), nil
}

// block renders n with its text at column indent; marker (a list
// marker) goes on its first line, to the left of indent.
func (r *textRenderer) block(n ast.Node, indent int, marker string) error {
	if isComment(n, r.src) {
		return nil
	}
	first := strings.Repeat(" ", max(indent-len(marker), 0)) + marker
	rest := strings.Repeat(" ", indent)
	switch n := n.(type) {
	case *ast.Heading:
		sp, err := r.inline(n)
		if err != nil {
			return err
		}
		for i := range sp {
			sp[i].st |= bold
		}
		switch n.Level {
		case 1:
			r.wrap(sp, "", "")
		case 2:
			for i := range sp {
				sp[i].s = strings.ToUpper(sp[i].s)
			}
			r.wrap(sp, "", "")
		case 3:
			pad := strings.Repeat(" ", subIndent)
			r.wrap(sp, pad, pad)
		default:
			return unsupported(n, r.src)
		}
	case *ast.Paragraph, *ast.TextBlock:
		sp, err := r.inline(n)
		if err != nil {
			return err
		}
		r.wrap(sp, first, rest)
	case *ast.FencedCodeBlock, *ast.CodeBlock:
		if marker != "" {
			r.line(first)
		}
		r.sep()
		pad := strings.Repeat(" ", indent+codeIndent)
		for _, l := range codeLines(n, r.src) {
			if l == "" {
				r.b.WriteString("\n")
			} else {
				r.b.WriteString(pad + l + "\n")
			}
		}
		r.blank = true
	case *ast.List:
		w := 2 // "- "
		if n.IsOrdered() {
			w = len(strconv.Itoa(n.Start+n.ChildCount()-1)) + 2
		}
		num := n.Start
		for item := n.FirstChild(); item != nil; item = item.NextSibling() {
			m := "- "
			if n.IsOrdered() {
				m = strconv.Itoa(num) + ". "
				m += strings.Repeat(" ", w-len(m))
				num++
			}
			for c := item.FirstChild(); c != nil; c = c.NextSibling() {
				if err := r.block(c, indent+w, m); err != nil {
					return err
				}
				m = ""
			}
			if n.IsTight {
				r.blank = false
			}
		}
		r.blank = true
	default:
		return unsupported(n, r.src)
	}
	return nil
}

// sep writes the blank line between blocks.
func (r *textRenderer) sep() {
	if r.blank && r.b.Len() > 0 {
		r.b.WriteString("\n")
	}
	r.blank = false
}

func (r *textRenderer) line(s string) {
	r.sep()
	r.b.WriteString(strings.TrimRight(s, " ") + "\n")
}

// inline flattens the inline children of n into spans.
func (r *textRenderer) inline(n ast.Node) ([]span, error) {
	var sp []span
	var walk func(n ast.Node, st style) error
	walk = func(n ast.Node, st style) error {
		for c := n.FirstChild(); c != nil; c = c.NextSibling() {
			switch c := c.(type) {
			case *ast.Text:
				sp = append(sp, span{textValue(c, r.src), st})
				switch {
				case c.HardLineBreak():
					sp = append(sp, span{"\n", st})
				case c.SoftLineBreak():
					sp = append(sp, span{" ", st})
				}
			case *ast.String:
				sp = append(sp, span{string(c.Value), st})
			case *ast.CodeSpan:
				sp = append(sp, span{codeSpanText(c, r.src), st | code})
			case *ast.Emphasis:
				e := underline
				if c.Level == 2 {
					e = bold
				}
				if err := walk(c, st|e); err != nil {
					return err
				}
			case *ast.Link:
				if err := walk(c, st); err != nil {
					return err
				}
				if d := string(c.Destination); hasScheme(d) {
					sp = append(sp, span{" (" + d + ")", st &^ (bold | underline)})
				}
			case *ast.AutoLink:
				sp = append(sp, span{string(c.URL(r.src)), st})
			case *ast.RawHTML:
				if !isComment(c, r.src) {
					return unsupported(c, r.src)
				}
			default:
				return unsupported(c, r.src)
			}
		}
		return nil
	}
	err := walk(n, 0)
	return sp, err
}

// piece is a part of a word in one style.
type piece struct {
	s  string
	st style
}

// wrap fills the spans into lines of at most Width columns: the first
// starts with first, the others with rest. Words longer than a line
// stay whole.
func (r *textRenderer) wrap(sp []span, first, rest string) {
	var words [][]piece // nil is a hard break
	var cur []piece
	end := func() {
		if len(cur) > 0 {
			words = append(words, cur)
			cur = nil
		}
	}
	for _, s := range sp {
		switch {
		case s.s == "\n":
			end()
			words = append(words, nil)
		case s.st&code != 0:
			cur = append(cur, piece{s.s, s.st})
		default:
			for i, w := range strings.Split(s.s, " ") {
				if i > 0 {
					end()
				}
				if w != "" {
					cur = append(cur, piece{w, s.st})
				}
			}
		}
	}
	end()

	r.sep()
	line, col := first, utf8.RuneCountInString(first)
	empty := true
	flush := func() {
		r.b.WriteString(strings.TrimRight(line, " ") + "\n")
		line, col, empty = rest, utf8.RuneCountInString(rest), true
	}
	for _, w := range words {
		if w == nil {
			flush()
			continue
		}
		n := 0
		for _, p := range w {
			n += utf8.RuneCountInString(p.s)
		}
		if !empty && col+1+n > r.o.Width {
			flush()
		}
		if !empty {
			line += " "
			col++
		}
		for _, p := range w {
			line += r.styled(p)
		}
		col += n
		empty = false
	}
	if !empty || line != rest {
		flush()
	}
	r.blank = true
}

// styled is p with overstrike for bold and underline, if enabled.
func (r *textRenderer) styled(p piece) string {
	if !r.o.Overstrike || p.st&(bold|underline) == 0 {
		return p.s
	}
	var b strings.Builder
	for _, c := range p.s {
		switch {
		case c == ' ':
			b.WriteRune(c)
		case p.st&bold != 0:
			b.WriteRune(c)
			b.WriteByte('\b')
			b.WriteRune(c)
		default:
			b.WriteString("_\b")
			b.WriteRune(c)
		}
	}
	return b.String()
}
