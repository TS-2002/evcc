package core

import "github.com/evcc-io/evcc/api"

// circuitPriorityLoad is the part of a loadpoint used to pick the next loadpoint while a circuit is overloaded
type circuitPriorityLoad interface {
	GetCircuit() api.Circuit
	GetChargePower() float64
	EffectivePriority() int
}

// nextLoadpointIndex returns the index of the loadpoint to update next. Regularly this is the loadpoint at index next.
// While a circuit exceeds its power or current limit, the charging loadpoint with the lowest priority in an
// overloaded circuit or its children is returned instead, so it is reduced first. On equal priority the loadpoint
// coming first in regular order, starting at next, wins.
func nextLoadpointIndex[T circuitPriorityLoad](loadpoints []T, next int) int {
	res, prio, found := next, 0, false

	for k := range loadpoints {
		i := (next + k) % len(loadpoints)
		lp := loadpoints[i]

		if lp.GetChargePower() <= 0 || !circuitOverloaded(lp.GetCircuit()) {
			continue
		}

		if p := lp.EffectivePriority(); !found || p < prio {
			res, prio, found = i, p, true
		}
	}

	return res
}

// circuitOverloaded returns true if the circuit or any of its parents exceeds its power or current limit
func circuitOverloaded(c api.Circuit) bool {
	for ; c != nil; c = c.GetParent() {
		if limit := c.EffectiveMaxPower(); limit != 0 && c.GetChargePower() > limit {
			return true
		}
		if limit := c.GetMaxCurrent(); limit != 0 && c.GetMaxPhaseCurrent() > limit {
			return true
		}
	}
	return false
}
