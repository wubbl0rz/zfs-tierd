package ui

import (
	"bytes"
	"testing"
)

func TestTable(t *testing.T) {
	var out, errw bytes.Buffer
	o := New(&out, &errw, false, false, false)
	tb := o.NewTable(Col{Name: "DATASET", Width: 13}, Col{Name: "FILES", Right: true}, Col{Name: "STATUS"})
	tb.Row("tiertest/data", "3", "ready")
	tb.Row("tiertest/enc", "", "locked")
	want := "DATASET        FILES  STATUS\n" +
		"tiertest/data      3  ready\n" +
		"tiertest/enc       -  locked\n"
	if out.String() != want {
		t.Fatalf("got\n%q\nwant\n%q", out.String(), want)
	}
}

func TestRowsFit(t *testing.T) {
	var out bytes.Buffer
	o := New(&out, &out, false, false, false)
	o.NewTable(Col{Name: "A"}, Col{Name: "B"}).Rows([][]string{{"long-name", "x"}})
	if want := "A          B\nlong-name  x\n"; out.String() != want {
		t.Fatalf("got %q", out.String())
	}
}

func TestProgressAndLog(t *testing.T) {
	var out bytes.Buffer
	o := New(&out, &out, true, false, false)
	o.Progress("50%")
	o.LogWriter().Write([]byte("warning: x\n"))
	o.Println("row")
	o.Progress("")
	want := "50%\r\x1b[Kwarning: x\n50%\r\x1b[Krow\n50%\r\x1b[K"
	if out.String() != want {
		t.Fatalf("got %q", out.String())
	}
}

func TestSafe(t *testing.T) {
	for in, want := range map[string]string{
		"a.bin":                "a.bin",
		"größe.bin":            "größe.bin",
		"a\nIndirect blocks:":  `"a\nIndirect blocks:"`,
		"esc\x1b[31m":          `"esc\x1b[31m"`,
		"bad\xff":              `"bad\xff"`,
		"with space and \"q\"": "with space and \"q\"",
	} {
		if got := Safe(in); got != want {
			t.Errorf("Safe(%q) = %s, want %s", in, got, want)
		}
	}
}
