// Package suggest finds the words a mistyped one may mean ("did you
// mean …?").
package suggest

import "strings"

// Distance is the edit distance of a and b: insertions, deletions,
// substitutions and swaps of two neighbours count one each.
func Distance(a, b string) int {
	d := make([][]int, len(a)+1)
	for i := range d {
		d[i] = make([]int, len(b)+1)
		d[i][0] = i
	}
	for j := range d[0] {
		d[0][j] = j
	}
	for i := 1; i <= len(a); i++ {
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			d[i][j] = min(d[i-1][j]+1, d[i][j-1]+1, d[i-1][j-1]+cost)
			if i > 1 && j > 1 && a[i-1] == b[j-2] && a[i-2] == b[j-1] {
				d[i][j] = min(d[i][j], d[i-2][j-2]+1)
			}
		}
	}
	return d[len(a)][len(b)]
}

// Near returns the candidates word may mean, in their order: those
// that start with word (at least two letters), else those one typo away
// (two for words of five letters or more).
func Near(word string, cands []string) []string {
	var prefix, typo []string
	limit := 1
	if len(word) >= 5 {
		limit = 2
	}
	for _, c := range cands {
		switch {
		case c == word:
		case len(word) >= 2 && strings.HasPrefix(c, word):
			prefix = append(prefix, c)
		case Distance(word, c) <= limit:
			typo = append(typo, c)
		}
	}
	if len(prefix) > 0 {
		return prefix
	}
	return typo
}

// Phrase is "; did you mean A?" or "; did you mean A, B?" for the
// words, "" for none.
func Phrase(words []string) string {
	if len(words) == 0 {
		return ""
	}
	return "; did you mean " + strings.Join(words, ", ") + "?"
}
