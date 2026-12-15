package mover

import (
	"strings"
	"testing"

	"github.com/bmatcuk/doublestar/v4"
)

// prefixMatch is matchPattern as it was: every directory above the file
// matched on its own (O(depth²) for an anchored pattern). The reference
// of TestMatchPatternSame.
func prefixMatch(p string, fold bool, rel string) bool {
	if fold {
		p, rel = strings.ToLower(p), strings.ToLower(rel)
	}
	dirOnly := strings.HasSuffix(p, "/")
	p = strings.TrimSuffix(p, "/")
	anchored := strings.Contains(p, "/")
	comps := strings.Split(rel, "/")
	end := 0
	for i, c := range comps {
		end += len(c)
		if i == len(comps)-1 && dirOnly {
			break
		}
		subject := c
		if anchored {
			subject = rel[:end]
		}
		if ok, _ := doublestar.Match(p, subject); ok {
			return true
		}
		end++
	}
	return false
}

// matchPattern matches like prefixMatch for every combination of
// pattern and path pieces: wildcards, "**" anywhere, alternatives,
// classes, trailing "/", case folding.
func TestMatchPatternSame(t *testing.T) {
	pieces := []string{"a", "b", "*", "?", "**", "[ab]", "{a,b}", "a*", "*b", "{a/b,c}", ".x", "A", "a[/]b", "a\\/b"}
	names := []string{"a", "b", "ab", ".x", "A", "b*"}
	var patterns []string
	var gen func(prefix string, n int)
	gen = func(prefix string, n int) {
		if n == 0 {
			return
		}
		for _, p := range pieces {
			q := p
			if prefix != "" {
				q = prefix + "/" + p
			}
			patterns = append(patterns, q, q+"/")
			gen(q, n-1)
		}
	}
	gen("", 2)
	for _, p := range []string{"a/*/b", "**/a/**", "a/**/b", "*/*/*", "a/b/c", "a/?/c*", "{a,b}/*/a", "a/b/**", "**/b/a*"} {
		patterns = append(patterns, p, p+"/")
	}
	var paths []string
	var genPath func(prefix string, n int)
	genPath = func(prefix string, n int) {
		if n == 0 {
			return
		}
		for _, c := range names {
			q := c
			if prefix != "" {
				q = prefix + "/" + c
			}
			paths = append(paths, q)
			genPath(q, n-1)
		}
	}
	genPath("", 4)
	n := 0
	for _, p := range patterns {
		for _, rel := range paths {
			for _, fold := range []bool{false, true} {
				if got, want := matchPattern(p, fold, rel), prefixMatch(p, fold, rel); got != want {
					t.Errorf("%q vs %q (fold %v): %v, want %v", p, rel, fold, got, want)
					if n++; n > 20 {
						t.FailNow()
					}
				}
			}
		}
	}
}

// A very deep path costs matching work linear in its length, not
// O(depth²): the glob sees each byte a bounded number
// of times. Not for patterns with "**", alternatives, classes or escapes
// (fixedDepth): they still match every directory above the file.
func TestMatchPatternDeep(t *testing.T) {
	rel := strings.Repeat("d/", 5000) + "f"
	var work int
	globMatch = func(p, s string) (bool, error) {
		work += len(s)
		return doublestar.Match(p, s)
	}
	t.Cleanup(func() { globMatch = doublestar.Match })
	for _, p := range []string{"projects/current", "d/*/x/", "d/d", "*.tmp", "cache/"} {
		work = 0
		matchPattern(p, false, rel)
		if work > 2*len(rel) {
			t.Errorf("%q: %d bytes matched for a path of %d", p, work, len(rel))
		}
	}
}

func BenchmarkMatchPatternDeep(b *testing.B) {
	rel := strings.Repeat("dir/", 2000) + "file"
	for b.Loop() {
		matchPattern("projects/*/current", false, rel)
	}
}
