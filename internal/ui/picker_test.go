package ui

import (
	"slices"
	"strings"
	"testing"
)

func TestParseKeys(t *testing.T) {
	for in, want := range map[string][]Key{
		"\x1b[A":       {KeyUp},
		"\x1b[B":       {KeyDown},
		"\x1bOA":       {KeyUp},
		"\x1bOB":       {KeyDown},
		"jk":           {KeyDown, KeyUp},
		" a\r":         {KeyToggle, KeyAll, KeyEnter},
		"\n":           {KeyEnter},
		"q":            {KeyQuit},
		"\x1b":         {KeyQuit},
		"\x03":         {KeyQuit},
		"\x1b[B\x1b[B": {KeyDown, KeyDown},
		"\x1b[C":       nil, // right arrow: ignored
		"\x1b[5~":      nil, // page up: ignored
		"\x1b[1;5A":    nil, // ctrl-up: ignored
		"x\x1b[Cj":     {KeyDown},
	} {
		if got := ParseKeys([]byte(in)); !slices.Equal(got, want) {
			t.Errorf("%q: got %v, want %v", in, got, want)
		}
	}
}

func picker(n int) *Picker {
	p := &Picker{Title: "Pick", Columns: []string{"NAME", "NOTE"}}
	for i := range n {
		p.Items = append(p.Items, PickItem{Cells: []string{"item" + string(rune('a'+i)), ""}})
	}
	return p
}

func TestPickerKeys(t *testing.T) {
	p := picker(3)
	p.Handle(KeyUp) // stays at the top
	if p.Cursor != 0 {
		t.Fatal(p.Cursor)
	}
	for _, k := range []Key{KeyDown, KeyDown, KeyDown, KeyToggle} {
		p.Handle(k)
	}
	if p.Cursor != 2 || !slices.Equal(p.Selected(), []int{2}) {
		t.Fatalf("cursor %d selected %v", p.Cursor, p.Selected())
	}
	p.Handle(KeyAll)
	if !slices.Equal(p.Selected(), []int{0, 1, 2}) {
		t.Fatalf("all: %v", p.Selected())
	}
	p.Handle(KeyAll)
	if len(p.Selected()) != 0 {
		t.Fatalf("all again: %v", p.Selected())
	}
	p.Handle(KeyToggle)
	p.Handle(KeyToggle)
	if len(p.Selected()) != 0 {
		t.Fatalf("toggle twice: %v", p.Selected())
	}
	p.Handle(KeyToggle)
	p.Handle(KeyEnter)
	p.Handle(KeyToggle) // ignored after enter
	if !p.Done || p.Aborted || !slices.Equal(p.Selected(), []int{2}) {
		t.Fatalf("%+v", p)
	}

	q := picker(2)
	q.Handle(KeyQuit)
	q.Handle(KeyEnter)
	if !q.Aborted || q.Done {
		t.Fatalf("%+v", q)
	}
}

func TestPickerRender(t *testing.T) {
	p := &Picker{
		Title:   "Select datasets to tier",
		Columns: []string{"DATASET", "USED", "NOTE"},
		Items: []PickItem{
			{Cells: []string{"tank/data", "2.1T", ""}, Selected: true},
			{Cells: []string{"tank", "10.5T", "pool root"}},
		},
	}
	want := strings.Join([]string{
		"Select datasets to tier",
		"",
		"      DATASET    USED   NOTE",
		"> [x] tank/data  2.1T",
		"  [ ] tank       10.5T  pool root",
	}, "\n")
	if got := strings.Join(p.Render(80, 24, false), "\n"); got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
	p.Handle(KeyDown)
	got := p.Render(80, 24, true)
	if got[3] != "  [x] tank/data  2.1T" || got[4] != "\x1b[7m> [ ] tank       10.5T  pool root\x1b[0m" {
		t.Fatalf("cursor line: %q", got)
	}
	// Cut to the width, so lines never wrap.
	if got := p.Render(10, 24, false); got[4] != "> [ ] tank" {
		t.Fatalf("cut: %q", got)
	}
	p.Handle(KeyEnter)
	if got := p.Render(80, 24, true); got[4] != "  [ ] tank       10.5T  pool root" {
		t.Fatalf("done: %q", got)
	}
}

func TestPickerScroll(t *testing.T) {
	p := picker(10)
	// Height 8: 3 head lines, 1 line kept free, 4 items.
	lines := p.Render(80, 8, false)
	if len(lines) != 7 || lines[0] != "Pick  1/10" || !strings.HasSuffix(lines[3], "itema") || !strings.HasSuffix(lines[6], "itemd") {
		t.Fatalf("%q", lines)
	}
	for range 5 {
		p.Handle(KeyDown)
	}
	lines = p.Render(80, 8, false)
	if p.Top != 2 || !strings.HasPrefix(lines[6], "> [ ] itemf") || lines[0] != "Pick  6/10" {
		t.Fatalf("top %d %q", p.Top, lines)
	}
	for range 5 {
		p.Handle(KeyUp)
	}
	lines = p.Render(80, 8, false)
	if p.Top != 0 || !strings.HasPrefix(lines[3], "> [ ] itema") {
		t.Fatalf("top %d %q", p.Top, lines)
	}
	// A tiny terminal still shows the cursor line.
	p.Cursor = 9
	if lines := p.Render(80, 2, false); len(lines) != 4 || !strings.HasPrefix(lines[3], "> [ ] itemj") {
		t.Fatalf("%q", lines)
	}
	// Fits: no scrolling, no position.
	if lines := p.Render(80, 0, false); len(lines) != 13 || lines[0] != "Pick" {
		t.Fatalf("%q", lines)
	}
}

func TestPickerFooter(t *testing.T) {
	p := picker(10)
	p.Footer = []string{"f1", "f2", "f3", "f4", "f5"}
	// Fits: list, blank, footer.
	lines := p.Render(80, 0, false)
	if len(lines) != 3+10+6 || lines[13] != "" || lines[18] != "f5" {
		t.Fatalf("%q", lines)
	}
	// Height 14: 3 head + 1 free + footer 6 leaves 4 items.
	lines = p.Render(80, 14, false)
	if len(lines) != 13 || !strings.HasSuffix(lines[6], "itemd") || lines[12] != "f5" {
		t.Fatalf("%q", lines)
	}
	// Height 10: at least 3 items, the footer is shortened.
	lines = p.Render(80, 10, false)
	if len(lines) != 9 || !strings.HasSuffix(lines[5], "itemc") || lines[6] != "" || lines[7] != "f1" ||
		lines[8] != "  ... 4 more lines" {
		t.Fatalf("%q", lines)
	}
	// No room at all: footer dropped.
	if lines := p.Render(80, 6, false); len(lines) != 5 {
		t.Fatalf("%q", lines)
	}
}

// Info lines (tree members) cannot be selected, the cursor skips them,
// "a" ignores them and they are drawn indented below their item.
func TestPickerInfoLines(t *testing.T) {
	p := &Picker{Title: "Pick", Columns: []string{"NAME", "N"}, Items: []PickItem{
		{Cells: []string{"tank/a", "3"}, Selected: true},
		{Cells: []string{"tank/a/very-long-member-name"}, Info: true},
		{Cells: []string{"tank/a/m2"}, Info: true},
		{Cells: []string{"tank/b", "1"}},
		{Cells: []string{"tank/b/m"}, Info: true},
	}}
	want := []string{
		"Pick",
		"",
		"      NAME    N",
		"> [x] tank/a  3",
		"          tank/a/very-long-member-name",
		"          tank/a/m2",
		"  [ ] tank/b  1",
		"          tank/b/m",
	}
	if got := p.Render(0, 0, false); !slices.Equal(got, want) {
		t.Fatalf("render:\n%s", strings.Join(got, "\n"))
	}
	p.Handle(KeyDown)
	if p.Cursor != 3 {
		t.Fatalf("down: cursor %d, want 3", p.Cursor)
	}
	p.Handle(KeyDown) // nothing selectable below
	if p.Cursor != 3 {
		t.Fatalf("down at the end: cursor %d", p.Cursor)
	}
	p.Handle(KeyToggle)
	if !slices.Equal(p.Selected(), []int{0, 3}) {
		t.Fatalf("selected %v", p.Selected())
	}
	p.Handle(KeyAll) // all selected: clears, Info lines untouched
	if len(p.Selected()) != 0 || p.Items[1].Selected {
		t.Fatalf("all: %v", p.Selected())
	}
	p.Handle(KeyUp)
	if p.Cursor != 0 {
		t.Fatalf("up: cursor %d", p.Cursor)
	}

	// Scrolling: 3 rows; the cursor on tank/b brings its member into view,
	// the title counts selectable items only.
	p.Handle(KeyDown)
	got := p.Render(0, 3+3+1, false)
	want = []string{"Pick  2/2", "", "      NAME    N", "          tank/a/m2", "> [ ] tank/b  1", "          tank/b/m"}
	if !slices.Equal(got, want) {
		t.Fatalf("scrolled:\n%s", strings.Join(got, "\n"))
	}
	// A cursor on an Info line (set from outside) moves to a selectable one.
	p.Cursor = 1
	p.Render(0, 0, false)
	if p.Cursor != 3 {
		t.Fatalf("cursor on info line moved to %d", p.Cursor)
	}
}

// Headings start a section: drawn as is, never selected, skipped by the
// cursor, not counted for the column widths.
func TestPickerHeading(t *testing.T) {
	p := &Picker{Title: "Pick", Columns: []string{"NAME", "NOTE"}, Items: []PickItem{
		{Heading: true, Cells: []string{"first section, a long heading line"}},
		{Cells: []string{"a", ""}},
		{Heading: true, Cells: []string{""}},
		{Heading: true, Cells: []string{"second:"}},
		{Cells: []string{"b", "will set x"}},
	}}
	want := strings.Join([]string{"Pick", "", "      NAME  NOTE", "first section, a long heading line",
		"> [ ] a", "", "second:", "  [ ] b     will set x"}, "\n")
	if got := strings.Join(p.Render(0, 0, false), "\n"); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	p.Handle(KeyDown)
	if p.Cursor != 4 {
		t.Errorf("cursor %d", p.Cursor)
	}
	p.Handle(KeyAll)
	if got := p.Selected(); !slices.Equal(got, []int{1, 4}) {
		t.Errorf("selected %v", got)
	}
}
