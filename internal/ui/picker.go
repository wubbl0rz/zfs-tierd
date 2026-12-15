package ui

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Key is a picker key press, decoded by ParseKeys.
type Key int

const (
	KeyNone Key = iota
	KeyUp
	KeyDown
	KeyToggle // space
	KeyAll    // a
	KeyEnter
	KeyQuit // q, Esc, Ctrl-C
)

// ParseKeys decodes the bytes of one terminal read. Arrow keys come as
// ESC [ A/B (normal mode) or ESC O A/B (application mode); a lone ESC
// quits. Other escape sequences and unknown bytes are dropped.
func ParseKeys(b []byte) []Key {
	var keys []Key
	for i := 0; i < len(b); i++ {
		switch c := b[i]; c {
		case 0x1b:
			if i+1 >= len(b) {
				keys = append(keys, KeyQuit)
				continue
			}
			switch b[i+1] {
			case 'O':
				// SS3: one final byte.
				if i+2 < len(b) {
					keys = append(keys, arrow(b[i+2]))
				}
				i += 2
			case '[':
				// CSI: parameter bytes, then a final byte 0x40-0x7e.
				j := i + 2
				for j < len(b) && (b[j] < 0x40 || b[j] > 0x7e) {
					j++
				}
				if j < len(b) && j == i+2 {
					keys = append(keys, arrow(b[j]))
				}
				i = j
			case 0x1b:
				keys = append(keys, KeyQuit) // ESC ESC
				i++
			default:
				keys = append(keys, KeyQuit) // Esc, then a key in the same read
			}
		case 'k':
			keys = append(keys, KeyUp)
		case 'j':
			keys = append(keys, KeyDown)
		case ' ':
			keys = append(keys, KeyToggle)
		case 'a', 'A':
			keys = append(keys, KeyAll)
		case '\r', '\n':
			keys = append(keys, KeyEnter)
		case 'q', 'Q', 0x03:
			keys = append(keys, KeyQuit)
		}
	}
	out := keys[:0]
	for _, k := range keys {
		if k != KeyNone {
			out = append(out, k)
		}
	}
	return out
}

func arrow(c byte) Key {
	switch c {
	case 'A':
		return KeyUp
	case 'B':
		return KeyDown
	}
	return KeyNone
}

// PickItem is one line of a Picker.
type PickItem struct {
	Cells    []string // one per column; the last column is never padded
	Selected bool
	// Info marks a line that cannot be selected (e.g. a member of the
	// dataset above): drawn indented and dimmed, only its first cell, not
	// counted for the column widths; the cursor skips it.
	Info bool
	// Heading marks a section heading: its first cell drawn as is (empty:
	// a blank line), not selectable, not counted for the column widths.
	Heading bool
}

// fixed reports whether the item cannot be selected.
func (it PickItem) fixed() bool { return it.Info || it.Heading }

// Picker is a checklist: the pure model behind the interactive picker
// (no terminal access, see RunPicker).
type Picker struct {
	Title   string
	Columns []string // single-word headers
	Items   []PickItem
	Cursor  int
	Top     int      // first visible item when the list scrolls
	Done    bool     // confirmed with enter
	Aborted bool     // q, Esc or Ctrl-C
	Footer  []string // shown below the list after a blank line
}

// step returns the next selectable item from i in direction d (+1/-1),
// or i if there is none.
func (p *Picker) step(i, d int) int {
	for j := i + d; j >= 0 && j < len(p.Items); j += d {
		if !p.Items[j].fixed() {
			return j
		}
	}
	return i
}

// fixCursor moves the cursor off an Info or Heading line (to the next
// selectable one, else the previous).
func (p *Picker) fixCursor() {
	if p.Cursor < 0 || p.Cursor >= len(p.Items) || !p.Items[p.Cursor].fixed() {
		return
	}
	if j := p.step(p.Cursor, 1); j != p.Cursor {
		p.Cursor = j
		return
	}
	p.Cursor = p.step(p.Cursor, -1)
}

// Handle applies one key.
func (p *Picker) Handle(k Key) {
	if p.Done || p.Aborted {
		return
	}
	p.fixCursor()
	switch k {
	case KeyUp:
		p.Cursor = p.step(p.Cursor, -1)
	case KeyDown:
		p.Cursor = p.step(p.Cursor, 1)
	case KeyToggle:
		if p.Cursor < len(p.Items) && !p.Items[p.Cursor].fixed() {
			p.Items[p.Cursor].Selected = !p.Items[p.Cursor].Selected
		}
	case KeyAll:
		// Select all unless all are selected already, then clear all.
		all := true
		for _, it := range p.Items {
			all = all && (it.Selected || it.fixed())
		}
		for i := range p.Items {
			if !p.Items[i].fixed() {
				p.Items[i].Selected = !all
			}
		}
	case KeyEnter:
		p.Done = true
	case KeyQuit:
		p.Aborted = true
	}
}

// Selected returns the indexes of the selected items.
func (p *Picker) Selected() []int {
	var idx []int
	for i, it := range p.Items {
		if it.Selected && !it.fixed() {
			idx = append(idx, i)
		}
	}
	return idx
}

// headLines is the number of lines above the list: title, blank,
// column header.
const headLines = 3

// Render returns the picker as lines for a terminal of width x height
// (0: unlimited). It scrolls (updates Top) so the cursor stays visible
// and keeps one terminal line free, so printing never scrolls the
// screen. Lines are cut to width, as wrapped lines would break the
// in-place redraw. With color the cursor line is shown in reverse video.
// Once Done, the cursor marker is no longer drawn. A footer that does
// not fit next to at least 3 items is shortened.
func (p *Picker) Render(width, height int, color bool) []string {
	p.fixCursor()
	var foot []string
	if len(p.Footer) > 0 {
		foot = append([]string{""}, p.Footer...)
	}
	rows := len(p.Items)
	if height > 0 {
		room := height - headLines - 1 - min(rows, 3)
		if len(foot) > room {
			if room < 2 {
				foot = nil
			} else {
				k := room - 1
				foot = append(foot[:k:k], fmt.Sprintf("  ... %d more lines", len(foot)-k))
			}
		}
		rows = min(rows, max(height-headLines-1-len(foot), 1))
	}
	if p.Cursor < p.Top {
		p.Top = p.Cursor
	}
	if p.Cursor >= p.Top+rows {
		p.Top = p.Cursor - rows + 1
	}
	// Bring the Info lines of the cursor item into view as far as they
	// fit, without scrolling the cursor out.
	end := p.Cursor
	for end+1 < len(p.Items) && p.Items[end+1].Info {
		end++
	}
	if end >= p.Top+rows {
		p.Top = min(end-rows+1, p.Cursor)
	}
	p.Top = max(min(p.Top, len(p.Items)-rows), 0)

	widths := make([]int, len(p.Columns))
	for i, c := range p.Columns {
		widths[i] = utf8.RuneCountInString(c)
	}
	for _, it := range p.Items {
		if it.fixed() {
			continue
		}
		for i, c := range it.Cells {
			if i < len(widths) {
				widths[i] = max(widths[i], utf8.RuneCountInString(c))
			}
		}
	}
	row := func(prefix string, cells []string) string {
		var b strings.Builder
		b.WriteString(prefix)
		for i := range widths {
			c := ""
			if i < len(cells) {
				c = cells[i]
			}
			if i > 0 {
				b.WriteString("  ")
			}
			b.WriteString(c)
			if i < len(widths)-1 {
				b.WriteString(strings.Repeat(" ", widths[i]-utf8.RuneCountInString(c)))
			}
		}
		return strings.TrimRight(b.String(), " ")
	}

	title := p.Title
	if rows < len(p.Items) {
		pos, n := 0, 0
		for i, it := range p.Items {
			if !it.fixed() {
				n++
				if i <= p.Cursor {
					pos = n
				}
			}
		}
		title += "  " + strconv.Itoa(pos) + "/" + strconv.Itoa(n)
	}
	lines := []string{cut(title, width), "", cut(row("      ", p.Columns), width)}
	for i := p.Top; i < p.Top+rows; i++ {
		it := p.Items[i]
		if it.Heading {
			l := ""
			if len(it.Cells) > 0 {
				l = cut(it.Cells[0], width)
			}
			lines = append(lines, l)
			continue
		}
		if it.Info {
			l := ""
			if len(it.Cells) > 0 {
				l = cut("          "+it.Cells[0], width)
			}
			if color {
				l = "\x1b[2m" + l + reset
			}
			lines = append(lines, l)
			continue
		}
		mark, box := "  ", "[ ] "
		if i == p.Cursor && !p.Done {
			mark = "> "
		}
		if it.Selected {
			box = "[x] "
		}
		l := cut(row(mark+box, it.Cells), width)
		if i == p.Cursor && !p.Done && color {
			l = "\x1b[7m" + l + reset
		}
		lines = append(lines, l)
	}
	for _, l := range foot {
		lines = append(lines, cut(l, width))
	}
	return lines
}

// cut shortens s to width runes (0: unlimited).
func cut(s string, width int) string {
	if width <= 0 || utf8.RuneCountInString(s) <= width {
		return s
	}
	return string([]rune(s)[:width])
}
