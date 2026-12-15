package zfs_test

import (
	"context"
	"strings"
	"testing"

	"zfs-tierd/internal/zfs"
	"zfs-tierd/internal/zfs/zfstest"
)

// Markers lists names and reads every value on its own: one value that
// cannot be read (zfs get -j stops at invalid UTF-8, for one) is that
// dataset's error, the others are still returned; a dataset gone since
// the listing is left out.
func TestMarkersOneBadValue(t *testing.T) {
	f := zfstest.New(t)
	f.On(zfs.MarkersCmd+"tank", "tank/a\tlocal\ntank/bad\tlocal\ntank/gone\tlocal\ntank/rx\treceived\n")
	f.On("zfs get -H -p -o value,source "+zfs.PropPending+" tank/a", "1,2,3\tlocal\n")
	f.FailOut("zfs get -H -p -o value,source "+zfs.PropPending+" tank/bad", "a\xffb")
	f.Fail("zfs get -H -p -o value,source "+zfs.PropPending+" tank/gone", "cannot open 'tank/gone': dataset does not exist")
	f.On("zfs get -H -p -o value,source "+zfs.PropPending+" tank/rx", "x\ty\treceived\n")
	ms, err := (&zfs.Client{R: f}).Markers(context.Background(), "tank")
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) != 3 || ms[0].Dataset != "tank/a" || ms[0].Raw != "1,2,3" || ms[1].Dataset != "tank/bad" || ms[1].Err == nil ||
		ms[2].Raw != "x\ty" || ms[2].Source != "received" {
		t.Errorf("%+v", ms)
	}
}

// A long value is cut in logs, with its length.
func TestShortValue(t *testing.T) {
	if s := zfs.ShortValue("1,2,3"); s != `"1,2,3"` {
		t.Errorf("%s", s)
	}
	s := zfs.ShortValue(strings.Repeat("x", 8000))
	if len(s) > 100 || !strings.HasSuffix(s, "(8000 bytes)") {
		t.Errorf("%s", s)
	}
}
