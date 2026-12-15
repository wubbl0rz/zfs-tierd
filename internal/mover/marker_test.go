package mover

import (
	"fmt"
	"slices"
	"testing"
)

// The members that flip with the windows but are not corrected tonight
// are recorded: locked, unmounted (not canmount=off), something else on
// the mountpoint, lost during the run (with the files the mover moved in
// it tonight). Refused members (a lasting refusal, nothing could ever
// correct them), replication targets, read-only and pending ones are
// not.
func TestPlanAway(t *testing.T) {
	p := &Plan{
		SkippedMembers: []SkippedMember{
			{Name: "locked", GUID: 1, Status: "locked"},
			{Name: "unmounted", GUID: 2, Status: "unmounted"},
			{Name: "noauto", GUID: 3, Status: "unmounted", Info: true},
			{Name: "off", GUID: 4, Status: "unmounted", Quiet: true},
			{Name: "shadowed", GUID: 5, Status: "skipped"},
			{Name: "refused", GUID: 6, Status: "refused"},
			{Name: "target", GUID: 7, Status: ReplicationStatus, Info: true},
			{Name: "ro", GUID: 8, Status: "readonly"},
			{Name: "held", GUID: 9, Status: "pending", Info: true},
		},
		Members: []*Member{{Name: "here", GUID: 10}, {Name: "lost", GUID: 11}},
	}
	res := newResult()
	res.lost[1] = true
	nr := &nightRun{Moved: map[key]bool{{0, 100}: true, {1, 200}: true, {1, 201}: true}}
	var got []string
	for _, a := range p.away(&res, nr) {
		slices.Sort(a.moved)
		got = append(got, fmt.Sprintf("%s:%d:%v", a.name, a.guid, a.moved))
	}
	want := []string{"locked:1:[]", "unmounted:2:[]", "noauto:3:[]", "shadowed:5:[]", "lost:11:[200 201]"}
	if !slices.Equal(got, want) {
		t.Errorf("away %q, want %q", got, want)
	}
}
