package night

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestRoundTrip(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	start := time.Date(2026, 12, 5, 2, 0, 0, 0, time.UTC)
	n, err := s.Begin("tank", 42, 1000, start, "tank/data", 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Moved(n, "tank/data", "tank/data", []uint64{7, 3}); err != nil {
		t.Fatal(err)
	}
	if err := s.Moved(n, "tank/data", "tank/data/ct", []uint64{3}); err != nil {
		t.Fatal(err)
	}
	if err := s.Moved(n, "tank/data", "tank/data", []uint64{3, 9}); err != nil {
		t.Fatal(err)
	}
	got, err := s.Load("tank")
	if err != nil {
		t.Fatal(err)
	}
	want := &Night{Pool: "tank", GUID: 42, Txg: 1000, Started: start, Datasets: map[string]*Dataset{
		"tank/data": {Moved: map[string]map[uint64]bool{
			"tank/data":    {3: true, 7: true, 9: true},
			"tank/data/ct": {3: true},
		}},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
	if p := got.Pending(); !reflect.DeepEqual(p, []string{"tank/data"}) {
		t.Fatalf("pending %v", p)
	}

	// A second dataset of the pool: the night's txg stays.
	n2, err := s.Begin("tank", 42, 2000, start.Add(time.Hour), "tank/other", 0)
	if err != nil || n2.Txg != 1000 || !n2.Started.Equal(start) {
		t.Fatalf("second dataset: %+v %v", n2, err)
	}
	if done, err := s.Corrected(n2, "tank/data"); done || err != nil {
		t.Fatalf("first corrected: %v %v", done, err)
	}
	got, _ = s.Load("tank")
	if p := got.Pending(); !reflect.DeepEqual(p, []string{"tank/other"}) {
		t.Fatalf("pending %v", p)
	}
	if !got.Datasets["tank/data"].Moved["tank/data"][7] {
		t.Fatal("moved files lost")
	}
	if done, err := s.Corrected(got, "tank/other"); !done || err != nil {
		t.Fatalf("last corrected: %v %v", done, err)
	}
	if n, err := s.Load("tank"); n != nil || err != nil {
		t.Fatalf("entry not removed: %+v %v", n, err)
	}
}

// An unfinished night (crash) is extended by the next one: older txg,
// moved files kept, the dataset pending again.
func TestBeginExtendsUnfinished(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	t0 := time.Date(2026, 12, 4, 2, 0, 0, 0, time.UTC)
	n, _ := s.Begin("tank", 1, 500, t0, "tank/data", 0)
	s.Moved(n, "tank/data", "tank/data", []uint64{5})
	n, err := s.Begin("tank", 1, 900, t0.Add(24*time.Hour), "tank/data", 0)
	if err != nil || n.Txg != 500 || !n.Datasets["tank/data"].Moved["tank/data"][5] || n.Datasets["tank/data"].Corrected {
		t.Fatalf("got %+v %v", n, err)
	}
	// Another pool under the same name (other GUID): starts over.
	n, err = s.Begin("tank", 2, 900, t0.Add(24*time.Hour), "tank/data", 0)
	if err != nil || n.Txg != 900 || len(n.Datasets["tank/data"].Moved) != 0 {
		t.Fatalf("recreated pool: %+v %v", n, err)
	}
	got, _ := s.Load("tank")
	if got.GUID != 2 || got.Txg != 900 {
		t.Fatalf("file: %+v", got)
	}
}

// A crash while appending leaves a torn line; it is skipped, and the
// next record starts on a new line.
func TestTornLine(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	n, _ := s.Begin("tank", 1, 10, time.Unix(0, 0).UTC(), "tank/data", 0)
	f, err := os.OpenFile(filepath.Join(s.Dir, "night-tank.jsonl"), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(`{"moved":{"dataset":"tank/data","member":"tank/data","ino`)
	f.Close()
	if err := s.Moved(n, "tank/data", "tank/data", []uint64{4}); err != nil {
		t.Fatal(err)
	}
	got, err := s.Load("tank")
	if err != nil || !got.Datasets["tank/data"].Moved["tank/data"][4] {
		t.Fatalf("got %+v %v", got, err)
	}
	nights, bad, err := s.All()
	if err != nil || len(bad) != 0 || len(nights) != 1 || nights[0].Pool != "tank" {
		t.Fatalf("all: %v %v %v", nights, bad, err)
	}
}

func TestBadFiles(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	os.WriteFile(filepath.Join(s.Dir, "night-a.jsonl"), []byte(`{"dataset":"a/x"}`+"\n"), 0o600)
	os.WriteFile(filepath.Join(s.Dir, "night-b.jsonl"), []byte("garbage\n"), 0o600)
	os.WriteFile(filepath.Join(s.Dir, "pool-health.json"), []byte("{}"), 0o600)
	nights, bad, err := s.All()
	if err != nil || len(nights) != 0 || bad["a"] == nil || bad["b"] == nil {
		t.Fatalf("got %v %v %v", nights, bad, err)
	}
	// A broken entry is replaced by Begin.
	n, err := s.Begin("a", 1, 10, time.Unix(0, 0).UTC(), "a/x", 0)
	if err != nil || n.Txg != 10 {
		t.Fatalf("begin over a broken file: %+v %v", n, err)
	}
}

func TestNoDir(t *testing.T) {
	var s Store
	n, err := s.Begin("tank", 1, 10, time.Now(), "tank/data", 0)
	if err != nil || n == nil {
		t.Fatal(err)
	}
	if err := s.Moved(n, "tank/data", "tank/data", []uint64{1}); err != nil || !n.Datasets["tank/data"].Moved["tank/data"][1] {
		t.Fatal("in-memory moved", err)
	}
	if l, err := s.Load("tank"); l != nil || err != nil {
		t.Fatal("loaded without a dir")
	}
}
