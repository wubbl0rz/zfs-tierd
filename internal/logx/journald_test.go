package logx

import (
	"fmt"
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

// stream returns a pipe end and its JOURNAL_STREAM value "dev:ino".
func stream(t *testing.T) (*os.File, uint64, uint64) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close(); w.Close() })
	var st unix.Stat_t
	if err := unix.Fstat(int(w.Fd()), &st); err != nil {
		t.Fatal(err)
	}
	return w, uint64(st.Dev), st.Ino
}

func TestJournald(t *testing.T) {
	f, dev, ino := stream(t)
	for _, c := range []struct {
		env  string
		want bool
	}{
		{fmt.Sprintf("%d:%d", dev, ino), true},
		{fmt.Sprintf("%d:%d", dev, ino+1), false},
		{fmt.Sprintf("%d:%d", dev+1, ino), false},
		{"garbage", false},
		{"", false},
	} {
		t.Setenv("JOURNAL_STREAM", c.env)
		if got := Journald(f); got != c.want {
			t.Errorf("JOURNAL_STREAM=%q: %v, want %v", c.env, got, c.want)
		}
	}
	os.Unsetenv("JOURNAL_STREAM") // restored by t.Setenv's cleanup
	if Journald(f) {
		t.Error("unset JOURNAL_STREAM: true")
	}
}

func TestHuman(t *testing.T) {
	f, dev, ino := stream(t)
	match := fmt.Sprintf("%d:%d", dev, ino)
	for _, c := range []struct {
		format, env string
		want        bool
		err         bool
	}{
		{Pretty, match, true, false},
		{Pretty, "", true, false},
		{Auto, "", true, false},
		{Auto, fmt.Sprintf("%d:%d", dev, ino+1), true, false},
		{Auto, match, false, false},
		{Text, "", false, false},
		{JSON, "", false, false},
		{"fancy", "", false, true},
	} {
		t.Setenv("JOURNAL_STREAM", c.env)
		got, err := Human(f, c.format)
		if got != c.want || (err != nil) != c.err {
			t.Errorf("Human(%q) with JOURNAL_STREAM=%q: %v, %v", c.format, c.env, got, err)
		}
	}
}
