package core

import (
	"testing"

	"github.com/evcc-io/evcc/api"
	"github.com/stretchr/testify/assert"
)

type priorityCircuit struct {
	api.Circuit
	parent              api.Circuit
	power, maxPower     float64
	current, maxCurrent float64
	reads               int
}

func (c *priorityCircuit) GetParent() api.Circuit {
	if c.parent == nil {
		return nil
	}
	return c.parent
}
func (c *priorityCircuit) EffectiveMaxPower() float64  { c.reads++; return c.maxPower }
func (c *priorityCircuit) GetChargePower() float64     { return c.power }
func (c *priorityCircuit) GetMaxCurrent() float64      { return c.maxCurrent }
func (c *priorityCircuit) GetMaxPhaseCurrent() float64 { return c.current }

type priorityLoad struct {
	circuit  api.Circuit
	power    float64
	priority int
}

func (lp *priorityLoad) GetCircuit() api.Circuit { return lp.circuit }
func (lp *priorityLoad) GetChargePower() float64 { return lp.power }
func (lp *priorityLoad) EffectivePriority() int  { return lp.priority }

// run returns the loadpoints updated in n steps, taking the regular step from index i like the site loop
func (p *circuitPriority[T]) run(lps []T, i *int, n int, step func()) []int {
	var res []int
	for range n {
		j, ok := p.next(lps)
		if !ok {
			j = *i
			*i = (*i + 1) % len(lps)
		}
		res = append(res, j)
		if step != nil {
			step()
		}
	}
	return res
}

func TestCircuitPriority(t *testing.T) {
	overloaded := func() *priorityCircuit { return &priorityCircuit{power: 12000, maxPower: 10000} }
	ok := &priorityCircuit{power: 8000, maxPower: 10000}

	t.Run("persistent overload: one pass, one regular step, new pass", func(t *testing.T) {
		c := overloaded()
		lps := []*priorityLoad{{c, 5000, 2}, {c, 5000, 0}, {c, 5000, 1}}
		var p circuitPriority[*priorityLoad]
		i := 0
		assert.Equal(t, []int{1, 2, 0, 0, 1, 2, 0, 1}, p.run(lps, &i, 8, nil))
		assert.Equal(t, 2, i)
	})

	t.Run("overload ends after first reduction: regular order resumes in place", func(t *testing.T) {
		c := overloaded()
		lps := []*priorityLoad{{c, 5000, 2}, {c, 5000, 1}, {c, 5000, 0}}
		var p circuitPriority[*priorityLoad]
		i := 1
		assert.Equal(t, []int{2, 1, 2, 0}, p.run(lps, &i, 4, func() { c.power = 9000 }))
	})

	t.Run("stuck lowest priority loadpoint is not picked twice in a row", func(t *testing.T) {
		c := overloaded()
		lps := []*priorityLoad{{c, 5000, 0}, {c, 5000, 1}}
		var p circuitPriority[*priorityLoad]
		i := 0
		// loadpoint 0 keeps drawing power: the pass moves on to loadpoint 1 anyway
		assert.Equal(t, []int{0, 1}, p.run(lps, &i, 2, nil))
	})

	t.Run("permanent overload with stuck loadpoints starves no loadpoint", func(t *testing.T) {
		// circuit power never drops, e.g. a stale meter value or loadpoints that cannot be reduced
		c := overloaded()
		lps := []*priorityLoad{{c, 5000, 1}, {c, 5000, 0}, {c, 0, 0}, {ok, 5000, 0}}
		var p circuitPriority[*priorityLoad]
		i := 0
		// each loadpoint is updated within (charging loadpoints + 1) * loadpoints steps
		assert.Equal(t, []int{1, 0, 0, 1, 0, 1, 1, 0, 2, 1, 0, 3}, p.run(lps, &i, 12, nil))
	})

	t.Run("equal priority follows loadpoint order", func(t *testing.T) {
		c := overloaded()
		lps := []*priorityLoad{{c, 5000, 0}, {c, 0, 0}, {c, 5000, 0}, {c, 5000, 0}}
		var p circuitPriority[*priorityLoad]
		i := 2
		assert.Equal(t, []int{0, 2, 3, 2}, p.run(lps, &i, 4, nil))
	})

	t.Run("no charging loadpoint keeps regular order", func(t *testing.T) {
		c := overloaded()
		lps := []*priorityLoad{{c, 0, 1}, {c, 0, 0}, {ok, 5000, 0}, {nil, 5000, 0}}
		var p circuitPriority[*priorityLoad]
		i := 0
		assert.Equal(t, []int{0, 1, 2, 3, 0}, p.run(lps, &i, 5, nil))
	})

	t.Run("overloaded parent selects loadpoints of its child", func(t *testing.T) {
		parent := &priorityCircuit{current: 40, maxCurrent: 32}
		child := &priorityCircuit{parent: parent}
		lps := []*priorityLoad{{ok, 5000, 0}, {child, 5000, 2}, {child, 5000, 1}}
		var p circuitPriority[*priorityLoad]
		i := 0
		assert.Equal(t, []int{2, 1, 0, 2}, p.run(lps, &i, 4, nil))
	})

	t.Run("loadpoint that stops charging is skipped in the pass", func(t *testing.T) {
		c := overloaded()
		lps := []*priorityLoad{{c, 5000, 0}, {c, 5000, 1}, {c, 5000, 2}}
		var p circuitPriority[*priorityLoad]
		i := 0
		assert.Equal(t, []int{0, 2, 0}, p.run(lps, &i, 3, func() { lps[1].power = 0 }))
	})

	t.Run("circuit limits are read once per step", func(t *testing.T) {
		parent := &priorityCircuit{current: 40, maxCurrent: 32}
		c := &priorityCircuit{parent: parent}
		lps := []*priorityLoad{{c, 5000, 0}, {c, 5000, 1}, {c, 5000, 2}}
		var p circuitPriority[*priorityLoad]
		p.next(lps)
		assert.Equal(t, 1, c.reads)
		assert.Equal(t, 1, parent.reads)
	})
}
