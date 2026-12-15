package lock

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTryLock(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.lock")
	a, err := TryLock(p)
	if err != nil {
		t.Fatal(err)
	}
	// flock is per open file, so a second open conflicts even in-process.
	if _, err := TryLock(p); err != ErrLocked {
		t.Fatalf("second lock: %v", err)
	}
	if err := a.Unlock(); err != nil {
		t.Fatal(err)
	}
	b, err := TryLock(p)
	if err != nil {
		t.Fatalf("after unlock: %v", err)
	}
	b.Unlock()
}

// Holder sees a lock held by this process (flock is per open file) and
// nothing once it is released, without taking it.
func TestHolder(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.lock")
	if _, held, err := Holder(p); err != nil || held {
		t.Fatalf("missing file: held %v, err %v", held, err)
	}
	a, err := TryLock(p)
	if err != nil {
		t.Fatal(err)
	}
	pid, held, err := Holder(p)
	if err != nil || !held || pid != os.Getpid() {
		t.Fatalf("held: pid %d held %v err %v", pid, held, err)
	}
	// Holder did not take it: the holder can still release and retake.
	a.Unlock()
	if _, held, err := Holder(p); err != nil || held {
		t.Fatalf("released: held %v, err %v", held, err)
	}
	b, err := TryLock(p)
	if err != nil {
		t.Fatal(err)
	}
	b.Unlock()
}

func TestHolderParse(t *testing.T) {
	locks := "1: POSIX  ADVISORY  WRITE 1115 00:19:1130 0 EOF\n" +
		"2: FLOCK  ADVISORY  WRITE 77 fe:00:135917 0 EOF\n" +
		"2: -> FLOCK  ADVISORY  WRITE 78 00:1a:99 0 EOF\n" +
		"3: FLOCK  ADVISORY  WRITE 1227 00:19:1130 0 EOF\n"
	for _, c := range []struct {
		major, minor, ino uint64
		pid               int
		ok                bool
	}{{0xfe, 0, 135917, 77, true}, {0, 0x19, 1130, 1227, true}, {0, 0x1a, 99, 0, false}, {0, 0x19, 1, 0, false}} {
		if pid, ok := holder(locks, c.major, c.minor, c.ino); pid != c.pid || ok != c.ok {
			t.Errorf("%x:%x:%d: pid %d ok %v", c.major, c.minor, c.ino, pid, ok)
		}
	}
}
