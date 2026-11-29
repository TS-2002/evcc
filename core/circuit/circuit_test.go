package circuit

import (
	"errors"
	"testing"
	"time"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/util"
	"github.com/evcc-io/evcc/util/grid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

type circuitTest struct {
	// current values for parent, circuit 1, circuit 2
	p, c1, c2 float64
	// old/new demand values and allowed result
	old, new, res float64
}

func circuitTests() []circuitTest {
	return []circuitTest{
		// no load
		{0, 0, 0, 0, 0, 0}, // =
		{0, 0, 0, 0, 1, 1}, // +
		{0, 0, 0, 0, 2, 1}, // +
		{0, 0, 0, 1, 1, 1}, // =

		// circuit 1 loaded
		{0, 1, 0, 0, 0, 0}, // =
		{0, 1, 0, 0, 1, 0}, // +
		{0, 1, 0, 0, 2, 0}, // +
		{0, 1, 0, 1, 1, 1}, // =
		{0, 1, 0, 2, 1, 1}, // -

		// circuit 1 overloaded
		{0, 2, 0, 0, 0, 0}, // =
		{0, 2, 0, 0, 1, 0}, // +
		{0, 2, 0, 1, 1, 0}, // =
		{0, 2, 0, 2, 2, 1}, // =
		{0, 2, 0, 2, 3, 1}, // +
		{0, 2, 0, 2, 1, 1}, // -

		{0, 1.1, 0, 2, 1, 1}, // -
		{0, 1.1, 0, 1, 0, 0}, // -

		// parent loaded
		{1, 0, 0, 0, 0, 0}, // =
		{1, 0, 0, 0, 1, 0}, // +
		{1, 0, 0, 0, 2, 0}, // +
		{1, 0, 0, 1, 1, 1}, // =
		{1, 0, 0, 2, 1, 1}, // -

		// parent overloaded
		{2, 0, 0, 0, 0, 0}, // =
		{2, 0, 0, 0, 1, 0}, // +
		{2, 0, 0, 1, 1, 0}, // =
		{2, 0, 0, 2, 2, 1}, // =
		{2, 0, 0, 2, 3, 1}, // +
		{2, 0, 0, 2, 1, 1}, // -

		{1.1, 0, 0, 2, 1, 1}, // -
		{1.1, 0, 0, 1, 0, 0}, // -

		// negative load
		{-1, -1, 0, 0, 2, 2}, // +
	}
}

func TestCircuitPower(t *testing.T) {
	log := util.NewLogger("foo")

	circ := func(t *testing.T, ctrl *gomock.Controller, maxP float64) (*Circuit, *api.MockMeter) {
		m := api.NewMockMeter(ctrl)
		c, err := New(log, "foo", 0, maxP, m, 0)
		require.NoError(t, err)
		return c, m
	}

	for _, tc := range circuitTests() {
		ctrl := gomock.NewController(t)

		pc, pm := circ(t, ctrl, 1)
		c1, cm1 := circ(t, ctrl, 1)
		c2, cm2 := circ(t, ctrl, 1)

		c1.setParent(pc)
		c2.setParent(pc)

		// update meters
		pm.EXPECT().CurrentPower().Return(tc.p, nil)
		cm1.EXPECT().CurrentPower().Return(tc.c1, nil)
		cm2.EXPECT().CurrentPower().Return(tc.c2, nil)
		require.NoError(t, pc.Update(nil))

		assert.Equal(t, tc.res, c1.ValidatePower(tc.old, tc.new), tc)

		ctrl.Finish()
	}
}

func TestCircuitCurrents(t *testing.T) {
	log := util.NewLogger("foo")

	type combined struct {
		*api.MockMeter
		*api.MockPhaseCurrents
	}
	circ := func(t *testing.T, ctrl *gomock.Controller, maxC float64) (*Circuit, combined) {
		m := combined{
			api.NewMockMeter(ctrl),
			api.NewMockPhaseCurrents(ctrl),
		}
		c, err := New(log, "foo", maxC, 0, m, 0)
		require.NoError(t, err)
		return c, m
	}

	for _, tc := range circuitTests() {
		ctrl := gomock.NewController(t)

		pc, pm := circ(t, ctrl, 1)
		c1, cm1 := circ(t, ctrl, 1)
		c2, cm2 := circ(t, ctrl, 1)

		c1.setParent(pc)
		c2.setParent(pc)

		// update meters
		pm.MockMeter.EXPECT().CurrentPower().AnyTimes().Return(0.0, nil)
		cm1.MockMeter.EXPECT().CurrentPower().AnyTimes().Return(0.0, nil)
		cm2.MockMeter.EXPECT().CurrentPower().AnyTimes().Return(0.0, nil)
		pm.MockPhaseCurrents.EXPECT().Currents().Return(tc.p, tc.p, tc.p, nil)
		cm1.MockPhaseCurrents.EXPECT().Currents().Return(tc.c1, tc.c1, tc.c1, nil)
		cm2.MockPhaseCurrents.EXPECT().Currents().Return(tc.c2, tc.c2, tc.c2, nil)
		require.NoError(t, pc.Update(nil))

		assert.Equal(t, tc.res, c1.ValidateCurrent(tc.old, tc.new), tc)

		ctrl.Finish()
	}
}

// TestHEMSConsumptionClamp verifies that ValidatePower clamps against the
// HEMS consumption limit when one is registered on the root circuit.
func TestHEMSConsumptionClamp(t *testing.T) {
	log := util.NewLogger("foo")

	for _, tc := range []struct {
		name      string
		maxPower  float64
		hemsLimit float64
		request   float64
		want      float64
	}{
		{"no hems, no max", 0, 0, 9000, 9000},
		{"no hems, max set", 5000, 0, 9000, 5000},
		{"hems below max", 5000, 4200, 9000, 4200},
		{"hems above max", 5000, 9000, 9000, 5000},
		{"hems but no user max", 0, 4200, 9000, 4200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := New(log, "root", 0, tc.maxPower, nil, 0)
			require.NoError(t, err)

			if tc.hemsLimit > 0 {
				ctrl := gomock.NewController(t)
				hems := api.NewMockHEMS(ctrl)
				hems.EXPECT().MaxConsumptionPower().Return(&tc.hemsLimit).AnyTimes()
				c.hems = hems
			}

			assert.Equal(t, tc.want, c.ValidatePower(0, tc.request))
		})
	}
}

type failingPowers struct{}

func (failingPowers) Powers() (float64, float64, float64, error) {
	return 0, 0, 0, errors.New("powers failed")
}

// TestCircuitPowersFailure verifies that failing phase powers fall back to unsigned currents
// and that a failing child does not leave its parent stale
func TestCircuitPowersFailure(t *testing.T) {
	log := util.NewLogger("foo")
	ctrl := gomock.NewController(t)

	pm := api.NewMockMeter(ctrl)
	pc, err := New(log, "parent", 0, 0, pm, time.Minute)
	require.NoError(t, err)

	cm := struct {
		*api.MockMeter
		*api.MockPhaseCurrents
		failingPowers
	}{api.NewMockMeter(ctrl), api.NewMockPhaseCurrents(ctrl), failingPowers{}}
	c, err := New(log, "child", 16, 0, cm, time.Minute)
	require.NoError(t, err)
	c.setParent(pc)

	pm.EXPECT().CurrentPower().Return(1000.0, nil)
	cm.MockMeter.EXPECT().CurrentPower().Return(0.0, nil)
	cm.MockPhaseCurrents.EXPECT().Currents().Return(2.0, 5.0, 1.0, nil)

	require.ErrorContains(t, pc.Update(nil), "circuit powers")
	assert.Equal(t, 5.0, c.GetMaxPhaseCurrent(), "unsigned current")
	assert.Equal(t, 1000.0, pc.GetChargePower(), "parent updated")
}

// TestCircuitReservation guards andig's example: 10 kW circuit, 2 kW house, a battery granted 5 kW grid charging
// leaves only 3 kW for a car in the same cycle, before the meter shows the battery. The next cycle measures again.
func TestCircuitReservation(t *testing.T) {
	ctrl := gomock.NewController(t)

	m := api.NewMockMeter(ctrl)
	c, err := New(util.NewLogger("foo"), "foo", 0, 10000, m, 0)
	require.NoError(t, err)

	m.EXPECT().CurrentPower().Return(2000.0, nil)
	require.NoError(t, c.Update(nil))

	// battery granted and reserved
	assert.Equal(t, 5000.0, c.ValidatePower(0, 5000))
	c.Reserve(5000, 0)

	// car is offered the rest
	assert.Equal(t, 3000.0, c.ValidatePower(0, 11000))

	// next cycle: the meter shows the charging battery, the reservation is gone
	m.EXPECT().CurrentPower().Return(7000.0, nil)
	require.NoError(t, c.Update(nil))
	assert.Equal(t, 3000.0, c.ValidatePower(0, 11000))
}

// TestCircuitReservationParent guards that a reservation in a child also counts in its parents and that
// current is reserved like power
func TestCircuitReservationParent(t *testing.T) {
	ctrl := gomock.NewController(t)

	// meterless parent sums its children
	parent, err := New(util.NewLogger("foo"), "parent", 32, 10000, nil, 0)
	require.NoError(t, err)

	cm := api.NewMockMeter(ctrl)
	child, err := New(util.NewLogger("foo"), "child", 0, 0, cm, 0)
	require.NoError(t, err)
	require.NoError(t, child.setParent(parent))

	other, err := New(util.NewLogger("foo"), "other", 0, 0, nil, 0)
	require.NoError(t, err)
	require.NoError(t, other.setParent(parent))

	cm.EXPECT().CurrentPower().Return(0.0, nil)
	require.NoError(t, parent.Update(nil))

	child.Reserve(6000, 20)

	// a sibling sees the parent's reservation
	assert.Equal(t, 4000.0, other.ValidatePower(0, 11000))
	assert.Equal(t, 12.0, other.ValidateCurrent(0, 16))
}

// TestCircuitValidateSignedPower guards the signed validation of a battery against import and export headroom
// (spec S3.4, acceptance criteria of step 3)
func TestCircuitValidateSignedPower(t *testing.T) {
	for _, tc := range []struct {
		name      string
		meterless bool
		maxExport float64
		power     float64 // measured circuit power, negative exports
		old, new  float64 // participant power, negative feeds
		expect    float64
	}{
		{"grid charging, headroom 3 kW, request 5 kW", false, 0, 7000, 0, 5000, 3000},
		{"overloaded circuit asks for discharging", false, 0, 12000, 0, 0, -2000},
		{"export limit 2 kW, measured 1 kW export, 5 kW discharge request adds at most 1 kW", false, 2000, -1000, 0, -5000, -1000},
		{"export overhang reduces discharging", false, 2000, -3000, -4000, -4000, -3000},
		{"no export limit allows full discharging", false, 0, -1000, 0, -5000, -5000},
		{"meterless circuit never asks for discharging", true, 0, 12000, 0, 0, 0},
		{"meterless circuit does not cap discharging", true, 2000, 0, 0, -5000, -5000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)

			var meter api.Meter
			var lp []api.CircuitLoad
			if !tc.meterless {
				m := api.NewMockMeter(ctrl)
				m.EXPECT().CurrentPower().Return(tc.power, nil)
				meter = m
			}

			c, err := New(util.NewLogger("foo"), "foo", 0, 10000, meter, 0)
			require.NoError(t, err)
			c.SetMaxExportPower(tc.maxExport)

			if tc.meterless {
				lp = []api.CircuitLoad{fakeLoad{c, tc.power}}
			}

			require.NoError(t, c.Update(lp))
			assert.Equal(t, tc.expect, c.ValidateSignedPower(tc.old, tc.new))
		})
	}
}

// TestCircuitValidateSignedPowerParent guards that the smaller headroom of circuit and parents wins
func TestCircuitValidateSignedPowerParent(t *testing.T) {
	ctrl := gomock.NewController(t)

	pm := api.NewMockMeter(ctrl)
	parent, err := New(util.NewLogger("foo"), "parent", 0, 6000, pm, 0)
	require.NoError(t, err)

	cm := api.NewMockMeter(ctrl)
	child, err := New(util.NewLogger("foo"), "child", 0, 10000, cm, 0)
	require.NoError(t, err)
	require.NoError(t, child.setParent(parent))

	pm.EXPECT().CurrentPower().Return(2000.0, nil)
	cm.EXPECT().CurrentPower().Return(1000.0, nil)
	require.NoError(t, parent.Update(nil))

	// child allows 9 kW, parent 4 kW
	assert.Equal(t, 4000.0, child.ValidateSignedPower(0, 5000))
}

// TestCircuitBlind guards that a circuit whose meter timed out reports blind and allows no increase
func TestCircuitBlind(t *testing.T) {
	ctrl := gomock.NewController(t)

	m := api.NewMockMeter(ctrl)
	c, err := New(util.NewLogger("foo"), "foo", 0, 10000, m, time.Nanosecond)
	require.NoError(t, err)

	m.EXPECT().CurrentPower().Return(0.0, errors.New("timeout")).AnyTimes()
	time.Sleep(time.Millisecond)
	assert.Error(t, c.Update(nil))

	assert.True(t, c.Blind())
	assert.Equal(t, 1000.0, c.ValidateSignedPower(1000, 5000))
	assert.Equal(t, -2000.0, c.ValidateSignedPower(1000, -2000))
}

// fakeLoad is a loadpoint drawing a fixed power on a circuit
type fakeLoad struct {
	circuit api.Circuit
	power   float64
}

func (l fakeLoad) GetCircuit() api.Circuit     { return l.circuit }
func (l fakeLoad) GetChargePower() float64     { return l.power }
func (l fakeLoad) GetMaxPhaseCurrent() float64 { return 0 }

// TestCircuitValidateSignedCurrentExport guards that a fuse is protected in both directions: 16 A fuse, PV feeds
// 8 kW (about 11.6 A per phase), a battery discharge request of 5 kW is capped to the remaining 4.4 A per phase
func TestCircuitValidateSignedCurrentExport(t *testing.T) {
	ctrl := gomock.NewController(t)

	type combined struct {
		*api.MockMeter
		*api.MockPhaseCurrents
		fixedPowers
	}
	m := combined{api.NewMockMeter(ctrl), api.NewMockPhaseCurrents(ctrl), fixedPowers{-8000.0 / 3}}

	c, err := New(util.NewLogger("foo"), "foo", 16, 0, m, 0)
	require.NoError(t, err)

	i := grid.PowerToCurrent(8000, 3)
	m.MockMeter.EXPECT().CurrentPower().Return(-8000.0, nil)
	m.MockPhaseCurrents.EXPECT().Currents().Return(i, i, i, nil)
	require.NoError(t, c.Update(nil))

	// discharging 5 kW would feed about 7.2 A more on each phase
	assert.InDelta(t, -(16 - i), c.ValidateSignedCurrent(0, -grid.PowerToCurrent(5000, 3)), 1e-9)

	// charging is not limited by the export side
	assert.Equal(t, 10.0, c.ValidateSignedCurrent(0, 10))
}

// fixedPowers reports the same power on each phase
type fixedPowers struct{ p float64 }

func (f fixedPowers) Powers() (float64, float64, float64, error) { return f.p, f.p, f.p, nil }

// TestCircuitValidateSignedCurrentUnsigned guards that unsigned phase currents never ask for discharging: an export
// read as consumption must not be amplified by the battery
func TestCircuitValidateSignedCurrentUnsigned(t *testing.T) {
	ctrl := gomock.NewController(t)

	type combined struct {
		*api.MockMeter
		*api.MockPhaseCurrents
	}
	m := combined{api.NewMockMeter(ctrl), api.NewMockPhaseCurrents(ctrl)}

	c, err := New(util.NewLogger("foo"), "foo", 16, 0, m, 0)
	require.NoError(t, err)

	// 12 kW export with 18 A per phase, currents without sign
	m.MockMeter.EXPECT().CurrentPower().Return(-12000.0, nil)
	m.MockPhaseCurrents.EXPECT().Currents().Return(18.0, 18.0, 18.0, nil)
	require.NoError(t, c.Update(nil))

	// idle battery: neither asked to discharge nor capped while discharging
	assert.Equal(t, 0.0, c.ValidateSignedCurrent(0, 5))
	assert.Equal(t, -7.0, c.ValidateSignedCurrent(0, -7))
}

// limit is a fixed consumption limiter, nil = no statement
type limit struct{ v *float64 }

func (l limit) MaxConsumptionPower() *float64 { return l.v }

func limitOf(v float64) limit { return limit{&v} }

// meteredRoot returns a root circuit measuring power, with phase currents when current is set
func meteredRoot(t *testing.T, ctrl *gomock.Controller, maxCurrent, maxPower, power, current float64) *Circuit {
	t.Helper()

	m := api.NewMockMeter(ctrl)
	m.EXPECT().CurrentPower().Return(power, nil).AnyTimes()

	var meter api.Meter = m
	if maxCurrent > 0 {
		pc := api.NewMockPhaseCurrents(ctrl)
		pc.EXPECT().Currents().Return(current, current, current, nil).AnyTimes()
		meter = &struct {
			api.Meter
			api.PhaseCurrents
		}{m, pc}
	}

	c, err := New(util.NewLogger("foo"), "root", maxCurrent, maxPower, meter, 0)
	require.NoError(t, err)
	require.NoError(t, c.Update(nil))
	return c
}

// TestCircuitImportLimiter guards that the grid import limit lowers planning and load management and that its slot
// budget lowers load management only, like evcc-io/evcc#35251
func TestCircuitImportLimiter(t *testing.T) {
	for _, tc := range []struct {
		name            string
		maxPower        float64
		hems            *float64
		target, budget  limit
		effective, load float64
	}{
		{"none", 50000, nil, limit{}, limit{}, 50000, 50000},
		{"target below max power", 50000, nil, limitOf(45000), limit{}, 45000, 45000},
		{"target above max power", 50000, nil, limitOf(60000), limit{}, 50000, 50000},
		{"budget lowers load management only", 50000, nil, limitOf(45000), limitOf(30000), 45000, 30000},
		{"exhausted budget is 1 W, never no limit", 50000, nil, limitOf(45000), limitOf(1), 45000, 1},
		{"0 means no limit", 50000, nil, limitOf(0), limitOf(0), 50000, 50000},
		{"hems lower than target", 50000, new(40000.0), limitOf(45000), limit{}, 40000, 40000},
		{"target without max power", 0, nil, limitOf(45000), limitOf(30000), 45000, 30000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)

			c, err := New(util.NewLogger("foo"), "root", 0, tc.maxPower, nil, 0)
			require.NoError(t, err)

			if tc.hems != nil {
				hems := api.NewMockHEMS(ctrl)
				hems.EXPECT().MaxConsumptionPower().Return(tc.hems).AnyTimes()
				c.SetHEMS(hems)
			}
			c.SetImportLimiter(tc.target, tc.budget)

			assert.Equal(t, tc.effective, c.EffectiveMaxPower())
			assert.Equal(t, tc.load, c.ImportLimit())
		})
	}
}

// TestCircuitImportBudgetSigned guards W1: the battery's signed validation reads the slot budget, an overdrawn slot
// lowers its charging to the budget
func TestCircuitImportBudgetSigned(t *testing.T) {
	ctrl := gomock.NewController(t)

	// 50 kW fuse, G 45 kW, slot overdrawn: 20 kW left as budget, 15 kW measured incl. the battery's 5 kW charging
	c := meteredRoot(t, ctrl, 0, 50000, 15000, 0)
	c.SetImportLimiter(limitOf(45000), limitOf(20000))

	assert.Equal(t, 10000.0, c.ValidateSignedPower(5000, 20000), "battery charges up to the budget")
	assert.Equal(t, 5000.0, c.ValidatePower(0, 20000), "loadpoint gets the rest of the budget")
}

// TestCircuitDischargeNeverRelievesFuse guards T4/U2: a discharging battery relieves the import limit, loadpoints
// are never offered headroom over the fuse
func TestCircuitDischargeNeverRelievesFuse(t *testing.T) {
	for _, tc := range []struct {
		name      string
		target    float64 // grid import limit, 0 = none
		measured  float64
		discharge float64
		old, new  float64
		expect    float64
	}{
		// 50 kW fuse, G 45, house 20, car 20, battery discharges 10 (measured 30): at most min(45 - 30, 50 - 40) = 10 more
		{"car gets at most 10 kW more", 45000, 30000, 10000, 20000, 40000, 30000},
		// 50 kW fuse, G 45, car 40, house 20, battery discharges 15 (measured 45): lowered to 50 - (45 + 15) = -10 => 30
		{"car lowered to 30 kW", 45000, 45000, 15000, 40000, 40000, 30000},
		{"without discharge the fuse is the limit", 0, 30000, 0, 20000, 40000, 40000},
		{"without import limit the fuse still counts the discharge", 0, 30000, 10000, 20000, 40000, 30000},
		{"discharge relieves the import limit below the fuse", 30000, 20000, 5000, 0, 20000, 10000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)

			c := meteredRoot(t, ctrl, 0, 50000, tc.measured, 0)
			if tc.target > 0 {
				c.SetImportLimiter(limitOf(tc.target), limit{})
			}
			c.SetBatteryDischarge(tc.discharge, 0)

			assert.Equal(t, tc.expect, c.ValidatePower(tc.old, tc.new))
		})
	}
}

// TestCircuitDischargeNeverRelievesFuseCurrent guards V1: the fuse is a current, the batteries' discharge current
// never makes headroom for loadpoints
func TestCircuitDischargeNeverRelievesFuseCurrent(t *testing.T) {
	ctrl := gomock.NewController(t)

	// 63 A fuse, 40 A measured, the battery discharges 20 A: at most 63 - 60 = 3 A more
	c := meteredRoot(t, ctrl, 63, 0, 0, 40)
	c.SetBatteryDischarge(0, 20)
	assert.Equal(t, 19.0, c.ValidateCurrent(16, 32))

	// the next cycle records the discharge anew
	require.NoError(t, c.Update(nil))
	assert.Equal(t, 32.0, c.ValidateCurrent(16, 32))
}

// TestCircuitDischargeParent guards that parents record the discharge of a battery in a sub circuit
func TestCircuitDischargeParent(t *testing.T) {
	ctrl := gomock.NewController(t)

	root := meteredRoot(t, ctrl, 0, 50000, 30000, 0)

	sub, err := New(util.NewLogger("foo"), "sub", 0, 0, nil, 0)
	require.NoError(t, err)
	require.NoError(t, sub.setParent(root))

	sub.SetBatteryDischarge(10000, 0)
	assert.Equal(t, 30000.0, sub.ValidatePower(20000, 40000))
}
