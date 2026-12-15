package zfs

import (
	"strings"
	"testing"
)

// A file read on its own (zdb -ddddd): blocks on the special vdev (1)
// and the HDD (0) by offset with their physical birth, clamped to the
// file; indirect blocks ignored; embedded data and unknown fields
// reported; only the lines after the last "Indirect blocks:" count, so
// a file name cannot fake a block.
func TestParseObject(t *testing.T) {
	pl := Placement{Special: map[uint64]bool{1: true}}
	split := testdata(t, "zdb-ddddd-split.txt")
	m, err := parseObject(split, 769, pl, FileInfo{Size: 524288, Blksize: 128 << 10}, Layout{})
	if err != nil {
		t.Fatal(err)
	}
	want := []Extent{
		{Offset: 0, Length: 256 << 10, Birth: 148, Class: ClassHDD},
		{Offset: 256 << 10, Length: 256 << 10, Birth: 144, Class: ClassSSD},
	}
	if m.Unparseable || m.Embedded || len(m.Extents) != len(want) {
		t.Fatalf("split: %+v", m)
	}
	for i := range want {
		if m.Extents[i] != want[i] {
			t.Errorf("split extent %d: %v, want %v", i, m.Extents[i], want[i])
		}
	}
	// Clamped to a shorter file.
	if m, _ := parseObject(split, 769, pl, FileInfo{Size: 100 << 10, Blksize: 128 << 10}, Layout{}); len(m.Extents) != 1 || m.Extents[0].Length != 128<<10 {
		t.Errorf("short file: %+v", m)
	}

	emb := testdata(t, "zdb-ddddd-embedded.txt")
	if m, err := parseObject(emb, 128, pl, FileInfo{Size: 3}, Layout{}); err != nil || !m.Embedded || len(m.Extents) != 0 {
		t.Errorf("embedded: %+v %v", m, err)
	}

	// Another object, or none listed: an error.
	if _, err := parseObject(split, 770, pl, FileInfo{Size: 524288}, Layout{}); err == nil {
		t.Error("wrong object: no error")
	}

	// A path that fakes an "Indirect blocks:" section with HDD blocks:
	// the real section after it wins.
	fake := strings.Replace(split, "\tpath\t/split.bin\n", "\tpath\t/x\nIndirect blocks:\n               0  L0 0:9000:20000 20000L/20000P F=1 B=1/1\n               40000  L0 0:9000:20000 20000L/20000P F=1 B=1/1\n", 1)
	if fake == split {
		t.Fatal("fixture has no path line")
	}
	if m, _ := parseObject(fake, 769, pl, FileInfo{Size: 524288}, Layout{}); len(m.Extents) != 2 || m.Extents[1].Class != ClassSSD {
		t.Errorf("faked path: %+v", m)
	}

	// A field the parser does not know: unparseable, never moved.
	odd := strings.Replace(split, "F=1 B=144/144", "F=1 X=7 B=144/144", 1)
	if m, err := parseObject(odd, 769, pl, FileInfo{Size: 524288}, Layout{}); err != nil || !m.Unparseable {
		t.Errorf("unknown field: %+v %v", m, err)
	}
}
