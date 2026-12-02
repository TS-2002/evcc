package core

import (
	"cmp"
	"slices"

	"github.com/evcc-io/evcc/api"
)

// circuitPriorityLoad is the part of a loadpoint used to pick the next loadpoint while a circuit is overloaded
type circuitPriorityLoad interface {
	GetCircuit() api.Circuit
	GetChargePower() float64
	EffectivePriority() int
}

// circuitPriority orders loadpoint updates while a circuit is overloaded. Each pass visits the charging loadpoints of
// overloaded circuits (including their children) once, lowest priority first, regardless of whether reducing the
// previous one took effect. A stuck loadpoint or a blind circuit meter thereby never blocks the others. While the
// overload persists, one regular step follows each pass, so loadpoints that are not charging are still updated.
// Once the overload ends, the regular order resumes where it was.
type circuitPriority[T circuitPriorityLoad] struct {
	pass    []int // loadpoints still to visit in the current pass
	running bool  // a pass has been started and the regular step after it is still due
}

// next returns the index of the loadpoint to update next and whether this was the regular step at index i
func (p *circuitPriority[T]) next(loadpoints []T, i int) (int, bool) {
	candidates := overloadedLoadpoints(loadpoints, i)
	if len(candidates) == 0 {
		p.pass, p.running = nil, false
		return i, true
	}

	if !p.running {
		p.pass, p.running = candidates, true
	}

	for len(p.pass) > 0 {
		j := p.pass[0]
		p.pass = p.pass[1:]

		// skip loadpoints that stopped charging or whose circuit is no longer overloaded
		if slices.Contains(candidates, j) {
			return j, false
		}
	}

	// pass done, overload persists: one regular step, then a new pass
	p.running = false
	return i, true
}

// overloadedLoadpoints returns the indexes of the charging loadpoints in overloaded circuits, ordered by ascending
// priority and, on equal priority, by regular order starting at index i
func overloadedLoadpoints[T circuitPriorityLoad](loadpoints []T, i int) []int {
	var res []int
	for k := range loadpoints {
		j := (i + k) % len(loadpoints)
		if lp := loadpoints[j]; lp.GetChargePower() > 0 && circuitOverloaded(lp.GetCircuit()) {
			res = append(res, j)
		}
	}

	slices.SortStableFunc(res, func(a, b int) int {
		return cmp.Compare(loadpoints[a].EffectivePriority(), loadpoints[b].EffectivePriority())
	})

	return res
}

// circuitOverloaded returns true if the circuit or any of its parents exceeds a limit it reduces against
func circuitOverloaded(c api.Circuit) bool {
	for ; c != nil; c = c.GetParent() {
		// the import limit includes the slot budget, as in ValidatePower
		if limit := c.ImportLimit(); limit != 0 && c.GetChargePower() > limit {
			return true
		}
		if limit := c.GetMaxCurrent(); limit != 0 && c.GetMaxPhaseCurrent() > limit {
			return true
		}
	}
	return false
}
