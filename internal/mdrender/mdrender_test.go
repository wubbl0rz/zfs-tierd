package mdrender

import (
	"strings"
	"testing"
)

const sample = "# tool cmd\n\n" +
	"<!-- BEGIN GENERATED synopsis: regenerate -->\n" +
	"## Synopsis\n\n```\ntool cmd [FLAGS]   # a very long line that is never wrapped, whatever the width is\n```\n" +
	"<!-- END GENERATED synopsis -->\n\n" +
	"## Description\n\n" +
	"`cmd` does **one thing** and *only* that. It is a long paragraph that\n" +
	"has to be wrapped at the width, see [check](check.md) and\n" +
	"[the site](https://example.org/x).\n\n" +
	"### Details\n\n" +
	"- `--yes`: do not ask\n" +
	"- a bullet whose text is long enough to wrap onto a second line with an\n  indent\n\n" +
	"1. first\n2. second\n"

func TestText(t *testing.T) {
	got, err := Text([]byte(sample), TextOptions{Width: 60})
	if err != nil {
		t.Fatal(err)
	}
	want := `tool cmd

SYNOPSIS

        tool cmd [FLAGS]   # a very long line that is never wrapped, whatever the width is

DESCRIPTION

    cmd does one thing and only that. It is a long paragraph
    that has to be wrapped at the width, see check and the
    site (https://example.org/x).

  Details

    - --yes: do not ask
    - a bullet whose text is long enough to wrap onto a
      second line with an indent

    1. first
    2. second
`
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

// Bold (headings, **) and underline (*) are overstrike only on request.
func TestTextOverstrike(t *testing.T) {
	md := []byte("## Name\n\nSome **bold** and *it* text.\n")
	got, err := Text(md, TextOptions{Overstrike: true})
	if err != nil {
		t.Fatal(err)
	}
	want := "N\bNA\bAM\bME\bE\n\n    Some b\bbo\bol\bld\bd and _\bi_\bt text.\n"
	if got != want {
		t.Errorf("overstrike: got %q, want %q", got, want)
	}
	got, err = Text(md, TextOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if want := "NAME\n\n    Some bold and it text.\n"; got != want {
		t.Errorf("plain: got %q, want %q", got, want)
	}
}

func TestTextLoose(t *testing.T) {
	got, err := Text([]byte("- one\n\n- two\n\n  more\n\nafter\n"), TextOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if want := "    - one\n\n    - two\n\n      more\n\n    after\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestRoff(t *testing.T) {
	link := func(dest string) (string, string) {
		if dest == "check.md" {
			return "tool-check", ""
		}
		return "", dest
	}
	got, err := Roff([]byte(sample+"\nÜber `a.b` \\\n.c\n"), RoffOptions{Link: link})
	if err != nil {
		t.Fatal(err)
	}
	want := `.SH SYNOPSIS
.PP
.RS 4
.nf
tool cmd [FLAGS]   # a very long line that is never wrapped, whatever the width is
.fi
.RE
.SH DESCRIPTION
.PP
\fBcmd\fR does \fBone thing\fR and \fIonly\fR that. It is a long paragraph that
has to be wrapped at the width, see \fBtool\-check\fR(8) and
the site <https://example.org/x>.
.SS Details
.TP
\fB\-\-yes\fR
do not ask
.IP \(bu 2
a bullet whose text is long enough to wrap onto a second line with an
indent
.IP 1. 4
first
.IP 2. 4
second
.PP
\[u00DC]ber \fBa.b\fR
.br
\&.c
`
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

// Markdown the renderers cannot show is an error, not a page half shown.
func TestUnsupported(t *testing.T) {
	for _, md := range []string{"> quote\n", "#### deep\n", "![img](x.png)\n", "a <b>tag</b>\n", "---\n"} {
		if _, err := Text([]byte(md), TextOptions{}); err == nil || !strings.Contains(err.Error(), "cannot show") {
			t.Errorf("Text(%q): %v", md, err)
		}
		if _, err := Roff([]byte(md), RoffOptions{}); err == nil || !strings.Contains(err.Error(), "cannot show") {
			t.Errorf("Roff(%q): %v", md, err)
		}
	}
}
