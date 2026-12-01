package core

import (
	"errors"
	"math"
	"testing"

	"github.com/evcc-io/evcc/core/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// capPlant is a battery behind the cap: it takes a setpoint after deadTime cycles, moves towards it by ramp per cycle
// and at most up to limit. Its power is measured lag cycles late, the grid power is always current.
type capPlant struct {
	lag, deadTime int
	ramp          float64
	limit         func(k int) float64 // absolute power the battery delivers at most
	load          func(k int) float64 // load minus pv, positive imports
}

type capCycle struct {
	grid, setpoint float64
}

// run runs the control cycles of a constant request through the site and returns grid power and effective setpoint
// per cycle
func (p capPlant) run(t *testing.T, request float64, gridCharge, gridDischarge bool, n int) []capCycle {
	t.Helper()

	ctrl := gomock.NewController(t)
	b := powerBatteryMock(ctrl)

	var written float64
	b.power.EXPECT().SetBatteryPower(gomock.Any()).DoAndReturn(func(v float64) error {
		written = v
		return nil
	}).AnyTimes()

	site := powerSite(b.meter)
	site.batteryGridCharge, site.batteryGridDischarge = gridCharge, gridDischarge
	site.batteryPowerReleased = true

	ramp := p.ramp
	if ramp == 0 {
		ramp = 1
	}
	limit := p.limit
	if limit == nil {
		limit = func(int) float64 { return math.Inf(1) }
	}

	var (
		battery  float64
		measured = make([]float64, p.lag+1)
		commands = make([]float64, p.deadTime+1)
		res      []capCycle
	)

	for k := range n {
		grid := p.load(k) - battery

		m := limits(5000, 5000)
		m.Power = measured[len(measured)-1-p.lag]
		site.battery.Devices = []types.Measurement{m}
		site.batteriesFresh = []bool{true}
		site.gridFresh, site.gridPower = true, grid

		require.NoError(t, site.SetBatteryPowerExternal(new(request)))
		require.True(t, site.updateBatteryPower())

		res = append(res, capCycle{grid: grid, setpoint: *site.batteryPowerApplied.effective})

		commands = append(commands, written)
		target := commands[len(commands)-1-p.deadTime]
		target = max(min(target, limit(k)), -limit(k))
		battery += ramp * (target - battery)
		measured = append(measured, battery)
	}

	return res
}

func step(v ...float64) func(int) float64 {
	return func(k int) float64 {
		var res float64
		for i := 0; i+1 < len(v); i += 2 {
			if float64(k) >= v[i] {
				res = v[i+1]
			}
		}
		return res
	}
}

// reversals counts the changes of direction of the setpoint, an alternating setpoint reverses every cycle
func reversals(cc []capCycle) int {
	var res int
	for i := 2; i < len(cc); i++ {
		if d1, d2 := cc[i].setpoint-cc[i-1].setpoint, cc[i-1].setpoint-cc[i-2].setpoint; d1*d2 < 0 {
			res++
		}
	}
	return res
}

// TestCapBatteryPowerLoop runs the cap of a direction switched off in a closed loop with a battery whose measurement
// lags the grid's by a cycle, ramps or has a dead time. The cap against the measured battery power alternated
// between 0 and the full setpoint there and fed back every other cycle.
func TestCapBatteryPowerLoop(t *testing.T) {
	for _, tc := range []struct {
		name string
		capPlant
		maxFeed, sumFeed float64 // export with grid discharge off, import with grid charge off
		reversals        int
	}{
		{"lag", capPlant{lag: 1, load: step(0, 1000)}, 0, 0, 1},
		{"lag, ramp 60%", capPlant{lag: 1, ramp: 0.6, load: step(0, 1000)}, 0, 0, 0},
		{"lag, dead time", capPlant{lag: 1, deadTime: 1, load: step(0, 1000)}, 0, 0, 0},
		{"lag, battery limit", capPlant{lag: 1, limit: step(0, 1500), load: step(0, 1000)}, 0, 0, 1},
		// a load drop exports for one cycle, before it is measured
		{"lag, load steps", capPlant{lag: 1, load: step(0, 1000, 5, 2500, 10, 400)}, 1700, 1700, 1},
		// a battery held back by itself does not wind up the cap
		{"lag, battery held back", capPlant{lag: 1, limit: step(0, 500), load: step(0, 1000, 8, 0)}, 500, 1000, 0},
		{"lag, ramp, dead time, load steps", capPlant{lag: 1, ramp: 0.6, deadTime: 1, load: step(0, 1000, 5, 2500, 10, 400)}, 1600, 4000, 1},
		{"no lag", capPlant{load: step(0, 1000)}, 0, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check := func(t *testing.T, cc []capCycle, feed func(capCycle) float64) {
				var maxFeed, sumFeed float64
				for _, c := range cc {
					maxFeed = max(maxFeed, feed(c))
					sumFeed += feed(c)
				}
				assert.LessOrEqual(t, maxFeed, tc.maxFeed, cc)
				assert.LessOrEqual(t, sumFeed, tc.sumFeed, cc)
				assert.LessOrEqual(t, reversals(cc), tc.reversals, cc)
			}

			// discharge with grid discharging off: no export
			t.Run("discharge", func(t *testing.T) {
				cc := tc.run(t, 3000, true, false, 20)
				check(t, cc, func(c capCycle) float64 { return max(0, -c.grid) })
			})

			// charge with grid charging off, the load a surplus: no import
			t.Run("charge", func(t *testing.T) {
				mirrored := tc.capPlant
				mirrored.load = func(k int) float64 { return -tc.load(k) }
				cc := mirrored.run(t, -3000, false, true, 20)
				check(t, cc, func(c capCycle) float64 { return max(0, c.grid) })
			})
		})
	}
}

// TestCapBatteryPowerAlternation guards the case measured in the field: the battery's measurement a cycle late, the
// cap against it alternated between 0 and the setpoint
func TestCapBatteryPowerAlternation(t *testing.T) {
	cc := capPlant{lag: 1, load: step(0, 1000)}.run(t, 3000, true, false, 12)

	for i, c := range cc[2:] {
		assert.GreaterOrEqual(t, c.grid, 0.0, "cycle %d exports", i+2)
		assert.NotZero(t, c.setpoint, "cycle %d", i+2)
	}
}

// TestCapBatteryPowerPrevious guards which setpoint the cap follows: the one applied in the last cycle, not at the
// start of a setpoint or after a failed write, where it is grid plus battery power
func TestCapBatteryPowerPrevious(t *testing.T) {
	ctrl := gomock.NewController(t)
	b := powerBatteryMock(ctrl)

	site := powerSite(b.meter)
	site.batteryGridDischarge = false
	site.batteryPowerReleased = true

	cycle := func(grid, battery float64) {
		t.Helper()
		m := limits(5000, 5000)
		m.Power = battery
		site.battery.Devices = []types.Measurement{m}
		site.batteriesFresh = []bool{true}
		site.gridFresh, site.gridPower = true, grid
		require.NoError(t, site.SetBatteryPowerExternal(new(3000.0)))
		require.True(t, site.updateBatteryPower())
	}

	// start: grid plus battery power
	b.power.EXPECT().SetBatteryPower(1000.0)
	cycle(1000, 0)

	// the battery still measured at 0: export lowers the previous setpoint by its amount
	b.power.EXPECT().SetBatteryPower(800.0)
	cycle(-200, 0)

	// import raises it by half, the battery delivering it
	b.power.EXPECT().SetBatteryPower(1000.0)
	cycle(400, 800)

	// within the deadband it stays
	b.power.EXPECT().SetBatteryPower(1000.0)
	cycle(30, 1000)
	assert.Equal(t, 1000.0, *site.batteryPowerApplied.effective)

	// a failed write: grid plus battery power in the next cycle
	b.power.EXPECT().SetBatteryPower(1200.0).Return(errors.New("timeout"))
	cycle(400, 1000)
	b.power.EXPECT().SetBatteryPower(500.0)
	cycle(-500, 1000)

	// the battery delivers less than the setpoint: not raised
	b.power.EXPECT().SetBatteryPower(500.0)
	cycle(300, 200)
	assert.Equal(t, 500.0, *site.batteryPowerApplied.effective)

	// nor held within the deadband: its own power
	b.power.EXPECT().SetBatteryPower(220.0)
	cycle(20, 200)

	// ended and started again: grid plus battery power
	require.NoError(t, site.SetBatteryPowerExternal(nil))
	b.mode.EXPECT().SetBatteryMode(gomock.Any()).AnyTimes()
	site.updateBatteryPower()
	b.power.EXPECT().SetBatteryPower(2000.0)
	cycle(1800, 200)
}

// TestBatteryPowerDeadband guards that an uncapped setpoint that changed by less than the deadband is not written
// again, while 0, a change of direction and a cap always are
func TestBatteryPowerDeadband(t *testing.T) {
	ctrl := gomock.NewController(t)
	b := powerBatteryMock(ctrl)

	var writes []float64
	b.power.EXPECT().SetBatteryPower(gomock.Any()).DoAndReturn(func(v float64) error {
		writes = append(writes, v)
		return nil
	}).AnyTimes()

	site := powerSite(b.meter)
	site.batteryPowerReleased = true
	site.battery.Devices = []types.Measurement{limits(5000, 5000)}
	site.batteriesFresh = []bool{true}
	site.gridFresh = true

	for _, tc := range []struct {
		request, effective float64
	}{
		{1000, 1000},
		{1030, 1000}, // within the deadband
		{970, 1000},
		{1049, 1000},
		{1050, 1050}, // outside
		{20, 20},
		{0, 0},     // 0 always
		{-20, -20}, // direction always
		{20, 20},
		{6000, 5000}, // capped
		{4980, 4980}, // the last one capped
	} {
		require.NoError(t, site.SetBatteryPowerExternal(new(tc.request)))
		require.True(t, site.updateBatteryPower())
		assert.Equal(t, tc.effective, *site.batteryPowerApplied.effective, "request %v", tc.request)
		assert.Equal(t, tc.request, *site.batteryPowerApplied.requested)
		assert.Equal(t, tc.effective, writes[len(writes)-1], "request %v", tc.request)
	}
}
