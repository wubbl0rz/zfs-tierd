package night

import (
	"errors"
	"os"
	"slices"
	"testing"
	"time"
)

// The record of the away members: merged by dataset GUID to the older
// night with the moved files of both, a covered night changes nothing,
// dropped by GUID, the file goes with the last entry; an unreadable file
// is an UnreadableError and is replaced by the next Mark.
func TestAwayStore(t *testing.T) {
	s := AwayStore{Dir: t.TempDir()}
	t0 := time.Unix(1765000000, 0)
	a := Away{Pool: "tank", PoolGUID: 1, Dataset: "tank/d/x", GUID: 7, Txg: 100, Started: t0, Moved: []uint64{3}}
	if ch, err := s.Mark([]Away{a}); err != nil || len(ch) != 1 {
		t.Fatalf("mark: %v %v", ch, err)
	}
	if fi, err := os.Stat(s.Path()); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("file: %v %v", fi, err)
	}
	// A later night is covered.
	later := a
	later.Txg, later.Started, later.Moved = 200, t0.Add(time.Hour), nil
	if ch, err := s.Mark([]Away{later}); err != nil || len(ch) != 0 {
		t.Fatalf("covered: %v %v", ch, err)
	}
	// An older night with other moved files, renamed: merged.
	older := Away{Pool: "tank", PoolGUID: 1, Dataset: "tank/d/y", GUID: 7, Txg: 50, Started: t0.Add(-time.Hour), Moved: []uint64{9, 3}}
	ch, err := s.Mark([]Away{older, {Pool: "tank", PoolGUID: 1, Dataset: "tank/d/z", GUID: 8, Txg: 60, Started: t0}})
	if err != nil || len(ch) != 2 {
		t.Fatalf("merge: %v %v", ch, err)
	}
	got, err := s.Load()
	if err != nil || len(got) != 2 {
		t.Fatalf("load: %+v %v", got, err)
	}
	if m := got[0]; m.Dataset != "tank/d/y" || m.Txg != 50 || !m.Started.Equal(t0.Add(-time.Hour)) || !slices.Equal(m.Moved, []uint64{3, 9}) {
		t.Errorf("merged %+v", m)
	}
	if err := s.Drop([]uint64{7}); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Load(); len(got) != 1 || got[0].GUID != 8 {
		t.Errorf("after drop %+v", got)
	}
	if err := s.Drop([]uint64{8}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.Path()); !os.IsNotExist(err) {
		t.Errorf("file left: %v", err)
	}
	for _, bad := range []string{"garbage", `[{"dataset":"x","guid":"0","pool_guid":"1","txg":1}]`} {
		os.WriteFile(s.Path(), []byte(bad), 0o600)
		var ue *UnreadableError
		if _, err := s.Load(); err == nil || !errors.As(err, &ue) {
			t.Errorf("%q: %v", bad, err)
		}
		if _, err := s.Mark([]Away{a}); err != nil {
			t.Errorf("mark over %q: %v", bad, err)
		}
		if got, err := s.Load(); err != nil || len(got) != 1 {
			t.Errorf("after mark over %q: %+v %v", bad, got, err)
		}
	}
}

// A zpool reguid keeps the night: Reguid records the new pool GUID, and
// the dataset GUIDs Begin recorded are read back.
func TestNightReguid(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	n, err := s.Begin("tank", 1, 10, time.Unix(0, 0).UTC(), "tank/data", 77)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Reguid(n, 2); err != nil {
		t.Fatal(err)
	}
	got, err := s.Load("tank")
	if err != nil || got.GUID != 2 || got.Txg != 10 || got.Datasets["tank/data"].GUID != 77 {
		t.Fatalf("%+v %v", got, err)
	}
	// Extending it with the new GUID keeps it.
	if n, err := s.Begin("tank", 2, 20, time.Now(), "tank/data", 77); err != nil || n.Txg != 10 {
		t.Errorf("begin: %+v %v", n, err)
	}
}
