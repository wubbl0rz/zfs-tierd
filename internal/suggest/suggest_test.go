package suggest

import (
	"strings"
	"testing"
)

func TestDistance(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want int
	}{
		{"", "", 0}, {"abc", "", 3}, {"status", "status", 0},
		{"statsu", "status", 1}, {"chek", "check", 1}, {"mvoe", "move", 1},
		{"batch.max_secs", "batch.max_seconds", 3}, {"kitten", "sitting", 3},
	} {
		if got := Distance(tc.a, tc.b); got != tc.want {
			t.Errorf("Distance(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestNear(t *testing.T) {
	cmds := []string{"dataset", "config", "check", "status", "daemon", "run-once", "move", "explain", "recover", "completion", "help"}
	for word, want := range map[string]string{
		"statsu": "status", "chek": "check", "mvoe": "move", "run": "run-once",
		"c": "", "co": "config completion", "dataste": "dataset", "frob": "",
		"status": "", "dry-run": "", "explian": "explain", "hepl": "help",
	} {
		if got := strings.Join(Near(word, cmds), " "); got != want {
			t.Errorf("Near(%q) = %q, want %q", word, got, want)
		}
	}
}

func TestPhrase(t *testing.T) {
	if got := Phrase(nil); got != "" {
		t.Errorf("Phrase(nil) = %q", got)
	}
	if got := Phrase([]string{"a", "b"}); got != "; did you mean a, b?" {
		t.Errorf("Phrase = %q", got)
	}
}
