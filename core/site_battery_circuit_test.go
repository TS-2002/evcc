package core

import (
	"errors"
	"math"
	"testing"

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

// modeBattery is a battery meter with mode control and a charge limit, but no power setpoint
func modeBattery(ctrl *gomock.Controller, charge float64) (api.Meter, *api.MockBatteryController) {
	batCon := batteryControllerMock(ctrl)

	return &struct {
		api.Meter
		api.BatteryController
		api.BatteryPowerLimiter
	}{
		BatteryController:   batCon,
		BatteryPowerLimiter: &mockBatteryPowerLimiter{charge: charge, discharge: charge},
	}, batCon
}

// powerBatteryLimits is a power controlled battery with soc limits and the given power limits
func powerBatteryLimits(ctrl *gomock.Controller, charge, discharge float64) (api.Meter, *api.MockBatteryController, *api.MockBatteryPowerController) {
	batCon := batteryControllerMock(ctrl)
	batPow := api.NewMockBatteryPowerController(ctrl)

	return &struct {
		api.Meter
		api.Battery
		api.BatteryController
		api.BatteryPowerController
		api.BatteryPowerLimiter
		api.BatterySocLimiter
	}{
		Battery:                api.NewMockBattery(ctrl),
		BatteryController:      batCon,
		BatteryPowerController: batPow,
		BatteryPowerLimiter:    &mockBatteryPowerLimiter{charge: charge, discharge: discharge},
		BatterySocLimiter:      api.NewMockBatterySocLimiter(ctrl),
	}, batCon, batPow
}

// meteredCircuit returns a real circuit of 10 kW whose meter reads power
func meteredCircuit(t *testing.T, ctrl *gomock.Controller, power float64) *circuit.Circuit {
	m := api.NewMockMeter(ctrl)
	m.EXPECT().CurrentPower().Return(power, nil).AnyTimes()

	c, err := circuit.New(util.NewLogger("foo"), "root", 0, 10000, m, 0)
	require.NoError(t, err)
	require.NoError(t, c.Update(nil))

	return c
}

// TestBatteryMixedGridCharge guards S1: a battery without power setpoint passes the start gate with its charge limit
// first, its start is reserved, and the power controlled battery takes only the rest. 4 kW + 4 kW never exceed the
// 8 kW headroom, the battery with modes no longer charges on top.
func TestBatteryMixedGridCharge(t *testing.T) {
	ctrl := gomock.NewController(t)

	c := meteredCircuit(t, ctrl, 2000) // 8 kW headroom

	powBat, powCon, batPow := powerBattery(ctrl)
	modeBat, modeCon := modeBattery(ctrl, 4000)

	powCon.EXPECT().SetBatteryMode(api.BatteryNormal)
	batPow.EXPECT().SetBatteryPower(-4000.0)
	modeCon.EXPECT().SetBatteryMode(api.BatteryCharge)

	site := &Site{
		log: util.NewLogger("foo"),
		batteryMeters: []config.Device[api.Meter]{
			config.NewStaticDevice(config.Named{Name: "power"}, powBat),
			config.NewStaticDevice(config.Named{Name: "mode"}, modeBat),
		},
		batteryMode: api.BatteryNormal,
		circuit:     c,
		metersValid: true,
		siteState:   siteState{battery: types.BatteryState{Devices: []types.Measurement{{}, {}}}},
	}

	site.updateBatteryMode(true, false, api.Rate{}, 0)
	assert.Equal(t, api.BatteryCharge, site.GetBatteryMode())

	// together they reserved the headroom
	assert.Equal(t, 0.0, c.ValidatePower(0, 1000))

	ctrl.Finish()
}

// TestBatteryMixedGridChargeGateStops guards S1: without headroom for its charge limit the battery with modes is
// held while the power controlled battery keeps charging with the headroom, the site stays in charge. Normal would
// discharge it into that grid charging (C2).
func TestBatteryMixedGridChargeGateStops(t *testing.T) {
	ctrl := gomock.NewController(t)

	c := meteredCircuit(t, ctrl, 7000) // 3 kW headroom

	powBat, powCon, batPow := powerBattery(ctrl)
	modeBat, modeCon := modeBattery(ctrl, 4000)

	powCon.EXPECT().SetBatteryMode(api.BatteryNormal)
	batPow.EXPECT().SetBatteryPower(-3000.0).Times(2) // written, then confirmed
	modeCon.EXPECT().SetBatteryMode(api.BatteryHoldDischarge)

	site := &Site{
		log: util.NewLogger("foo"),
		batteryMeters: []config.Device[api.Meter]{
			config.NewStaticDevice(config.Named{Name: "power"}, powBat),
			config.NewStaticDevice(config.Named{Name: "mode"}, modeBat),
		},
		batteryMode: api.BatteryNormal,
		circuit:     c,
		metersValid: true,
		siteState:   siteState{battery: types.BatteryState{Devices: []types.Measurement{{}, {}}}},
	}

	site.updateBatteryMode(true, false, api.Rate{}, 0)
	assert.Equal(t, api.BatteryCharge, site.GetBatteryMode())
	assert.True(t, site.batteryModeOnlyStopped)

	// next cycle: stays stopped while the headroom does not fit, the setpoint is only confirmed
	require.NoError(t, c.Update(nil))
	site.updateBatteryMode(true, false, api.Rate{}, 0)
	assert.True(t, site.batteryModeOnlyStopped)

	ctrl.Finish()
}

// TestBatteryMixedExternalPower guards S1 with an external setpoint: the power controlled battery follows it, the
// battery with modes cannot and is held. The rejection of mixed batteries (E1) is gone.
func TestBatteryMixedExternalPower(t *testing.T) {
	ctrl := gomock.NewController(t)

	powBat, powCon, batPow := powerBattery(ctrl)
	modeBat, modeCon := modeBattery(ctrl, 4000)

	powCon.EXPECT().SetBatteryMode(api.BatteryNormal)
	batPow.EXPECT().SetBatteryPower(2000.0)
	modeCon.EXPECT().SetBatteryMode(api.BatteryHoldDischarge)

	site := &Site{
		log: util.NewLogger("foo"),
		batteryMeters: []config.Device[api.Meter]{
			config.NewStaticDevice(config.Named{Name: "power"}, powBat),
			config.NewStaticDevice(config.Named{Name: "mode"}, modeBat),
		},
		batteryMode: api.BatteryNormal,
		metersValid: true,
		siteState:   siteState{battery: types.BatteryState{Devices: []types.Measurement{{}, {}}}},
	}

	p := 2000.0
	require.NoError(t, site.SetBatteryPowerExternal(&p))

	site.updateBatteryMode(false, false, api.Rate{}, 0)
	assert.Equal(t, api.BatteryCharge, site.GetBatteryMode())

	ctrl.Finish()
}

// TestBatteryHeldShareMovesOn guards N3 with a soc bound: a battery held at its max soc gets no share, the other
// takes the whole target as far as its limit allows
func TestBatteryHeldShareMovesOn(t *testing.T) {
	ctrl := gomock.NewController(t)

	full, fullCon, _ := powerBatteryLimits(ctrl, 4000, 4000)
	empty, emptyCon, emptyPow := powerBatteryLimits(ctrl, 6000, 6000)

	fullCon.EXPECT().SetBatteryMode(api.BatteryHoldDischarge)
	emptyCon.EXPECT().SetBatteryMode(api.BatteryNormal)
	emptyPow.EXPECT().SetBatteryPower(-6000.0)

	site := &Site{
		log: util.NewLogger("foo"),
		batteryMeters: []config.Device[api.Meter]{
			config.NewStaticDevice(config.Named{Name: "full"}, full),
			config.NewStaticDevice(config.Named{Name: "empty"}, empty),
		},
		batteryMode: api.BatteryNormal,
		metersValid: true,
		siteState: siteState{battery: types.BatteryState{Devices: []types.Measurement{
			batteryMeasurement(90, 10, 90),
			batteryMeasurement(20, 10, 90),
		}}},
	}

	// 10 kW summed limit without circuit, the empty battery is capped at its own 6 kW
	site.updateBatteryMode(true, false, api.Rate{}, 0)

	ctrl.Finish()
}

// TestBatteryCircuitConfigured guards N2.2: the battery is validated in its own circuit, not in the root circuit
func TestBatteryCircuitConfigured(t *testing.T) {
	ctrl := gomock.NewController(t)

	root := powerCircuit(ctrl, 0) // 10 kW headroom
	sub := meteredCircuit(t, ctrl, 7000)

	bat, batCon, batPow := powerBattery(ctrl)
	batCon.EXPECT().SetBatteryMode(api.BatteryNormal)
	batPow.EXPECT().SetBatteryPower(-3000.0)

	site := &Site{
		log:               util.NewLogger("foo"),
		batteryMeters:     []config.Device[api.Meter]{config.NewStaticDevice(config.Named{Name: "bat"}, bat)},
		batteryMode:       api.BatteryNormal,
		circuit:           root,
		batteryCircuitRef: sub,
		metersValid:       true,
	}

	site.updateBatteryMode(true, false, api.Rate{}, 0)

	ctrl.Finish()
}

// TestBatteryBlindParentReleases guards X2: a blind parent allows no increase, which caps charging but not feeding,
// so a blind circuit anywhere in the chain releases the battery
func TestBatteryBlindParentReleases(t *testing.T) {
	ctrl := gomock.NewController(t)

	parent := api.NewMockCircuit(ctrl)
	parent.EXPECT().Blind().Return(true).AnyTimes()
	parent.EXPECT().GetParent().Return(nil).AnyTimes()

	sub := api.NewMockCircuit(ctrl)
	sub.EXPECT().Blind().Return(false).AnyTimes()
	sub.EXPECT().GetParent().Return(parent).AnyTimes()
	sub.EXPECT().HasMeter().Return(true).AnyTimes()

	bat, batCon, _ := powerBattery(ctrl)
	batCon.EXPECT().SetBatteryMode(api.BatteryNormal)

	site := &Site{
		log:               util.NewLogger("foo"),
		batteryMeters:     []config.Device[api.Meter]{config.NewStaticDevice(config.Named{Name: "bat"}, bat)},
		batteryMode:       api.BatteryNormal,
		batteryCircuitRef: sub,
		metersValid:       true,
	}

	site.updateBatteryMode(true, false, api.Rate{}, 0)
	assert.Equal(t, api.BatteryNormal, site.GetBatteryMode())

	ctrl.Finish()
}

// TestBatteryPhasesSinglePhase guards S6: a single-phase battery puts its whole current on one phase. 16 A allow
// 3.68 kW on one phase, not 11 kW as for three phases.
func TestBatteryPhasesSinglePhase(t *testing.T) {
	for _, tc := range []struct {
		phases int
		expect float64
	}{
		{3, -5000},                       // 11 kW current headroom, the charge limit wins
		{1, -grid.CurrentToPower(16, 1)}, // 3680 W
	} {
		ctrl := gomock.NewController(t)

		type combined struct {
			*api.MockMeter
			*api.MockPhaseCurrents
		}
		pc := api.NewMockPhaseCurrents(ctrl)
		m := combined{api.NewMockMeter(ctrl), pc}
		m.MockMeter.EXPECT().CurrentPower().Return(0.0, nil)
		pc.EXPECT().Currents().Return(0.0, 0.0, 0.0, nil)

		c, err := circuit.New(util.NewLogger("foo"), "foo", 16, 0, m, 0)
		require.NoError(t, err)
		require.NoError(t, c.Update(nil))

		bat, batCon, batPow := powerBattery(ctrl)
		batCon.EXPECT().SetBatteryMode(api.BatteryNormal)
		batPow.EXPECT().SetBatteryPower(gomock.Any()).Do(func(p float64) {
			assert.InDelta(t, tc.expect, p, 1e-6, "phases %d", tc.phases)
		})

		site := &Site{
			log:           util.NewLogger("foo"),
			batteryMeters: []config.Device[api.Meter]{config.NewStaticDevice(config.Named{Name: "bat"}, bat)},
			batteryMode:   api.BatteryNormal,
			batteryPhases: map[string]int{"bat": tc.phases},
			circuit:       c,
			metersValid:   true,
		}

		site.updateBatteryMode(true, false, api.Rate{}, 0)

		ctrl.Finish()
	}
}

// TestConfigureBatteryCircuit guards the battery's circuit and phases from its device config
func TestConfigureBatteryCircuit(t *testing.T) {
	ctrl := gomock.NewController(t)

	metered := api.NewMockCircuit(ctrl)
	metered.EXPECT().HasMeter().Return(true).AnyTimes()
	meterless := api.NewMockCircuit(ctrl)
	meterless.EXPECT().HasMeter().Return(false).AnyTimes()

	byName := func(name string) (api.Circuit, error) {
		switch name {
		case "sub":
			return metered, nil
		case "meterless":
			return meterless, nil
		}
		return nil, errors.New("not found")
	}

	device := func(name string, other map[string]any) config.Device[api.Meter] {
		bat, _, _ := powerBattery(ctrl)
		return config.NewStaticDevice(config.Named{Name: name, Other: other}, bat)
	}

	t.Run("root by default", func(t *testing.T) {
		site := &Site{batteryMeters: []config.Device[api.Meter]{device("a", nil)}}
		require.NoError(t, site.configureBatteryCircuit(byName))
		assert.Nil(t, site.batteryCircuitRef)
		assert.Equal(t, 3, site.batteryPhaseCount())
	})

	t.Run("circuit and phases", func(t *testing.T) {
		site := &Site{batteryMeters: []config.Device[api.Meter]{
			device("a", map[string]any{"circuit": "sub", "phases": "1"}),
			device("b", map[string]any{"Circuit": "sub", "phases": 3}),
		}}
		require.NoError(t, site.configureBatteryCircuit(byName))
		assert.Equal(t, api.Circuit(metered), site.batteryCircuit())
		assert.Equal(t, 1, site.batteryPhaseCount())
	})

	for _, tc := range []struct {
		name  string
		other []map[string]any
	}{
		{"different circuits", []map[string]any{{"circuit": "sub"}, nil}},
		{"unknown circuit", []map[string]any{{"circuit": "foo"}}},
		{"meterless circuit", []map[string]any{{"circuit": "meterless"}}},
		{"two phases", []map[string]any{{"phases": 2}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var dd []config.Device[api.Meter]
			for i, o := range tc.other {
				dd = append(dd, device(string(rune('a'+i)), o))
			}
			site := &Site{batteryMeters: dd}
			assert.Error(t, site.configureBatteryCircuit(byName))
		})
	}
}

// TestCircuitBlindChain guards the chain walk of circuitBlind
func TestCircuitBlindChain(t *testing.T) {
	ctrl := gomock.NewController(t)

	m := api.NewMockMeter(ctrl)
	m.EXPECT().CurrentPower().Return(0.0, errors.New("foo")).AnyTimes()

	// a failing meter beyond its timeout reads as overload
	c, err := circuit.New(util.NewLogger("foo"), "foo", 0, 10000, m, 1)
	require.NoError(t, err)
	assert.Error(t, c.Update(nil))
	assert.True(t, c.GetChargePower() >= math.MaxFloat64/2)

	assert.True(t, circuitBlind(c))
	assert.False(t, circuitBlind(nil))
}

// TestBatteryMixedRestartYields guards that a power controlled battery holding all headroom does not lock out the
// battery with modes: it gives up its measured charging, the battery with modes starts, the other takes the rest
func TestBatteryMixedRestartYields(t *testing.T) {
	ctrl := gomock.NewController(t)

	c := meteredCircuit(t, ctrl, 10000) // 5 kW house, 5 kW power controlled battery

	powBat, powCon, batPow := powerBattery(ctrl)
	modeBat, modeCon := modeBattery(ctrl, 4000)

	powCon.EXPECT().SetBatteryMode(api.BatteryNormal)
	batPow.EXPECT().SetBatteryPower(-1000.0)
	modeCon.EXPECT().SetBatteryMode(api.BatteryCharge)

	site := &Site{
		log: util.NewLogger("foo"),
		batteryMeters: []config.Device[api.Meter]{
			config.NewStaticDevice(config.Named{Name: "power"}, powBat),
			config.NewStaticDevice(config.Named{Name: "mode"}, modeBat),
		},
		batteryMode:            api.BatteryCharge,
		batteryModeOnlyStopped: true,
		circuit:                c,
		metersValid:            true,
		siteState:              siteState{battery: types.BatteryState{Devices: []types.Measurement{{Power: -5000}, {}}}},
	}

	site.updateBatteryMode(true, false, api.Rate{}, 0)
	assert.False(t, site.batteryModeOnlyStopped)

	ctrl.Finish()
}

// TestBatteryMixedBudgetNoShift guards C2: a battery with modes charging over the slot budget is stopped and held,
// the power controlled battery does not discharge into it. 5 kW budget, 1 kW house, 5 kW charging: hi would be
// 5000 - 6000 = -1 kW.
func TestBatteryMixedBudgetNoShift(t *testing.T) {
	ctrl := gomock.NewController(t)

	powBat, powCon, batPow := powerBattery(ctrl)
	modeBat, modeCon := modeBattery(ctrl, 5000)

	powCon.EXPECT().SetBatteryMode(api.BatteryNormal)
	batPow.EXPECT().SetBatteryPower(0.0)
	modeCon.EXPECT().SetBatteryMode(api.BatteryHoldDischarge)

	site := &Site{
		log: util.NewLogger("foo"),
		batteryMeters: []config.Device[api.Meter]{
			config.NewStaticDevice(config.Named{Name: "power"}, powBat),
			config.NewStaticDevice(config.Named{Name: "mode"}, modeBat),
		},
		batteryMode:        api.BatteryCharge,
		batteryModeApplied: map[string]api.BatteryMode{"mode": api.BatteryCharge},
		metersValid:        true,
		siteState: siteState{gridPower: 6000, battery: types.BatteryState{
			Power: -5000, Devices: []types.Measurement{{}, {Power: -5000}},
		}},
	}
	withGridImportLimit(t, site, meteredCircuit(t, ctrl, 6000), 5000)

	site.updateBatteryMode(true, false, api.Rate{}, 0)
	assert.True(t, site.batteryModeOnlyStopped)
	assert.Equal(t, api.BatteryCharge, site.GetBatteryMode())

	ctrl.Finish()
}

// TestBatteryMixedOverloadNoShift guards C2 at the circuit: an overload the power controlled battery cannot take
// by charging less stops the battery with modes, the power controlled one goes to 0 W instead of discharging into
// it. 14 kW over 10 kW, 3 kW of it the power controlled battery's charging.
func TestBatteryMixedOverloadNoShift(t *testing.T) {
	for _, tc := range []struct {
		name    string
		circuit float64
		stopped bool
		expect  float64 // setpoint written, positive discharges
	}{
		{"overload within yield keeps charging", 11000, false, -2000},
		{"overload beyond yield stops, no discharge", 14000, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)

			c := meteredCircuit(t, ctrl, tc.circuit)

			powBat, powCon, batPow := powerBattery(ctrl)
			modeBat, modeCon := modeBattery(ctrl, 4000)

			powCon.EXPECT().SetBatteryMode(api.BatteryNormal)
			batPow.EXPECT().SetBatteryPower(tc.expect)
			if tc.stopped {
				modeCon.EXPECT().SetBatteryMode(api.BatteryHoldDischarge)
			}

			site := &Site{
				log: util.NewLogger("foo"),
				batteryMeters: []config.Device[api.Meter]{
					config.NewStaticDevice(config.Named{Name: "power"}, powBat),
					config.NewStaticDevice(config.Named{Name: "mode"}, modeBat),
				},
				batteryMode:        api.BatteryCharge,
				batteryModeApplied: map[string]api.BatteryMode{"mode": api.BatteryCharge},
				circuit:            c,
				metersValid:        true,
				siteState: siteState{battery: types.BatteryState{
					Power: -7000, Devices: []types.Measurement{{Power: -3000}, {Power: -4000}},
				}},
			}

			site.updateBatteryMode(true, false, api.Rate{}, 0)
			assert.Equal(t, tc.stopped, site.batteryModeOnlyStopped)

			ctrl.Finish()
		})
	}
}
