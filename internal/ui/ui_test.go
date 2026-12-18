package ui

import (
	"bytes"
	"testing"
	"time"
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

// Escape keeps text readable and writes every control character
// (terminal escapes, line breaks, C1) and invalid UTF-8 as an escape.
func TestEscape(t *testing.T) {
	for in, want := range map[string]string{
		"tank/data: not mounted":              "tank/data: not mounted",
		"größe \"q\"":                         "größe \"q\"",
		"x\x1b[2J\x1b]0;owned\a\nerror: fake": `x\x1b[2J\x1b]0;owned\a\nerror: fake`,
		"cr\rtab\tdel\x7f":                    "cr\\rtab\tdel\\x7f",
		"c1\u009b31m":                         `c1\u009b31m`,
		"bad\xff":                             `bad\xff`,
	} {
		if got := Escape(in); got != want {
			t.Errorf("Escape(%q) = %s, want %s", in, got, want)
		}
	}
}

// Without a terminal there is no progress line at all; on one it is cut
// to the terminal's width (a wrapped line cannot be cleared).
func TestProgressWidth(t *testing.T) {
	var out bytes.Buffer
	o := New(&out, &out, false, false, false)
	o.SetWidth(func() int { return 10 })
	o.Progress("[1/2] tank/data  1.0 / 2.0 GiB")
	o.Progress("")
	if out.Len() != 0 {
		t.Fatalf("no terminal: %q", out.String())
	}
	o = New(&out, &out, true, false, false)
	o.SetWidth(func() int { return 10 })
	o.Progress("[1/2] tank/data · total")
	if want := "[1/2] tan"; out.String() != want {
		t.Fatalf("got %q, want %q", out.String(), want)
	}
	if got := Cut("a·b·c", 3); got != "a·b" {
		t.Errorf("Cut by runes: %q", got)
	}
}

func TestWhen(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		t    time.Time
		want string
	}{
		{time.Date(2026, 12, 17, 2, 0, 0, 0, time.UTC), "Thu 17 Dec 02:00"},
		{time.Date(2027, 1, 7, 2, 0, 0, 0, time.UTC), "Thu 7 Jan 2027 02:00"},
		{time.Date(2025, 12, 31, 23, 59, 0, 0, time.UTC), "Wed 31 Dec 2025 23:59"},
	} {
		if got := WhenAt(c.t, now); got != c.want {
			t.Errorf("WhenAt(%v) = %q, want %q", c.t, got, c.want)
		}
	}
}

func TestUntil(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skip("no time zone data:", err)
	}
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		t    time.Time
		want string
	}{
		// --until 2026-12-31 expires at the start of 1 Jan.
		{time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), "through Thu 31 Dec"},
		{time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC), "through Fri 1 Jan 2027"},
		{time.Date(2026, 12, 20, 0, 0, 1, 0, time.UTC), "until Sun 20 Dec 00:00"},
		{time.Date(2026, 12, 20, 14, 30, 0, 0, time.UTC), "until Sun 20 Dec 14:30"},
		// 25 Oct 2026 is 25 hours long in Berlin (end of DST).
		{time.Date(2026, 10, 26, 0, 0, 0, 0, berlin), "through Sun 25 Oct"},
		{time.Date(2026, 10, 25, 0, 0, 0, 0, berlin).Add(24 * time.Hour), "until Sun 25 Oct 23:00"},
		{time.Date(2026, 3, 30, 0, 0, 0, 0, berlin), "through Sun 29 Mar"},
		// Midnight in Berlin is 23:00 in UTC: the location of t decides.
		{time.Date(2026, 12, 20, 0, 0, 0, 0, berlin).UTC(), "until Sat 19 Dec 23:00"},
	} {
		if got := Until(c.t, now); got != c.want {
			t.Errorf("Until(%v) = %q, want %q", c.t, got, c.want)
		}
	}
}

func TestDuration(t *testing.T) {
	for _, c := range []struct {
		d    time.Duration
		want string
	}{
		{0, "0s"},
		{41*time.Second + 400*time.Millisecond, "41s"},
		{2*time.Minute + 4*time.Second, "2m04s"},
		{59*time.Minute + 59*time.Second + 600*time.Millisecond, "1h00m"},
		{time.Hour + 12*time.Minute + 20*time.Second, "1h12m"},
		{24 * time.Hour, "24h00m"},
		{3*24*time.Hour + 4*time.Hour + 10*time.Minute, "3d04h"},
	} {
		if got := Duration(c.d); got != c.want {
			t.Errorf("Duration(%v) = %q, want %q", c.d, got, c.want)
		}
	}
}

func TestYesNo(t *testing.T) {
	if YesNo(true) != "yes" || YesNo(false) != "no" {
		t.Errorf("YesNo: %q, %q", YesNo(true), YesNo(false))
	}
}
