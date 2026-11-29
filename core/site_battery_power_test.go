package core

import (
	"math"
	"testing"
	"time"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/core/circuit"
	"github.com/evcc-io/evcc/core/types"
	"github.com/evcc-io/evcc/util"
	"github.com/evcc-io/evcc/util/config"
	"github.com/evcc-io/evcc/util/grid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// powerBattery is a battery meter with mode control, power setpoint and power limits
func powerBattery(ctrl *gomock.Controller) (api.Meter, *api.MockBatteryController, *api.MockBatteryPowerController) {
	batCon := batteryControllerMock(ctrl)
	batPow := api.NewMockBatteryPowerController(ctrl)

	return &struct {
		api.Meter
		api.BatteryController
		api.BatteryPowerController
		api.BatteryPowerLimiter
	}{
		BatteryController:      batCon,
		BatteryPowerController: batPow,
		BatteryPowerLimiter:    &mockBatteryPowerLimiter{charge: 5000, discharge: 3000},
	}, batCon, batPow
}

// metered root circuit with a power limit of 10 kW
func powerCircuit(ctrl *gomock.Controller, power float64) *api.MockCircuit {
	return powerCircuitFunc(ctrl, func() float64 { return power })
}

// metered root circuit with a power limit of 10 kW, validating and reserving like the circuit
func powerCircuitFunc(ctrl *gomock.Controller, power func() float64) *api.MockCircuit {
	c := api.NewMockCircuit(ctrl)
	c.EXPECT().GetParent().Return(nil).AnyTimes()
	c.EXPECT().GetTitle().Return("root").AnyTimes()
	c.EXPECT().HasMeter().Return(true).AnyTimes()
	c.EXPECT().EffectiveMaxPower().Return(10000.0).AnyTimes()
	c.EXPECT().GetChargePower().DoAndReturn(power).AnyTimes()
	c.EXPECT().GetMaxCurrent().Return(0.0).AnyTimes()
	c.EXPECT().GetMaxPhaseCurrent().Return(0.0).AnyTimes()
	c.EXPECT().ValidatePower(gomock.Any(), gomock.Any()).DoAndReturn(func(old, new float64) float64 {
		return min(new, max(0, old+10000-power()))
	}).AnyTimes()
	c.EXPECT().ValidateCurrent(gomock.Any(), gomock.Any()).DoAndReturn(func(_, new float64) float64 { return new }).AnyTimes()
	c.EXPECT().ValidateSignedPower(gomock.Any(), gomock.Any()).DoAndReturn(func(old, new float64) float64 {
		return min(new, old+10000-power())
	}).AnyTimes()
	c.EXPECT().ValidateSignedCurrent(gomock.Any(), gomock.Any()).DoAndReturn(func(_, new float64) float64 { return new }).AnyTimes()
	c.EXPECT().Blind().DoAndReturn(func() bool { return power() >= math.MaxFloat64/2 }).AnyTimes()
	c.EXPECT().Reserve(gomock.Any(), gomock.Any()).AnyTimes()
	c.EXPECT().SetBatteryDischarge(gomock.Any(), gomock.Any()).AnyTimes()
	return c
}

// withGridImportLimit attaches the grid import limit to the root circuit, metered by the grid meter, for an hour
func withGridImportLimit(t *testing.T, site *Site, c api.Circuit, power float64) {
	t.Helper()

	site.circuit = c
	site.circuitOnGridMeter = true
	c.SetImportLimiter(gridImportTarget{site}, gridImportSlotBudget{site})
	require.NoError(t, site.SetGridImportLimit(power, time.Now().Add(time.Hour)))
}

// TestBatteryGridChargePower guards that a power controlled battery takes exactly the headroom of the circuit,
// whose import limit includes the grid import limit, down to 0 W and to discharging, and is released to normal only
// when blind
func TestBatteryGridChargePower(t *testing.T) {
	for _, tc := range []struct {
		name         string
		circuitPower float64 // incl. the battery's 3 kW draw, 0 = no circuit
		importLimit  float64 // 0 = none
		gridPower    float64
		invalid      bool    // meters failed this cycle
		expect       float64 // setpoint written (positive discharges), NaN = released to normal
	}{
		{"full charge limit", 8000, 0, 8000, false, -5000},
		{"circuit headroom", 9000, 0, 9000, false, -4000},
		{"no headroom holds 0 W", 13000, 0, 13000, false, 0},
		{"overloaded circuit discharges", 15000, 0, 15000, false, 2000},
		{"discharge limited", 30000, 0, 30000, false, 3000},
		{"import limit on the root circuit", 6000, 5000, 6000, false, -2000},
		{"import limit tighter than the circuit", 6000, 7000, 6000, false, -4000},
		{"import limit exceeded discharges", 9000, 5000, 9000, false, 1000},
		{"blind circuit releases", math.MaxFloat64, 0, 0, false, math.NaN()},
		{"meter error releases", 8000, 0, 8000, true, math.NaN()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)

			bat, batCon, batPow := powerBattery(ctrl)

			site := &Site{
				log:           util.NewLogger("foo"),
				batteryMeters: []config.Device[api.Meter]{config.NewStaticDevice(config.Named{Name: "bat"}, bat)},
				batteryMode:   api.BatteryNormal,
				metersValid:   !tc.invalid,
				siteState:     siteState{gridPower: tc.gridPower, battery: types.BatteryState{Power: -3000}},
			}

			switch {
			case tc.importLimit > 0:
				withGridImportLimit(t, site, meteredCircuit(t, ctrl, tc.circuitPower), tc.importLimit)
			case tc.circuitPower != 0:
				site.circuit = powerCircuit(ctrl, tc.circuitPower)
			}

			// entering power control goes through normal once, releasing as well
			batCon.EXPECT().SetBatteryMode(api.BatteryNormal)
			if !math.IsNaN(tc.expect) {
				batPow.EXPECT().SetBatteryPower(tc.expect)
			}

			site.updateBatteryMode(true, false, api.Rate{}, 0)

			if math.IsNaN(tc.expect) {
				assert.Equal(t, api.BatteryNormal, site.GetBatteryMode())
				assert.Nil(t, site.batteryPowerTarget)
			} else {
				assert.Equal(t, api.BatteryCharge, site.GetBatteryMode())
			}

			ctrl.Finish()
		})
	}
}

// TestBatteryGridChargePowerWrites guards that the setpoint is written on change only, not every cycle
func TestBatteryGridChargePowerWrites(t *testing.T) {
	ctrl := gomock.NewController(t)

	bat, batCon, batPow := powerBattery(ctrl)
	batCon.EXPECT().SetBatteryMode(api.BatteryNormal).Times(1)

	circuitPower := 8000.0
	c := powerCircuitFunc(ctrl, func() float64 { return circuitPower })

	site := &Site{
		log:           util.NewLogger("foo"),
		batteryMeters: []config.Device[api.Meter]{config.NewStaticDevice(config.Named{Name: "bat"}, bat)},
		batteryMode:   api.BatteryNormal,
		circuit:       c,
		metersValid:   true,
		siteState:     siteState{battery: types.BatteryState{Power: -3000}},
	}

	// unchanged setpoint: set each cycle, which confirms it; the meter writes it once (TestBatteryPowerConfirm)
	batPow.EXPECT().SetBatteryPower(-5000.0).Times(3)
	for range 3 {
		site.updateBatteryMode(true, false, api.Rate{}, 0)
	}

	// change below the deadband: the held setpoint is confirmed, not the new one
	circuitPower = 8030 // headroom 4970
	batPow.EXPECT().SetBatteryPower(-5000.0).Times(1)
	site.updateBatteryMode(true, false, api.Rate{}, 0)
	assert.Equal(t, -5000.0, site.batteryPowerWritten["bat"].power)

	// change above the deadband: written
	circuitPower = 11000 // headroom 2000
	batPow.EXPECT().SetBatteryPower(-2000.0).Times(1)
	site.updateBatteryMode(true, false, api.Rate{}, 0)

	// unchanged for longer: confirmed each cycle, refreshing before the device falls back is the meter's job
	w := site.batteryPowerWritten["bat"]
	w.at = w.at.Add(-time.Hour)
	site.batteryPowerWritten["bat"] = w
	batPow.EXPECT().SetBatteryPower(-2000.0).Times(1)
	site.updateBatteryMode(true, false, api.Rate{}, 0)

	ctrl.Finish()
}

// TestBatteryPowerExpiredReenters guards C1: a setpoint the meter handed back is entered anew, normal first and the
// whole charge reserved, never confirmed as if it still held
func TestBatteryPowerExpiredReenters(t *testing.T) {
	ctrl := gomock.NewController(t)

	bat, batCon, batPow := powerBattery(ctrl)
	c := powerCircuitFunc(ctrl, func() float64 { return 8000 })

	site := &Site{
		log:           util.NewLogger("foo"),
		batteryMeters: []config.Device[api.Meter]{config.NewStaticDevice(config.Named{Name: "bat"}, bat)},
		batteryMode:   api.BatteryNormal,
		circuit:       c,
		metersValid:   true,
		siteState:     siteState{battery: types.BatteryState{Power: -3000}},
	}

	gomock.InOrder(
		batCon.EXPECT().SetBatteryMode(api.BatteryNormal),
		batPow.EXPECT().SetBatteryPower(-5000.0),
		batPow.EXPECT().SetBatteryPower(-5000.0).Return(api.ErrBatteryPowerExpired),
		batCon.EXPECT().SetBatteryMode(api.BatteryNormal),
		batPow.EXPECT().SetBatteryPower(-5000.0),
	)

	site.updateBatteryMode(true, false, api.Rate{}, 0)

	// expired: forgotten, the cycle goes on
	site.updateBatteryMode(true, false, api.Rate{}, 0)
	_, held := site.batteryPowerWritten["bat"]
	assert.False(t, held)
	assert.Equal(t, api.BatteryUnknown, site.batteryModeApplied["bat"])

	// entered anew
	site.updateBatteryMode(true, false, api.Rate{}, 0)
	assert.Equal(t, -5000.0, site.batteryPowerWritten["bat"].power)
	assert.Equal(t, api.BatteryCharge, site.batteryModeApplied["bat"])

	ctrl.Finish()
}

// TestImportBudget guards the slot budget of evcc-io/evcc#35251: catch up below the limit, pay back above it
func TestImportBudget(t *testing.T) {
	for _, tc := range []struct {
		name    string
		energy  float64 // kWh imported in the slot
		elapsed time.Duration
		expect  float64
	}{
		{"never above the limit", 0, 5 * time.Minute, 5000},
		{"over-imported slot pays back", 0.5, 5 * time.Minute, 4500},
		{"exhausted slot asks for zero import, not for export", 1.3, 14*time.Minute + 59*time.Second, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.InDelta(t, tc.expect, importBudget(5000, tc.energy, tc.elapsed), 1e-6)
		})
	}
}

// TestBatteryPowerShares guards the split by limits: charging by the charge limits, discharging by the discharge
// limits, so a small battery never clamps and the total is reached (N3); evenly when no limit is known
func TestBatteryPowerShares(t *testing.T) {
	bb := []batteryLimits{{name: "a", charge: 6000, discharge: 6000}, {name: "b", charge: 3000, discharge: 2000}}

	assert.Equal(t, map[string]float64{"a": 4000, "b": 2000}, batteryPowerShares(bb, 6000))
	assert.Equal(t, map[string]float64{"a": -6000, "b": -2000}, batteryPowerShares(bb, -8000))
	assert.Equal(t, map[string]float64{"a": 0, "b": 0}, batteryPowerShares(bb, 0))

	unknown := []batteryLimits{{name: "a"}, {name: "b"}}
	assert.Equal(t, map[string]float64{"a": 2000, "b": 2000}, batteryPowerShares(unknown, 4000))
}

// TestBatteryGridChargePowerReadFailed guards that a failed battery power read (reported as 0 W) releases to normal
func TestBatteryGridChargePowerReadFailed(t *testing.T) {
	ctrl := gomock.NewController(t)

	bat, batCon, _ := powerBattery(ctrl)
	batCon.EXPECT().SetBatteryMode(api.BatteryNormal)

	site := &Site{
		log:           util.NewLogger("foo"),
		batteryMeters: []config.Device[api.Meter]{config.NewStaticDevice(config.Named{Name: "bat"}, bat)},
		batteryMode:   api.BatteryNormal,
		circuit:       powerCircuit(ctrl, 8000),
		metersValid:   true,
		siteState:     siteState{batteryFailed: true},
	}

	site.updateBatteryMode(true, false, api.Rate{}, 0)
	assert.Equal(t, api.BatteryNormal, site.GetBatteryMode())

	ctrl.Finish()
}

// TestBatteryGridChargePowerRiseSlow guards that the setpoint falls at once but rises only when two cycles agree,
// so measurement noise between grid and battery reads never adds headroom
func TestBatteryGridChargePowerRiseSlow(t *testing.T) {
	ctrl := gomock.NewController(t)

	bat, batCon, batPow := powerBattery(ctrl)
	batCon.EXPECT().SetBatteryMode(api.BatteryNormal)

	circuitPower := 8000.0 // headroom 5000 with the battery's 3 kW
	c := powerCircuitFunc(ctrl, func() float64 { return circuitPower })

	site := &Site{
		log:           util.NewLogger("foo"),
		batteryMeters: []config.Device[api.Meter]{config.NewStaticDevice(config.Named{Name: "bat"}, bat)},
		batteryMode:   api.BatteryNormal,
		circuit:       c,
		metersValid:   true,
		siteState:     siteState{battery: types.BatteryState{Power: -3000}},
	}

	gomock.InOrder(
		batPow.EXPECT().SetBatteryPower(-5000.0),
		batPow.EXPECT().SetBatteryPower(-2000.0),
		batPow.EXPECT().SetBatteryPower(-2000.0), // confirmed, stays
		batPow.EXPECT().SetBatteryPower(-5000.0),
	)

	site.updateBatteryMode(true, false, api.Rate{}, 0) // 5000

	circuitPower = 11000 // headroom 2000: falls at once
	site.updateBatteryMode(true, false, api.Rate{}, 0)

	circuitPower = 8000 // headroom 5000 once: stays at 2000
	site.updateBatteryMode(true, false, api.Rate{}, 0)

	// headroom 5000 again: rises
	site.updateBatteryMode(true, false, api.Rate{}, 0)

	ctrl.Finish()
}

// TestExternalChargeTarget guards that an external setpoint is followed within the battery limits, never charges
// more than load management allows and discharges further when load management requires it
func TestExternalChargeTarget(t *testing.T) {
	for _, tc := range []struct {
		name     string
		setpoint float64 // positive discharges
		lo, hi   float64 // load managed bounds, positive charges
		expect   float64 // positive charges
	}{
		{"charge within limit", -2000, -3000, 5000, 2000},
		{"charge capped by load management", -4000, -3000, 1500, 1500},
		{"charge capped by battery", -9000, -3000, 9000, 5000},
		{"idle", 0, -3000, 5000, 0},
		{"discharge", 2000, -3000, 5000, -2000},
		{"discharge capped by battery", 9000, -3000, 5000, -3000},
		{"discharge capped by export limit", 2000, -1000, 5000, -1000},
		{"overload turns charging into discharging", -2000, -3000, -2500, -2500},
		{"overload discharges further", 1000, -3000, -2500, -2500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expect, externalChargeTarget(tc.setpoint, tc.lo, tc.hi, 5000, 3000))
		})
	}
}

// TestBatteryExternalPower guards the external power setpoint end to end: it is written with its sign, load
// management lowers charging, a new external mode replaces it and releasing it returns the battery to normal
func TestBatteryExternalPower(t *testing.T) {
	ctrl := gomock.NewController(t)

	bat, batCon, batPow := powerBattery(ctrl)

	site := &Site{
		log:           util.NewLogger("foo"),
		batteryMeters: []config.Device[api.Meter]{config.NewStaticDevice(config.Named{Name: "bat"}, bat)},
		batteryMode:   api.BatteryNormal,
		circuit:       powerCircuit(ctrl, 8000), // headroom 5000 with the battery's 3 kW
		metersValid:   true,
		siteState:     siteState{battery: types.BatteryState{Power: -3000}},
	}

	gomock.InOrder(
		// entering power control goes through normal once
		batCon.EXPECT().SetBatteryMode(api.BatteryNormal),
		batPow.EXPECT().SetBatteryPower(1500.0),  // discharge as requested
		batPow.EXPECT().SetBatteryPower(-5000.0), // charge request above the headroom: capped
		batCon.EXPECT().SetBatteryMode(api.BatteryNormal),
	)

	discharge := 1500.0
	assert.NoError(t, site.SetBatteryPowerExternal(&discharge))
	site.updateBatteryMode(false, false, api.Rate{}, 0)
	assert.Equal(t, api.BatteryCharge, site.GetBatteryMode())

	charge := -7000.0
	assert.NoError(t, site.SetBatteryPowerExternal(&charge))
	site.updateBatteryMode(false, false, api.Rate{}, 0)

	// an external mode replaces the setpoint
	assert.NoError(t, site.SetBatteryModeExternal(api.BatteryCharge))
	assert.Nil(t, site.GetBatteryPowerExternal())

	// releasing returns to normal
	assert.NoError(t, site.SetBatteryPowerExternal(nil))
	site.updateBatteryMode(false, false, api.Rate{}, 0)
	assert.Equal(t, api.BatteryNormal, site.GetBatteryMode())

	ctrl.Finish()
}

// TestBatteryExternalPowerRejected guards that a setpoint needs a battery with a power setpoint and a finite value
func TestBatteryExternalPowerRejected(t *testing.T) {
	site := &Site{log: util.NewLogger("foo")}
	p := 1000.0
	assert.ErrorIs(t, site.SetBatteryPowerExternal(&p), ErrBatteryControlNotAvailable)

	ctrl := gomock.NewController(t)
	bat, _, _ := powerBattery(ctrl)
	site.batteryMeters = []config.Device[api.Meter]{config.NewStaticDevice(config.Named{Name: "bat"}, bat)}
	nan := math.NaN()
	assert.Error(t, site.SetBatteryPowerExternal(&nan))
}

// TestBatteryExternalPowerWatchdog guards that external control expires after a minute and that a refresh right
// after an expiry, before normal mode was applied, starts a new watchdog instead of running without one
func TestBatteryExternalPowerWatchdog(t *testing.T) {
	ctrl := gomock.NewController(t)
	bat, _, _ := powerBattery(ctrl)

	site := &Site{
		log:           util.NewLogger("foo"),
		batteryMeters: []config.Device[api.Meter]{config.NewStaticDevice(config.Named{Name: "bat"}, bat)},
	}

	expire := func() {
		site.Lock()
		site.batteryModeExternalTimer = time.Now().Add(-2 * time.Minute)
		site.Unlock()
	}

	p := 2000.0
	assert.NoError(t, site.SetBatteryPowerExternal(&p))
	assert.True(t, site.batteryModeWatchdog)

	// not yet expired
	assert.False(t, site.batteryModeWatchdogExpired())

	expire()
	assert.True(t, site.batteryModeWatchdogExpired())
	assert.Nil(t, site.GetBatteryPowerExternal())
	assert.Equal(t, api.BatteryUnknown, site.GetBatteryModeExternal())
	assert.False(t, site.batteryModeWatchdog)
	assert.False(t, site.batteryModeExternalTimer.IsZero(), "timer stays set until normal mode is applied")

	// refresh before normal mode was applied: a new watchdog must run
	assert.NoError(t, site.SetBatteryPowerExternal(&p))
	assert.True(t, site.batteryModeWatchdog)

	expire()
	assert.True(t, site.batteryModeWatchdogExpired())
	assert.Nil(t, site.GetBatteryPowerExternal())
}

// TestBatteryReservesCircuit guards that a power controlled battery reserves its charge increase in the circuit,
// so a loadpoint regulated later in the same cycle is offered only the rest (andig's example in evcc-io/evcc#34401)
func TestBatteryReservesCircuit(t *testing.T) {
	ctrl := gomock.NewController(t)

	m := api.NewMockMeter(ctrl)
	c, err := circuit.New(util.NewLogger("foo"), "foo", 0, 10000, m, 0)
	assert.NoError(t, err)

	// 2 kW house, battery idle
	m.EXPECT().CurrentPower().Return(2000.0, nil)
	assert.NoError(t, c.Update(nil))

	bat, batCon, batPow := powerBattery(ctrl)
	batCon.EXPECT().SetBatteryMode(api.BatteryNormal)
	batPow.EXPECT().SetBatteryPower(-5000.0)

	site := &Site{
		log:           util.NewLogger("foo"),
		batteryMeters: []config.Device[api.Meter]{config.NewStaticDevice(config.Named{Name: "bat"}, bat)},
		batteryMode:   api.BatteryNormal,
		circuit:       c,
		metersValid:   true,
	}

	site.updateBatteryMode(true, false, api.Rate{}, 0)

	// car regulated after the battery in the same cycle
	assert.Equal(t, 3000.0, c.ValidatePower(0, 11000))

	ctrl.Finish()
}

// TestBatteryHeldReservesNothing guards that a battery held at its max soc reserves nothing: the circuit reserves what
// the battery is set to, not what grid charging asks for
func TestBatteryHeldReservesNothing(t *testing.T) {
	ctrl := gomock.NewController(t)

	m := api.NewMockMeter(ctrl)
	c, err := circuit.New(util.NewLogger("foo"), "foo", 0, 10000, m, 0)
	assert.NoError(t, err)

	// 2 kW house, battery idle
	m.EXPECT().CurrentPower().Return(2000.0, nil)
	assert.NoError(t, c.Update(nil))

	batCon := batteryControllerMock(ctrl)
	var bat api.Meter = &struct {
		api.Meter
		api.BatteryController
		api.BatteryPowerController
		api.BatteryPowerLimiter
		api.BatterySocLimiter
	}{
		BatteryController:      batCon,
		BatteryPowerController: api.NewMockBatteryPowerController(ctrl),
		BatteryPowerLimiter:    &mockBatteryPowerLimiter{charge: 5000, discharge: 3000},
		BatterySocLimiter:      api.NewMockBatterySocLimiter(ctrl),
	}

	// soc 95 % above max soc 90 %: held, no setpoint
	batCon.EXPECT().SetBatteryMode(api.BatteryHoldDischarge)

	site := &Site{
		log:           util.NewLogger("foo"),
		batteryMeters: []config.Device[api.Meter]{config.NewStaticDevice(config.Named{Name: "bat"}, bat)},
		batteryMode:   api.BatteryNormal,
		circuit:       c,
		metersValid:   true,
		siteState:     siteState{battery: types.BatteryState{Devices: []types.Measurement{batteryMeasurement(95, 10, 90)}}},
	}

	site.updateBatteryMode(true, false, api.Rate{}, 0)

	// car is offered the full headroom
	assert.Equal(t, 8000.0, c.ValidatePower(0, 11000))

	ctrl.Finish()
}

// TestBatteryExternalDischargeExportLimit guards that a discharge setpoint is capped by the circuit's export limit:
// 2 kW allowed, 1 kW already exported, 5 kW requested ⇒ the battery discharges 1 kW (spec S3.4)
func TestBatteryExternalDischargeExportLimit(t *testing.T) {
	ctrl := gomock.NewController(t)

	m := api.NewMockMeter(ctrl)
	c, err := circuit.New(util.NewLogger("foo"), "foo", 0, 10000, m, 0)
	assert.NoError(t, err)
	c.SetMaxExportPower(2000)

	m.EXPECT().CurrentPower().Return(-1000.0, nil)
	assert.NoError(t, c.Update(nil))

	bat, batCon, batPow := powerBattery(ctrl)
	batCon.EXPECT().SetBatteryMode(api.BatteryNormal)
	batPow.EXPECT().SetBatteryPower(1000.0)

	site := &Site{
		log:           util.NewLogger("foo"),
		batteryMeters: []config.Device[api.Meter]{config.NewStaticDevice(config.Named{Name: "bat"}, bat)},
		batteryMode:   api.BatteryNormal,
		circuit:       c,
		metersValid:   true,
	}

	discharge := 5000.0
	assert.NoError(t, site.SetBatteryPowerExternal(&discharge))
	site.updateBatteryMode(false, false, api.Rate{}, 0)

	ctrl.Finish()
}

// TestBatteryExternalDischargeFuseExport guards that the fuse is protected while feeding: 16 A fuse, PV feeds 8 kW,
// a 5 kW discharge setpoint is capped to the phase current left (about 3 kW), without an export power limit
func TestBatteryExternalDischargeFuseExport(t *testing.T) {
	ctrl := gomock.NewController(t)

	type combined struct {
		*api.MockMeter
		*api.MockPhaseCurrents
		api.PhasePowers
	}
	pc := api.NewMockPhaseCurrents(ctrl)
	m := combined{api.NewMockMeter(ctrl), pc, phasePowers(-9000.0 / 3)}

	c, err := circuit.New(util.NewLogger("foo"), "foo", 16, 0, m, 0)
	assert.NoError(t, err)

	i := grid.PowerToCurrent(9000, 3)
	m.MockMeter.EXPECT().CurrentPower().Return(-9000.0, nil)
	pc.EXPECT().Currents().Return(i, i, i, nil)
	assert.NoError(t, c.Update(nil))

	bat, batCon, batPow := powerBattery(ctrl)
	batCon.EXPECT().SetBatteryMode(api.BatteryNormal)
	batPow.EXPECT().SetBatteryPower(gomock.Any()).DoAndReturn(func(p float64) error {
		assert.InDelta(t, grid.CurrentToPower(16-i, 3), p, 1e-6)
		return nil
	})

	site := &Site{
		log:           util.NewLogger("foo"),
		batteryMeters: []config.Device[api.Meter]{config.NewStaticDevice(config.Named{Name: "bat"}, bat)},
		batteryMode:   api.BatteryNormal,
		circuit:       c,
		metersValid:   true,
	}

	discharge := 5000.0
	assert.NoError(t, site.SetBatteryPowerExternal(&discharge))
	site.updateBatteryMode(false, false, api.Rate{}, 0)

	ctrl.Finish()
}

// phasePowers reports the same power on each phase
type phasePowers float64

func (p phasePowers) Powers() (float64, float64, float64, error) {
	return float64(p), float64(p), float64(p), nil
}

// TestBatteryUnsignedCurrentsNoDischarge guards against a feedback loop: a circuit meter without phase powers reads
// an export as consumption, the battery must not be asked to discharge into it
func TestBatteryUnsignedCurrentsNoDischarge(t *testing.T) {
	ctrl := gomock.NewController(t)

	type combined struct {
		*api.MockMeter
		*api.MockPhaseCurrents
	}
	pc := api.NewMockPhaseCurrents(ctrl)
	m := combined{api.NewMockMeter(ctrl), pc}

	c, err := circuit.New(util.NewLogger("foo"), "foo", 16, 0, m, 0)
	assert.NoError(t, err)

	m.MockMeter.EXPECT().CurrentPower().Return(-12000.0, nil)
	pc.EXPECT().Currents().Return(18.0, 18.0, 18.0, nil)
	assert.NoError(t, c.Update(nil))

	bat, _, _ := powerBattery(ctrl)
	site := &Site{
		log:           util.NewLogger("foo"),
		batteryMeters: []config.Device[api.Meter]{config.NewStaticDevice(config.Named{Name: "bat"}, bat)},
		circuit:       c,
	}

	_, hi, ok := site.batteryChargeBounds(5000, 3000, site.state().battery.Power)
	assert.True(t, ok)
	assert.GreaterOrEqual(t, hi, 0.0)

	ctrl.Finish()
}

// TestBatteryReservesOnRaiseOnly guards that the battery reserves only in the cycle its charge setpoint rises:
// a battery that does not follow (asleep, slow ramp) takes nothing from the loadpoints in the cycles after
func TestBatteryReservesOnRaiseOnly(t *testing.T) {
	ctrl := gomock.NewController(t)

	m := api.NewMockMeter(ctrl)
	c, err := circuit.New(util.NewLogger("foo"), "foo", 0, 10000, m, 0)
	assert.NoError(t, err)

	// 2 kW house, the battery does not follow its setpoint and stays idle
	m.EXPECT().CurrentPower().Return(2000.0, nil).AnyTimes()

	bat, batCon, batPow := powerBattery(ctrl)
	batCon.EXPECT().SetBatteryMode(api.BatteryNormal)
	batPow.EXPECT().SetBatteryPower(-5000.0).AnyTimes()

	site := &Site{
		log:           util.NewLogger("foo"),
		batteryMeters: []config.Device[api.Meter]{config.NewStaticDevice(config.Named{Name: "bat"}, bat)},
		batteryMode:   api.BatteryNormal,
		circuit:       c,
		metersValid:   true,
	}

	// cycle 1: setpoint raised to 5 kW, the step is reserved
	assert.NoError(t, c.Update(nil))
	site.updateBatteryMode(true, false, api.Rate{}, 0)
	assert.Equal(t, 3000.0, c.ValidatePower(0, 11000))

	// cycle 2: unchanged setpoint, the meter shows the battery takes nothing, nothing reserved
	assert.NoError(t, c.Update(nil))
	site.updateBatteryMode(true, false, api.Rate{}, 0)
	assert.Equal(t, 8000.0, c.ValidatePower(0, 11000))

	ctrl.Finish()
}

// TestBatteryReservesStepOnly guards that a raise of a battery that does not follow reserves the step only, not
// the whole gap to the measurement again: 4000 → 4100 W costs the car at most 100 W for one cycle
func TestBatteryReservesStepOnly(t *testing.T) {
	ctrl := gomock.NewController(t)

	m := api.NewMockMeter(ctrl)
	c, err := circuit.New(util.NewLogger("foo"), "foo", 0, 10000, m, 0)
	assert.NoError(t, err)

	// house 2 kW, the battery does not follow and stays idle
	m.EXPECT().CurrentPower().Return(2000.0, nil).AnyTimes()

	bat, batCon, batPow := powerBattery(ctrl)
	batCon.EXPECT().SetBatteryMode(api.BatteryNormal)
	batPow.EXPECT().SetBatteryPower(gomock.Any()).AnyTimes()

	site := &Site{
		log:           util.NewLogger("foo"),
		batteryMeters: []config.Device[api.Meter]{config.NewStaticDevice(config.Named{Name: "bat"}, bat)},
		batteryMode:   api.BatteryNormal,
		circuit:       c,
		metersValid:   true,
	}

	setpoint := -4000.0
	assert.NoError(t, site.SetBatteryPowerExternal(&setpoint))
	assert.NoError(t, c.Update(nil))
	site.updateBatteryMode(false, false, api.Rate{}, 0)

	// raise by 100 W
	setpoint = -4100.0
	assert.NoError(t, site.SetBatteryPowerExternal(&setpoint))
	assert.NoError(t, c.Update(nil))
	site.updateBatteryMode(false, false, api.Rate{}, 0)

	assert.Equal(t, 7900.0, c.ValidatePower(0, 11000))

	ctrl.Finish()
}
