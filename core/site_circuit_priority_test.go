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
}

func (c *priorityCircuit) GetParent() api.Circuit {
	if c.parent == nil {
		return nil
	}
	return c.parent
}
func (c *priorityCircuit) EffectiveMaxPower() float64  { return c.maxPower }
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

func TestNextLoadpointIndex(t *testing.T) {
	overloaded := &priorityCircuit{power: 12000, maxPower: 10000}
	ok := &priorityCircuit{power: 8000, maxPower: 10000}

	// regular order, as without circuits
	order := func(lps []*priorityLoad) []int {
		var res []int
		for i := range lps {
			res = append(res, nextLoadpointIndex(lps, i))
		}
		return res
	}

	t.Run("overload picks lowest priority", func(t *testing.T) {
		lps := []*priorityLoad{
			{overloaded, 5000, 1},
			{overloaded, 5000, 0},
		}
		assert.Equal(t, 1, nextLoadpointIndex(lps, 0))
		assert.Equal(t, 1, nextLoadpointIndex(lps, 1))
	})

	t.Run("lowest priority not charging picks next priority", func(t *testing.T) {
		lps := []*priorityLoad{
			{overloaded, 5000, 2},
			{overloaded, 0, 0},
			{overloaded, 5000, 1},
		}
		assert.Equal(t, 2, nextLoadpointIndex(lps, 0))
	})

	t.Run("no overload keeps regular order", func(t *testing.T) {
		lps := []*priorityLoad{
			{ok, 5000, 1},
			{ok, 5000, 0},
			{nil, 5000, 0},
		}
		assert.Equal(t, []int{0, 1, 2}, order(lps))
	})

	t.Run("equal priority picks next charging in regular order", func(t *testing.T) {
		lps := []*priorityLoad{
			{overloaded, 5000, 0},
			{overloaded, 0, 0},
			{overloaded, 5000, 0},
		}
		assert.Equal(t, 0, nextLoadpointIndex(lps, 0))
		assert.Equal(t, 2, nextLoadpointIndex(lps, 1))
		assert.Equal(t, 2, nextLoadpointIndex(lps, 2))
	})

	t.Run("overload without charging loadpoint keeps regular order", func(t *testing.T) {
		lps := []*priorityLoad{
			{overloaded, 0, 1},
			{overloaded, 0, 0},
		}
		assert.Equal(t, []int{0, 1}, order(lps))
	})

	t.Run("overloaded parent and current limit", func(t *testing.T) {
		parent := &priorityCircuit{current: 40, maxCurrent: 32}
		child := &priorityCircuit{parent: parent}
		lps := []*priorityLoad{
			{ok, 5000, 0},
			{child, 5000, 2},
			{child, 5000, 1},
		}
		assert.Equal(t, 2, nextLoadpointIndex(lps, 0))
	})
}
