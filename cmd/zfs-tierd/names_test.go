package main

import "testing"

func TestJoinNames(t *testing.T) {
	if got := joinNames([]string{"tank/a", "tank/b c"}); got != "tank/a, 'tank/b c'" {
		t.Errorf("joinNames: %s", got)
	}
}
