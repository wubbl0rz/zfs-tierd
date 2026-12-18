package zfs_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	. "zfs-tierd/internal/zfs"
	"zfs-tierd/internal/zfs/zfstest"
)

func readTestdata(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestParseVersions(t *testing.T) {
	vs, err := ParseVersions(string(readTestdata(t, "zfs-version.txt")))
	if err != nil {
		t.Fatal(err)
	}
	if vs.Userland.String() != "2.4.1" || vs.Kmod.String() != "2.4.1" {
		t.Fatalf("got %v / %v", vs.Userland, vs.Kmod)
	}
	if !vs.Kmod.AtLeast(2, 4) || vs.Kmod.AtLeast(2, 5) {
		t.Fatal("AtLeast wrong")
	}
	pve, err := ParseVersions("zfs-2.4.1-pve1\nzfs-kmod-2.4.1-pve1\n")
	if err != nil || pve.Kmod.String() != "2.4.1" {
		t.Fatalf("proxmox format: %v %v", pve, err)
	}
	if _, err := ParseVersions("zfs-2.4.1\n"); err == nil {
		t.Fatal("missing kmod line accepted")
	}
}

func TestJournal(t *testing.T) {
	j, err := ParseJournal("1048576,local")
	if err != nil || j != (Journal{1048576, SourceLocal}) {
		t.Fatalf("got %+v, %v", j, err)
	}
	if j.String() != "1048576,local" {
		t.Fatal(j.String())
	}
	for _, bad := range []string{"", "-", "1M,local", "1048576", "1048576,temporary"} {
		if _, err := ParseJournal(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestParseSource(t *testing.T) {
	for in, want := range map[string]Source{
		"local": SourceLocal, "default": SourceDefault, "received": SourceReceived,
		"inherited from tank/data": SourceInherited,
	} {
		if got, err := ParseSource(in); err != nil || got != want {
			t.Errorf("%q: got %q, %v", in, got, err)
		}
	}
	if _, err := ParseSource("-"); err == nil {
		t.Error("- accepted")
	}
}

func TestOpenCloseWindow(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		value, source string
		journal       string
		restore       string
	}{
		{"1048576", "local", "1048576,local", "zfs set special_small_blocks=1048576 tank/data"},
		{"1048576", "inherited from tank", "1048576,inherited", "zfs inherit special_small_blocks tank/data"},
		{"0", "default", "0,default", "zfs inherit special_small_blocks tank/data"},
		{"131072", "received", "131072,received", "zfs inherit -S special_small_blocks tank/data"},
	} {
		f := zfstest.New(t)
		f.On("zfs get -H -p -o value,source zfs-tierd:window tank/data", "-\t-\n")
		f.On("zfs get -H -p -o value,source special_small_blocks tank/data", tc.value+"\t"+tc.source+"\n")
		open := "zfs set zfs-tierd:window=" + tc.journal + " special_small_blocks=0 tank/data"
		f.On(open, "")
		f.On(tc.restore, "")
		f.On("zfs inherit zfs-tierd:window tank/data", "")
		c := &Client{R: f}
		j, err := c.OpenWindow(ctx, "tank/data")
		if err != nil {
			t.Fatalf("%s: %v", tc.source, err)
		}
		// The window's value: restored from the journal.
		f.On("zfs get -H -p -o value,source special_small_blocks tank/data", "0\tlocal\n")
		if kept, err := c.CloseWindow(ctx, "tank/data", j); err != nil || kept != nil {
			t.Fatal(kept, err)
		}
		want := []string{f.Calls[0], f.Calls[1], open, f.Calls[1], tc.restore, "zfs inherit zfs-tierd:window tank/data"}
		if !reflect.DeepEqual(f.Calls, want) {
			t.Fatalf("%s: calls\n%s", tc.source, strings.Join(f.Calls, "\n"))
		}
	}
}

// A special_small_blocks value set (or inherited) while the window was
// open is kept; only the journal goes. A local 0 is the window's own
// value and gets restored (ambiguous).
func TestCloseWindowKeepsUserChange(t *testing.T) {
	ctx := context.Background()
	j := Journal{Value: 1 << 20, Source: SourceLocal}
	for _, tc := range []struct {
		now  string
		kept bool
	}{
		{"131072\tlocal", true},
		{"0\tdefault", true},
		{"0\tinherited from tank", true},
		{"1048576\treceived", true},
		{"1048576\tinherited from tank", true},
		{"0\tlocal", false},
	} {
		f := zfstest.New(t)
		f.On("zfs get -H -p -o value,source special_small_blocks tank/data", tc.now+"\n")
		f.On("zfs set special_small_blocks=1048576 tank/data", "")
		f.On("zfs inherit zfs-tierd:window tank/data", "")
		kept, err := (&Client{R: f}).CloseWindow(ctx, "tank/data", j)
		if err != nil || (kept != nil) != tc.kept {
			t.Errorf("%q: kept %v, err %v", tc.now, kept, err)
			continue
		}
		restored := slices.Contains(f.Calls, "zfs set special_small_blocks=1048576 tank/data")
		if restored == tc.kept || f.Calls[len(f.Calls)-1] != "zfs inherit zfs-tierd:window tank/data" {
			t.Errorf("%q: calls %q", tc.now, f.Calls)
		}
		if tc.kept {
			if v, src, _ := strings.Cut(tc.now, "\t"); kept.Value != v || kept.Source != src {
				t.Errorf("%q: kept %+v", tc.now, kept)
			}
		}
	}
	// Cannot read the value: nothing is changed, the window stays.
	f := zfstest.New(t)
	f.Fail("zfs get -H -p -o value,source special_small_blocks tank/data", "pool I/O is currently suspended")
	if _, err := (&Client{R: f}).CloseWindow(ctx, "tank/data", j); err == nil || len(f.Calls) != 1 {
		t.Errorf("unreadable: %v, calls %q", err, f.Calls)
	}
}

// A value that already is the journal's (an earlier close restored it,
// only removing the journal failed) is no user change: nothing is
// restored, nothing is kept, only the journal goes.
func TestCloseWindowAlreadyRestored(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		journal Journal
		now     string
		kept    bool
	}{
		{Journal{1 << 20, SourceLocal}, "1048576\tlocal", false},
		{Journal{1 << 20, SourceLocal}, "131072\tlocal", true},
		{Journal{1 << 20, SourceLocal}, "1048576\tinherited from tank", true},
		{Journal{1 << 20, SourceLocal}, "1048576\treceived", true},
		{Journal{1 << 20, SourceInherited}, "1048576\tinherited from tank", false},
		{Journal{1 << 20, SourceInherited}, "0\tdefault", false},
		{Journal{0, SourceDefault}, "0\tdefault", false},
		{Journal{0, SourceDefault}, "131072\tinherited from tank", false},
		{Journal{0, SourceDefault}, "131072\tlocal", true},
		{Journal{0, SourceDefault}, "131072\treceived", true},
		{Journal{131072, SourceReceived}, "131072\treceived", false},
		{Journal{131072, SourceReceived}, "131072\tlocal", true},
		{Journal{131072, SourceReceived}, "0\tdefault", true},
	} {
		f := zfstest.New(t)
		f.On("zfs get -H -p -o value,source special_small_blocks tank/data", tc.now+"\n")
		f.On("zfs inherit zfs-tierd:window tank/data", "")
		kept, err := (&Client{R: f}).CloseWindow(ctx, "tank/data", tc.journal)
		if err != nil || (kept != nil) != tc.kept {
			t.Errorf("%s / %q: kept %v, err %v", tc.journal, tc.now, kept, err)
		}
		// Unknown commands fail the fake: no restore was run.
		want := []string{"zfs get -H -p -o value,source special_small_blocks tank/data", "zfs inherit zfs-tierd:window tank/data"}
		if !reflect.DeepEqual(f.Calls, want) {
			t.Errorf("%s / %q: calls %q", tc.journal, tc.now, f.Calls)
		}
	}
}

// Only the journal removal fails: the error says so (ErrJournalNotRemoved),
// so the mover does not claim new writes go to the HDDs; a failed restore
// does not wrap it.
func TestCloseWindowJournalNotRemoved(t *testing.T) {
	ctx := context.Background()
	j := Journal{Value: 1 << 20, Source: SourceLocal}
	f := zfstest.New(t)
	f.On("zfs get -H -p -o value,source special_small_blocks tank/data", "0\tlocal\n")
	f.On("zfs set special_small_blocks=1048576 tank/data", "")
	f.Fail("zfs inherit zfs-tierd:window tank/data", "zfs: not found")
	_, err := (&Client{R: f}).CloseWindow(ctx, "tank/data", j)
	if !errors.Is(err, ErrJournalNotRemoved) || !strings.Contains(err.Error(), "tank/data: remove journal: ") {
		t.Fatalf("journal removal: %v", err)
	}
	f = zfstest.New(t)
	f.On("zfs get -H -p -o value,source special_small_blocks tank/data", "0\tlocal\n")
	f.Fail("zfs set special_small_blocks=1048576 tank/data", "zfs: not found")
	_, err = (&Client{R: f}).CloseWindow(ctx, "tank/data", j)
	if err == nil || errors.Is(err, ErrJournalNotRemoved) {
		t.Fatalf("restore: %v", err)
	}
	// The recover loop afterwards: the value is the journal's, so no
	// "kept" warning, only the journal goes.
	f = zfstest.New(t)
	f.OnWindows("tank/data\t1048576,local\n")
	f.On("zfs get -H -p -o value,source special_small_blocks tank/data", "1048576\tlocal\n")
	f.On("zfs inherit zfs-tierd:window tank/data", "")
	var buf bytes.Buffer
	n, err := (&Client{R: f}).Recover(ctx, slog.New(slog.NewTextHandler(&buf, nil)), nil, nil)
	if n != 1 || err != nil || strings.Contains(buf.String(), "kept") || !strings.Contains(buf.String(), "closed window left open by a crash") {
		t.Fatalf("recover: n=%d err=%v log %s", n, err, buf.String())
	}
}

// Recover keeps a changed value too, with a warning instead of "closed
// window left open by a crash".
func TestRecoverKeepsUserChange(t *testing.T) {
	f := zfstest.New(t)
	f.OnWindows("tank/a\t1048576,local\n")
	f.On("zfs get -H -p -o value,source special_small_blocks tank/a", "131072\tlocal\n")
	f.On("zfs inherit zfs-tierd:window tank/a", "")
	var buf bytes.Buffer
	n, err := (&Client{R: f}).Recover(context.Background(), slog.New(slog.NewTextHandler(&buf, nil)), nil, nil)
	if n != 1 || err != nil {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if !strings.Contains(buf.String(), `level=WARN msg="`+KeptMsg+`" dataset=tank/a special_small_blocks=131072 source=local journal=1048576,local`) ||
		strings.Contains(buf.String(), "closed window left open by a crash") {
		t.Errorf("log:\n%s", buf.String())
	}
}

func TestOpenWindowRefusesSecond(t *testing.T) {
	f := zfstest.New(t)
	f.On("zfs get -H -p -o value,source zfs-tierd:window tank/data", "1048576,local\tlocal\n")
	if _, err := (&Client{R: f}).OpenWindow(context.Background(), "tank/data"); err == nil {
		t.Fatal("second window opened")
	}
}

func TestRecover(t *testing.T) {
	f := zfstest.New(t)
	f.OnWindows("tank/a\t1048576,local\ntank/b\tgarbage\ntank/c\t0,inherited\n")
	f.On("zfs get -H -p -o value,source special_small_blocks tank/a", "0\tlocal\n")
	f.On("zfs get -H -p -o value,source special_small_blocks tank/c", "0\tlocal\n")
	f.On("zfs set special_small_blocks=1048576 tank/a", "")
	f.On("zfs inherit zfs-tierd:window tank/a", "")
	f.On("zfs inherit special_small_blocks tank/c", "")
	f.On("zfs inherit zfs-tierd:window tank/c", "")
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	n, err := (&Client{R: f}).Recover(context.Background(), log, nil, nil)
	// tank/b has an unreadable journal: left alone and reported, not an
	// error of the recovery; others still closed. Without a config
	// (--all) nothing says it is a configured dataset: a WARN whose fix
	// only removes the journal.
	if n != 2 || err != nil {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if !strings.Contains(buf.String(), `level=WARN msg="`+ForeignWindowMsg+`" dataset=tank/b journal=garbage fix="zfs inherit zfs-tierd:window tank/b"`+"\n") {
		t.Errorf("log:\n%s", buf.String())
	}
	for _, c := range f.Calls {
		if strings.HasSuffix(c, " tank/b") && !strings.HasPrefix(c, "zfs get") {
			t.Fatalf("touched tank/b: %s", c)
		}
	}
}

// An invalid journal: on a configured dataset (zfs-tierd opens windows
// only there) an ERROR with the hand fix; on a tree member a WARN whose
// fix only removes it (no value pinned on a member).
func TestRecoverInvalidJournal(t *testing.T) {
	f := zfstest.New(t)
	f.OnWindows("tank/b\tgarbage\ntank/b/m\tgarbage\n")
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	res, err := (&Client{R: f}).RecoverWindows(context.Background(), log, NewScope([]string{"tank/b"}))
	if err != nil || len(res.Closed) != 0 || len(res.Unclosed) != 2 || res.Errors() != 1 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	LogUnclosed(log, res.Unclosed, nil)
	for _, want := range []string{
		`level=ERROR msg="` + InvalidJournalMsg + `" dataset=tank/b journal=garbage fix="zfs get special_small_blocks tank/b   # value before the window" fix="zfs set special_small_blocks=VALUE tank/b" fix="zfs inherit zfs-tierd:window tank/b"`,
		`level=WARN msg="` + ForeignWindowMsg + `" dataset=tank/b/m journal=garbage fix="zfs inherit zfs-tierd:window tank/b/m"` + "\n",
	} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("log:\n%s\nwant %s", buf.String(), want)
		}
	}
}

// Only windows of the configured datasets are closed; other windows on
// their pools are reported with the fix, windows on other pools counted.
func TestRecoverScope(t *testing.T) {
	f := zfstest.New(t)
	f.OnWindows("tank/a\t1048576,local\ntank/a/c\t0,inherited\ntank/foreign\t16777216,local\ntank/ab\t0,default\n" +
		"other/x\t1048576,local\nother\t0,default\n")
	f.On("zfs get -H -p -o value,source special_small_blocks tank/a", "0\tlocal\n")
	f.On("zfs set special_small_blocks=1048576 tank/a", "")
	f.On("zfs inherit zfs-tierd:window tank/a", "")
	// Below a configured dataset: part of its tree, closed.
	f.On("zfs get -H -p -o value,source special_small_blocks tank/a/c", "0\tlocal\n")
	f.On("zfs inherit special_small_blocks tank/a/c", "")
	f.On("zfs inherit zfs-tierd:window tank/a/c", "")
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	sc := NewScope([]string{"tank/a", "tank/b"})
	res, err := (&Client{R: f}).RecoverWindows(context.Background(), log, sc)
	if err != nil || len(res.Closed) != 2 || res.Closed[0].Dataset != "tank/a" || res.Closed[1].Dataset != "tank/a/c" ||
		len(res.Unclosed) != 4 || res.Unclosed[0].Dataset != "tank/foreign" || res.Unclosed[1].Dataset != "tank/ab" ||
		res.Unclosed[2].Dataset != "other/x" || res.Unclosed[3].Dataset != "other" || !res.Unclosed[2].OtherPool ||
		res.Unclosed[0].OtherPool || res.Unclosed[0].Invalid() || res.Errors() != 0 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	for _, c := range f.Calls {
		if (strings.Contains(c, "other") || strings.Contains(c, "foreign") || strings.HasSuffix(c, "tank/ab")) && !strings.HasPrefix(c, "zfs get") {
			t.Fatalf("touched a window outside the scope: %s", c)
		}
	}
	// Anyone allowed to set user properties can write these: a WARN
	// whose fix only removes the journal, never recover --all or a
	// value from the journal.
	buf.Reset()
	LogUnclosed(log, res.Unclosed, nil)
	for _, ds := range []string{"tank/foreign", "tank/ab", "other/x", "other"} {
		if want := `level=WARN msg="` + ForeignWindowMsg + `" dataset=` + ds + ` journal=`; !strings.Contains(buf.String(), want) {
			t.Errorf("log:\n%s\nwant %s", buf.String(), want)
		}
		if want := `fix="zfs inherit zfs-tierd:window ` + ds + `"` + "\n"; !strings.Contains(buf.String(), want) {
			t.Errorf("log:\n%s\nwant %s", buf.String(), want)
		}
	}
	if strings.Contains(buf.String(), "ERROR") || strings.Contains(buf.String(), "recover --all") ||
		strings.Contains(buf.String(), "zfs set") {
		t.Errorf("log:\n%s", buf.String())
	}

	// Windows of an unfinished night (dataset GUID): a configured
	// dataset renamed (tank/foreign) or its pool imported under another
	// name (other/x): an ERROR with recover --all, the command that
	// closes them.
	f.On("zfs get -H -p -o name,value guid tank/foreign tank/ab other/x other",
		"tank/foreign\t11\ntank/ab\t12\nother/x\t13\nother\t14\n")
	sc.Owned = func() map[uint64]bool { return map[uint64]bool{11: true, 13: true} }
	res, err = (&Client{R: f}).RecoverWindows(context.Background(), log, sc)
	if err != nil || len(res.Unclosed) != 4 || !res.Unclosed[0].Ours || res.Unclosed[1].Ours || !res.Unclosed[2].Ours ||
		res.Unclosed[3].Ours || res.Errors() != 2 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	buf.Reset()
	LogUnclosed(log, res.Unclosed, nil)
	for _, want := range []string{
		`level=ERROR msg="` + OutsideWindowMsg + `" dataset=tank/foreign journal=16777216,local fix="zfs-tierd recover --all"`,
		`level=WARN msg="` + ForeignWindowMsg + `" dataset=tank/ab journal=0,default fix="zfs inherit zfs-tierd:window tank/ab"`,
		`level=ERROR msg="` + OtherPoolWindowMsg + `" dataset=other/x journal=1048576,local fix="zfs-tierd recover --all"`,
	} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("log:\n%s\nwant %s", buf.String(), want)
		}
	}
	if PoolOf("tank/a/b") != "tank" || PoolOf("tank") != "tank" {
		t.Error("PoolOf")
	}
	// A recover loop logs an unclosed window once, again when it changed.
	var rep Reported
	buf.Reset()
	LogUnclosed(log, res.Unclosed[:1], &rep)
	LogUnclosed(log, res.Unclosed[:1], &rep)
	if n := strings.Count(buf.String(), "tank/foreign journal"); n != 1 {
		t.Errorf("logged %d times:\n%s", n, buf.String())
	}
	changed := []Unclosed{{OpenWindow: OpenWindow{Dataset: "tank/foreign", Raw: "0,local"}}}
	LogUnclosed(log, changed, &rep)
	if !strings.Contains(buf.String(), "journal=0,local") {
		t.Errorf("changed journal not logged:\n%s", buf.String())
	}
}

// A user allowed to set user properties
// puts a tab and newline into a journal to forge the line of another
// dataset ("tank/victim\t16777216,local"), or a tab to make the listing
// fail. Recovery reads names only and every journal on its own: the
// victim is never touched, the real window is still closed, the forged
// journal is reported.
func TestRecoverInjectedJournal(t *testing.T) {
	for _, raw := range []string{
		"0,default\ntank/victim\t16777216,local",
		"x\ty",
		"0,default\n",
		"1048576,local\tlocal\ntank/victim\t16777216,local",
	} {
		f := zfstest.New(t)
		// zfs get -H -o name lists only the names, one per line.
		f.On(zfstest.WindowsCmd, "tank/evil\ntank/data\n")
		f.On("zfs get -H -p -o value,source zfs-tierd:window tank/evil", raw+"\tlocal\n")
		f.On("zfs get -H -p -o value,source zfs-tierd:window tank/data", "1048576,local\tlocal\n")
		f.On("zfs get -H -p -o value,source special_small_blocks tank/data", "0\tlocal\n")
		f.On("zfs set special_small_blocks=1048576 tank/data", "")
		f.On("zfs inherit zfs-tierd:window tank/data", "")
		for _, scope := range []*Scope{NewScope([]string{"tank/data"}), nil} {
			f.Calls = nil
			var buf bytes.Buffer
			log := slog.New(slog.NewTextHandler(&buf, nil))
			res, err := (&Client{R: f}).RecoverWindows(context.Background(), log, scope)
			if err != nil || len(res.Closed) != 1 || res.Closed[0].Dataset != "tank/data" ||
				len(res.Unclosed) != 1 || res.Unclosed[0].Dataset != "tank/evil" || res.Unclosed[0].Raw != raw ||
				res.Unclosed[0].Inside != (scope == nil) || res.Unclosed[0].Error() {
				t.Fatalf("%q scope %v: res=%+v err=%v", raw, scope, res, err)
			}
			for _, c := range f.Calls {
				if strings.Contains(c, "victim") || (strings.Contains(c, "tank/evil") && !strings.HasPrefix(c, "zfs get")) {
					t.Fatalf("%q: %s", raw, c)
				}
			}
		}
	}
}

// The journal is parsed strictly: anyone allowed to set user properties
// can write it.
func TestJournalStrict(t *testing.T) {
	for _, ok := range []string{"0,default", "16777216,local", "131072,received", "3000,inherited"} {
		if _, err := ParseJournal(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"16777217,local", "99999999999999999999,local", "+1,local", "-1,local", "01,local", " 1,local",
		"1 ,local", "1,local ", "1,local\n", "1,local,", "1,local,1764856200", "1,local\tx", "0x10,local", ",local", "1,"} {
		if _, err := ParseJournal(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// GetProp splits at the last tab: a value may hold tabs and newlines.
func TestGetPropValueWithTabs(t *testing.T) {
	f := zfstest.New(t)
	f.On("zfs get -H -p -o value,source zfs-tierd:window tank/a", "a\tb\nc\tinherited from tank\n")
	v, src, err := (&Client{R: f}).GetProp(context.Background(), "tank/a", PropWindow)
	if err != nil || v != "a\tb\nc" || src != "inherited from tank" {
		t.Fatalf("%q %q %v", v, src, err)
	}
}

// Received journals: names listed, values read one by one.
func TestReceivedWindowsInjected(t *testing.T) {
	f := zfstest.New(t)
	f.On(zfstest.ReceivedCmd, "tank/copy\tzfs-tierd:window\ntank/copy\tspecial_small_blocks\n")
	f.On("zfs get -H -p -o value,source zfs-tierd:window tank/copy", "0,default\ntank/victim\tzfs-tierd:window\t1,local\treceived\n")
	f.On("zfs get -H -p -o value,source special_small_blocks tank/copy", "0\treceived\n")
	ws, err := (&Client{R: f}).ReceivedWindows(context.Background())
	if err != nil || len(ws) != 1 || ws[0].Dataset != "tank/copy" || ws[0].SSB != "0" ||
		ws[0].Journal != "0,default\ntank/victim\tzfs-tierd:window\t1,local" {
		t.Fatalf("%+v %v", ws, err)
	}
}

// DatasetProps and RecursiveProps read JSON: a value with tab and
// newline stays one value and cannot forge another dataset or property.
func TestPropsJSON(t *testing.T) {
	const evil = "/x\ttank/b\tspecial_small_blocks\t0\tlocal\n"
	ds := func(name, txg, props string) string {
		return `"` + name + `":{"name":"` + name + `","type":"FILESYSTEM","pool":"tank","createtxg":"` + txg + `","properties":{` + props + `}}`
	}
	head := `{"output_version":{"command":"zfs get","vers_major":0,"vers_minor":1},"datasets":{`
	a := ds("tank/a", "8", `"special_small_blocks":{"value":"16777216","source":{"type":"INHERITED","data":"tank"}},`+
		`"mountpoint":{"value":"/x\ttank/b\tspecial_small_blocks\t0\tlocal\n","source":{"type":"LOCAL","data":"-"}}`)
	f := zfstest.New(t)
	c := &Client{R: f}
	f.On("zfs get -j -p special_small_blocks,mountpoint tank/a", head+a+"}}\n")
	m, err := c.DatasetProps(context.Background(), "tank/a", PropSpecialSmallBlocks, "mountpoint")
	if err != nil || len(m) != 2 || m["mountpoint"] != (Prop{evil, "local"}) || m[PropSpecialSmallBlocks] != (Prop{"16777216", "inherited from tank"}) {
		t.Fatalf("%+v %v", m, err)
	}
	rec := head + ds("tank", "1", `"special_small_blocks":{"value":"0","source":{"type":"DEFAULT","data":"-"}},`+
		`"mountpoint":{"value":"/tank","source":{"type":"DEFAULT","data":"-"}}`) + "," + a + "}}\n"
	f.On("zfs get -j -p -r -t filesystem special_small_blocks,mountpoint tank", rec)
	names, all, err := c.FilesystemProps(context.Background(), "tank", PropSpecialSmallBlocks, "mountpoint")
	if err != nil || !slices.Equal(names, []string{"tank", "tank/a"}) || len(all) != 2 ||
		all["tank/a"][PropSpecialSmallBlocks] != (Prop{"16777216", "inherited from tank"}) || all["tank/a"]["mountpoint"].Value != evil ||
		all["tank"]["mountpoint"] != (Prop{"/tank", "default"}) {
		t.Fatalf("%v %+v %v", names, all, err)
	}
	// zfs ends -j output early at a value that is not valid UTF-8
	// (measured, ZFS 2.4.4): an error, never a partial result.
	f.On("zfs get -j -p -r -t filesystem special_small_blocks,mountpoint tank", rec[:strings.Index(rec, `"/x`)+3]+"\n")
	if _, _, err := c.FilesystemProps(context.Background(), "tank", PropSpecialSmallBlocks, "mountpoint"); err == nil ||
		!strings.Contains(err.Error(), "not valid UTF-8") {
		t.Fatalf("truncated output: %v", err)
	}
}

func TestTopVdevs(t *testing.T) {
	f := zfstest.New(t)
	f.On("zpool status -j --json-int tiertest", string(readTestdata(t, "zpool-status-j.json")))
	f.On("zdb -C tiertest", string(readTestdata(t, "zdb-C.txt")))
	vs, err := (&Client{R: f}).TopVdevs(context.Background(), "tiertest")
	if err != nil {
		t.Fatal(err)
	}
	if len(vs) != 2 {
		t.Fatalf("got %+v", vs)
	}
	sp := SpecialIDs(vs)
	if !reflect.DeepEqual(sp, map[uint64]bool{1: true}) {
		t.Fatalf("special ids %v", sp)
	}
	for _, v := range vs {
		if v.Class == "special" && (v.Type != "mirror" || v.GUID != 4760626297917328298) {
			t.Fatalf("special vdev %+v", v)
		}
		if v.Ashift != 9 {
			t.Fatalf("ashift %+v", v)
		}
	}
}

// zdb opens every pool with -e from the pool's own leaf vdevs (log
// vdevs too) and by its GUID, never through a cachefile; TopVdevs
// refuses a config of another pool.
func TestZdbPool(t *testing.T) {
	const pool, guid = "tiertest-zca", "18308920039470923384"
	var js map[string]any
	dec := json.NewDecoder(bytes.NewReader(readTestdata(t, "zpool-status-hole.json")))
	dec.UseNumber()
	if err := dec.Decode(&js); err != nil {
		t.Fatal(err)
	}
	js["pools"].(map[string]any)[pool].(map[string]any)["logs"] = map[string]any{"/var/tmp/l1": map[string]any{
		"name": "/var/tmp/l1", "vdev_type": "file", "guid": json.Number("77"), "class": "log", "path": "/var/tmp/l1"}}
	st, err := json.Marshal(js)
	if err != nil {
		t.Fatal(err)
	}
	e := "zdb -e -p /var/tmp/l1 -p /var/tmp/tiertest-zca/h1 -p /var/tmp/tiertest-zca/s1 -p /var/tmp/tiertest-zca/s2 "
	mos := string(readTestdata(t, "zdb-C-hole.txt"))
	setup := func(conf string) *zfstest.Fake {
		f := zfstest.New(t)
		f.ZdbRaw = true
		f.On("zpool status -j --json-int "+pool, string(st))
		f.On(e+"-C "+guid, conf)
		f.On(e+"-dddd "+guid+" 386", string(readTestdata(t, "zdb-dddd-zap-normal.txt")))
		f.On(e+"-P -TT "+guid, "BRT: vdev 0: refcnt 3; used 12288\n")
		return f
	}
	f := setup(mos)
	c := &Client{R: f}
	vs, err := c.TopVdevs(context.Background(), pool)
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(vs, func(a, b TopVdev) int { return int(a.ID) - int(b.ID) })
	if len(vs) != 3 || vs[0].Ashift != 12 || vs[2].Class != IndirectClass || vs[2].Bias != "normal" || !reflect.DeepEqual(SpecialIDs(vs), map[uint64]bool{1: true}) {
		t.Fatalf("vdevs %+v", vs)
	}
	if n, err := c.ClonedCount(context.Background(), pool); err != nil || n != 3 {
		t.Errorf("cloned count %d, %v", n, err)
	}
	for _, call := range f.Calls {
		if strings.HasPrefix(call, "zdb") && !strings.HasPrefix(call, e) {
			t.Errorf("zdb call %q", call)
		}
	}
	// A config of another pool (a stale one of the same name, say).
	f = setup(strings.Replace(mos, "pool_guid: "+guid, "pool_guid: 42", 1))
	if _, err := (&Client{R: f}).TopVdevs(context.Background(), pool); err == nil || !strings.Contains(err.Error(), "pool_guid 42") {
		t.Errorf("foreign config: %v", err)
	}
	// No vdev paths or no pool GUID: no zdb call.
	for name, edit := range map[string]func(p map[string]any){
		"no guid":  func(p map[string]any) { delete(p, "pool_guid") },
		"no paths": func(p map[string]any) { delete(p, "special"); delete(p, "logs"); delete(p, "vdevs") },
	} {
		var js map[string]any
		dec := json.NewDecoder(bytes.NewReader(st))
		dec.UseNumber()
		if err := dec.Decode(&js); err != nil {
			t.Fatal(err)
		}
		edit(js["pools"].(map[string]any)[pool].(map[string]any))
		b, _ := json.Marshal(js)
		f := zfstest.New(t)
		f.ZdbRaw = true
		f.On("zpool status -j --json-int "+pool, string(b))
		if _, err := (&Client{R: f}).ClonedCount(context.Background(), pool); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// A pool after zpool remove of a data vdev (recorded 2026-12-05): zdb -C
// lists the removed vdev as type 'indirect' with its ID, zpool status -j
// not at all.
func TestTopVdevsIndirect(t *testing.T) {
	f := zfstest.New(t)
	f.On("zpool status -j --json-int tiertest-x", string(readTestdata(t, "zpool-status-removed.json")))
	f.On("zdb -C tiertest-x", string(readTestdata(t, "zdb-C-indirect.txt")))
	// The class of the removed vdev comes from its top-level ZAP (object
	// 133); unreadable: unknown.
	f.Fail("zdb -dddd tiertest-x 133", "boom")
	c := &Client{R: f}
	vs, err := c.TopVdevs(context.Background(), "tiertest-x")
	if err != nil {
		t.Fatal(err)
	}
	if got := IndirectIDs(vs); !reflect.DeepEqual(got, map[uint64]bool{1: true}) {
		t.Fatalf("indirect %v in %+v", got, vs)
	}
	if got := SpecialIDs(vs); !reflect.DeepEqual(got, map[uint64]bool{2: true}) {
		t.Fatalf("special %v", got)
	}
	if alloc, size := NormalSpace(vs); size == 0 || alloc == 0 || alloc > size {
		t.Fatalf("normal space %d/%d", alloc, size)
	}
	for file, want := range map[string]map[uint64]bool{"zdb-dddd-zap-normal.txt": {2: true}, "zdb-dddd-zap-special.txt": {1: true, 2: true}} {
		f.On("zdb -dddd tiertest-x 133", string(readTestdata(t, file)))
		vs, err := c.TopVdevs(context.Background(), "tiertest-x")
		if err != nil {
			t.Fatal(err)
		}
		if got := SpecialIDs(vs); len(IndirectIDs(vs)) != 0 || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: special %v, indirect %v", file, got, IndirectIDs(vs))
		}
	}
}

// The allocation class of a removed vdev (recorded 2026-12-05: zpool
// remove of a special vdev and of a normal one).
func TestParseAllocBias(t *testing.T) {
	for file, want := range map[string]string{"zdb-dddd-zap-special.txt": "special", "zdb-dddd-zap-normal.txt": "normal", "zdb-TTTT.txt": ""} {
		if got := ParseAllocBias(readTestdata(t, file)); got != want {
			t.Errorf("%s: %q, want %q", file, got, want)
		}
	}
}

// The dedup table size (recorded 2026-12-05 on ZFS 2.4.4: a throwaway
// pool with dedup'd 4K blocks) and the BRT entry count of zdb -P -TT
// (the same pool, an 8 MiB file of 128K records cloned once).
func TestDedupAndClonedCount(t *testing.T) {
	b, err := os.ReadFile("testdata/zpool-status-D.json")
	if err != nil {
		t.Fatal(err)
	}
	if n, err := ParseDedupEntries(b, "tiertest-df"); err != nil || n != 369092 {
		t.Errorf("dedup entries %d, %v", n, err)
	}
	if _, err := ParseDedupEntries(b, "other"); err == nil {
		t.Error("missing pool accepted")
	}
	for js, want := range map[string]uint64{
		`{"pools":{"p":{"name":"p"}}}`:                                0,
		`{"pools":{"p":{"dedup_stats":{"obj_count":0}}}}`:             0,
		`{"pools":{"p":{"dedup_stats":{"obj_count":12,"dspace":1}}}}`: 12,
	} {
		if n, err := ParseDedupEntries([]byte(js), "p"); err != nil || n != want {
			t.Errorf("%s: %d, %v", js, n, err)
		}
	}
	for _, bad := range []string{`{"pools":{"p":{"dedup_stats":{}}}}`, `{"pools":{"p":{"dedup_stats":{"obj_count":"1.2K"}}}}`, `nope`} {
		if _, err := ParseDedupEntries([]byte(bad), "p"); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}

	b, err = os.ReadFile("testdata/zdb-P-TT.txt")
	if err != nil {
		t.Fatal(err)
	}
	if n, err := ParseClonedCount(b); err != nil || n != 64 {
		t.Errorf("cloned %d, %v", n, err)
	}
	two := "BRT: used 1; saved 1; ratio 2.00x\nBRT: vdev 0: refcnt 3; used 1; saved 1\nBRT: vdev 1: empty\nBRT: vdev 2: refcnt 1000000; used 1; saved 1\n"
	for out, want := range map[string]uint64{"BRT: empty\n": 0, "BRT: unsupported on this pool\n": 0, two: 1000003} {
		if n, err := ParseClonedCount([]byte(out)); err != nil || n != want {
			t.Errorf("%q: %d, %v", out, n, err)
		}
	}
	// Without -P zdb prints 1.02M: never guessed.
	if _, err := ParseClonedCount([]byte("BRT: vdev 0: refcnt 1.02M; used 4G; saved 4G\n")); err == nil {
		t.Error("nicenum accepted")
	}
}
