package zfs

import (
	"testing"
	"time"
)

// The pending marker is parsed strictly: anyone allowed to set user
// properties can write it.
func TestParsePending(t *testing.T) {
	p, err := ParsePending("4242,10,1765000000")
	if err != nil || p.GUID != 4242 || p.Txg != 10 || p.Start.Unix() != 1765000000 {
		t.Fatalf("%+v %v", p, err)
	}
	if p.String() != "4242,10,1765000000" {
		t.Errorf("String %q", p)
	}
	for _, s := range []string{"", "-", "1,2", "1,2,3,4", "01,2,3", "1,+2,3", "1,2,3 ", "1,2,-3", "0,2,3", "1,0,3", "1,2,0",
		"1,2,99999999999999", "18446744073709551616,1,1", "1,2,3\n"} {
		if _, err := ParsePending(s); err == nil {
			t.Errorf("%q accepted", s)
		}
	}
}

// An older marker of the same pool covers a newer night; merging keeps
// the older start and txg.
func TestPendingCoversMerge(t *testing.T) {
	t0 := time.Unix(1765000000, 0)
	old, newer := NewPending(1, 10, t0), NewPending(1, 20, t0.Add(time.Hour))
	if !old.Covers(newer) || newer.Covers(old) || NewPending(2, 1, t0).Covers(newer) {
		t.Error("Covers")
	}
	if m := NewPending(1, 5, t0.Add(time.Hour)).Merge(NewPending(1, 20, t0)); m.Txg != 5 || !m.Start.Equal(t0) {
		t.Errorf("Merge %+v", m)
	}
	if s := NewPending(1, 2, time.Unix(100, 999)).Start; s.Unix() != 100 || s.Nanosecond() != 0 {
		t.Errorf("start %v", s)
	}
}
