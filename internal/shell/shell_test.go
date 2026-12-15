package shell

import "testing"

func TestQuote(t *testing.T) {
	for in, want := range map[string]string{
		"tank/data":      "tank/data",
		"tank/a:b.c_d-e": "tank/a:b.c_d-e",
		"tank/sp ace":    "'tank/sp ace'",
		"tank/ lead":     "'tank/ lead'",
		"it's":           `'it'\''s'`,
		"":               "''",
	} {
		if got := Quote(in); got != want {
			t.Errorf("%q: %s, want %s", in, got, want)
		}
	}
}
