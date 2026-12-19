package mover

import (
	"cmp"
	"slices"
)

// SkipBudget: an emergency run moves the oldest files of
// its pool only up to its budget; the younger rest waits for the night.
const SkipBudget Reason = "emergency_budget"

// Emergency makes a run an emergency run: the moves of
// every plan are taken oldest first (Candidate.Age) up to the budget, which the
// plans of the run share, and the pinned files of the inventory are
// not corrected (their HDD blocks would only fill the SSD further; the
// night's run brings them back). The correction of the blocks written
// during the run's own windows stays.
type Emergency struct {
	// Budget is what the plans of the run may still move (SSD bytes).
	Budget uint64
}

// emergencyCut applies em to the selection of p (after the space guard).
func (p *Plan) emergencyCut(em *Emergency, record bool) {
	s := &p.Selection
	s.Correct = nil
	slices.SortStableFunc(s.Move, func(a, b Candidate) int {
		if c := cmp.Compare(a.ageSec, b.ageSec); c != 0 {
			return c
		}
		return cmp.Compare(a.ageNs, b.ageNs)
	})
	keep := s.Move[:0]
	for _, c := range s.Move {
		if em.Budget == 0 {
			s.skipCandidate(&c, SkipBudget, record)
			continue
		}
		em.Budget -= min(em.Budget, c.OnSSD)
		keep = append(keep, c)
	}
	s.Move = keep
}
