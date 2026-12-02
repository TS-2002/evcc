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
// It must be called from the site update goroutine, which also updates the circuits.
type circuitPriority[T circuitPriorityLoad] struct {
	pass    []int // loadpoints still to visit in the current pass
	running bool  // a pass has been started and the regular step after it is still due
}

// next returns the index of the loadpoint to update instead of the regular one, or false if the regular step is due
func (p *circuitPriority[T]) next(loadpoints []T) (int, bool) {
	candidates := overloadedLoadpoints(loadpoints)
	if len(candidates) == 0 {
		p.pass, p.running = nil, false
		return 0, false
	}

	if !p.running {
		p.pass, p.running = candidates, true
	}

	for len(p.pass) > 0 {
		j := p.pass[0]
		p.pass = p.pass[1:]

		// skip loadpoints that stopped charging or whose circuit is no longer overloaded
		if slices.Contains(candidates, j) {
			return j, true
		}
	}

	// pass done, overload persists: one regular step, then a new pass
	p.running = false
	return 0, false
}

// overloadedLoadpoints returns the indexes of the charging loadpoints in overloaded circuits, ordered by ascending
// priority and, on equal priority, by loadpoint order
func overloadedLoadpoints[T circuitPriorityLoad](loadpoints []T) []int {
	overloaded := make(map[api.Circuit]bool) // each circuit's limits are read once per call

	var res []int
	for j, lp := range loadpoints {
		if lp.GetChargePower() > 0 && circuitOverloaded(lp.GetCircuit(), overloaded) {
			res = append(res, j)
		}
	}

	slices.SortStableFunc(res, func(a, b int) int {
		return cmp.Compare(loadpoints[a].EffectivePriority(), loadpoints[b].EffectivePriority())
	})

	return res
}

// circuitOverloaded returns true if the circuit or any of its parents exceeds a limit it reduces against
func circuitOverloaded(c api.Circuit, overloaded map[api.Circuit]bool) bool {
	if c == nil {
		return false
	}

	res, ok := overloaded[c]
	if !ok {
		if limit := c.EffectiveMaxPower(); limit != 0 && c.GetChargePower() > limit {
			res = true
		} else if limit := c.GetMaxCurrent(); limit != 0 && c.GetMaxPhaseCurrent() > limit {
			res = true
		} else {
			res = circuitOverloaded(c.GetParent(), overloaded)
		}
		overloaded[c] = res
	}

	return res
}
