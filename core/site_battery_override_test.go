package core

import (
	"testing"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/core/circuit"
	"github.com/evcc-io/evcc/core/keys"
	"github.com/evcc-io/evcc/core/types"
	"github.com/evcc-io/evcc/db/settings"
	"github.com/evcc-io/evcc/util"
	"github.com/evcc-io/evcc/util/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// lockSite is a site with a power controlled battery (5 kW charge, 3 kW discharge) and a loadpoint fast charging
// with batteryDischargeControl
func lockSite(bat api.Meter, grid, battery float64) (*Site, *Loadpoint) {
	lp := &Loadpoint{status: api.StatusC, mode: api.ModeNow}

	return &Site{
		log:                     util.NewLogger("foo"),
		batteryMeters:           []config.Device[api.Meter]{config.NewStaticDevice(config.Named{Name: "bat"}, bat)},
		batteryMode:             api.BatteryNormal,
		batteryDischargeControl: true,
		loadpoints:              []*Loadpoint{lp},
		metersValid:             true,
		siteState:               siteState{gridPower: grid, battery: types.BatteryState{Power: battery}},
	}, lp
}

// TestDischargeLockHouseLoad guards N14: under the discharge lock a power controlled battery discharges the house
// load the grid would supply otherwise, never into the vehicle and never from the grid
func TestDischargeLockHouseLoad(t *testing.T) {
	for _, tc := range []struct {
		name              string
		grid, battery, lp float64
		expect            float64 // setpoint, positive discharges
	}{
		// Timo: car 2000 W, house 500 W, no pv
		{"house load", 2500, 0, 2000, 500},
		// house 500 W, pv 3000 W, car 2000 W: pv covers the house first, the battery feeds nothing in
		{"pv covers the house", -500, 0, 2000, 0},
		// house 500 W, inverter standby 30 W (pv -30 W), car 2000 W: the standby comes from the grid as well
		{"negative pv", 2530, 0, 2000, 530},
		// the battery's own discharge is part of the house load it covers
		{"while discharging", 2000, 500, 2000, 500},
		{"discharge limit", 6000, 0, 2000, 3000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)

			bat, batCon, batPow := powerBattery(ctrl)
			site, _ := lockSite(bat, tc.grid, tc.battery)

			batCon.EXPECT().SetBatteryMode(api.BatteryNormal)
			batPow.EXPECT().SetBatteryPower(tc.expect)

			site.updateBatteryMode(false, false, api.Rate{}, tc.lp)
			assert.Equal(t, api.BatteryHoldDischarge, site.GetBatteryMode())

			ctrl.Finish()
		})
	}
}

// TestDischargeLockIndependentOfCar guards H3: the house load to cover does not grow with the vehicle, a rising
// vehicle raises the grid by as much
func TestDischargeLockIndependentOfCar(t *testing.T) {
	ctrl := gomock.NewController(t)

	bat, batCon, batPow := powerBattery(ctrl)
	site, _ := lockSite(bat, 2000, 500)

	batCon.EXPECT().SetBatteryMode(api.BatteryNormal)
	batPow.EXPECT().SetBatteryPower(500.0).Times(2)

	site.updateBatteryMode(false, false, api.Rate{}, 2000)

	site.gridPower = 3000
	site.updateBatteryMode(false, false, api.Rate{}, 3000)

	ctrl.Finish()
}

// TestDischargeLockOffset guards H2: rise only when two cycles agree, fall at once
func TestDischargeLockOffset(t *testing.T) {
	ctrl := gomock.NewController(t)

	bat, batCon, batPow := powerBattery(ctrl)
	site, _ := lockSite(bat, 2500, 0)

	batCon.EXPECT().SetBatteryMode(api.BatteryNormal)
	gomock.InOrder(
		batPow.EXPECT().SetBatteryPower(500.0).Times(2),
		batPow.EXPECT().SetBatteryPower(800.0),
		batPow.EXPECT().SetBatteryPower(300.0),
	)

	site.updateBatteryMode(false, false, api.Rate{}, 2000)

	// grid read new, battery read old: 800 W once does not raise the discharge
	site.gridPower, site.battery.Power = 2300, 500
	site.updateBatteryMode(false, false, api.Rate{}, 2000)

	// the second cycle agrees
	site.updateBatteryMode(false, false, api.Rate{}, 2000)

	// falling acts at once
	site.gridPower, site.battery.Power = 1500, 800
	site.updateBatteryMode(false, false, api.Rate{}, 2000)

	ctrl.Finish()
}

// TestDischargeLockFlapping guards H5: a vehicle pausing briefly does not change modes or leases, the lock ends
// three cycles after its trigger
func TestDischargeLockFlapping(t *testing.T) {
	ctrl := gomock.NewController(t)

	bat, batCon, batPow := powerBattery(ctrl)
	site, lp := lockSite(bat, 2500, 0)

	// entering and leaving power control, nothing in between
	batCon.EXPECT().SetBatteryMode(api.BatteryNormal).Times(2)
	batPow.EXPECT().SetBatteryPower(500.0).AnyTimes()

	site.updateBatteryMode(false, false, api.Rate{}, 2000)

	// C -> B -> C within two cycles
	lp.status = api.StatusB
	site.updateBatteryMode(false, false, api.Rate{}, 2000)
	lp.status = api.StatusC
	site.updateBatteryMode(false, false, api.Rate{}, 2000)
	assert.Equal(t, api.BatteryHoldDischarge, site.GetBatteryMode())

	// three cycles without trigger hold on, the fourth releases
	lp.status = api.StatusB
	for range batteryOverrideExitCycles {
		site.updateBatteryMode(false, false, api.Rate{}, 2000)
		assert.Equal(t, api.BatteryHoldDischarge, site.GetBatteryMode())
	}

	site.updateBatteryMode(false, false, api.Rate{}, 2000)
	assert.Equal(t, api.BatteryNormal, site.GetBatteryMode())

	ctrl.Finish()
}

// TestDischargeLockBlind guards H4: blind under the lock holds, normal would discharge into the vehicle
func TestDischargeLockBlind(t *testing.T) {
	ctrl := gomock.NewController(t)

	bat, batCon, _ := powerBattery(ctrl)
	site, _ := lockSite(bat, 2500, 0)
	site.metersValid = false

	batCon.EXPECT().SetBatteryMode(api.BatteryHoldDischarge)

	site.updateBatteryMode(false, false, api.Rate{}, 2000)
	assert.Equal(t, api.BatteryHoldDischarge, site.GetBatteryMode())

	ctrl.Finish()
}

// TestDischargeLockReserveSoc guards that the reserve soc ends the house load cover
func TestDischargeLockReserveSoc(t *testing.T) {
	ctrl := gomock.NewController(t)

	bat, batCon, _ := powerBatteryLimits(ctrl, 5000, 3000)
	site, _ := lockSite(bat, 2500, 0)
	site.battery.Devices = []types.Measurement{batteryMeasurement(10, 10, 90)}

	batCon.EXPECT().SetBatteryMode(api.BatteryHoldDischarge)

	site.updateBatteryMode(false, false, api.Rate{}, 2000)

	ctrl.Finish()
}

// TestDischargeLockPlanWins guards that grid charging wins over the house load cover
func TestDischargeLockPlanWins(t *testing.T) {
	ctrl := gomock.NewController(t)

	bat, batCon, batPow := powerBattery(ctrl)
	site, _ := lockSite(bat, 2500, 0)

	batCon.EXPECT().SetBatteryMode(api.BatteryNormal)
	batPow.EXPECT().SetBatteryPower(-5000.0)

	site.updateBatteryMode(true, false, api.Rate{}, 2000)
	assert.Equal(t, api.BatteryCharge, site.GetBatteryMode())

	ctrl.Finish()
}

// TestDischargeLockGridDischarge guards that grid discharge while a vehicle fast charges covers the house load
// like the lock, without feeding in
func TestDischargeLockGridDischarge(t *testing.T) {
	ctrl := gomock.NewController(t)

	bat, batCon, batPow := powerBattery(ctrl)
	site, _ := lockSite(bat, 2500, 0)
	site.batteryDischargeControl = false

	batCon.EXPECT().SetBatteryMode(api.BatteryNormal)
	batPow.EXPECT().SetBatteryPower(500.0)

	site.updateBatteryMode(false, true, api.Rate{}, 2000)

	ctrl.Finish()
}

// TestDischargeLockModeBattery guards that a battery with modes only holds as upstream
func TestDischargeLockModeBattery(t *testing.T) {
	ctrl := gomock.NewController(t)

	bat, batCon := modeBattery(ctrl, 5000)
	site, _ := lockSite(bat, 2500, 0)

	batCon.EXPECT().SetBatteryMode(api.BatteryHoldDischarge)

	site.updateBatteryMode(false, false, api.Rate{}, 2000)

	ctrl.Finish()
}

// TestDischargeLockGridImportLimit guards H3 with the grid import limit: the battery covers the house, the vehicle
// gets the limit from the grid, the fuse never counts the discharge. 50 kW fuse, G 10 kW, house 3 kW, car 11 kW.
func TestDischargeLockGridImportLimit(t *testing.T) {
	ctrl := gomock.NewController(t)

	bat, batCon, batPow := powerBattery(ctrl)
	site, _ := lockSite(bat, 14000, 0)
	withGridImportLimit(t, site, fuseCircuit(t, ctrl, 50000, 14000), 10000)

	batCon.EXPECT().SetBatteryMode(api.BatteryNormal)
	batPow.EXPECT().SetBatteryPower(3000.0)

	site.updateBatteryMode(false, false, api.Rate{}, 11000)

	// next cycle: 3 + 11 - 3 = 11 kW measured, the car is lowered to the limit of 10 kW
	next := fuseCircuit(t, ctrl, 50000, 11000)
	withGridImportLimit(t, site, next, 10000)
	next.SetBatteryDischarge(3000, 0)
	assert.Equal(t, 10000.0, next.ValidatePower(11000, 11000))

	ctrl.Finish()
}

// fuseCircuit returns a real root circuit with the given fuse whose meter reads power
func fuseCircuit(t *testing.T, ctrl *gomock.Controller, maxPower, power float64) *circuit.Circuit {
	t.Helper()

	m := api.NewMockMeter(ctrl)
	m.EXPECT().CurrentPower().Return(power, nil).AnyTimes()

	c, err := circuit.New(util.NewLogger("foo"), "root", 0, maxPower, m, 0)
	require.NoError(t, err)
	require.NoError(t, c.Update(nil))

	return c
}

// TestPeakCover guards that power controlled batteries in normal operation discharge the import over the grid import
// limit and return to normal after three cycles without discharge, without flapping at the limit
func TestPeakCover(t *testing.T) {
	ctrl := gomock.NewController(t)

	bat, batCon, batPow := powerBattery(ctrl)

	measured := 7000.0
	m := api.NewMockMeter(ctrl)
	m.EXPECT().CurrentPower().DoAndReturn(func() (float64, error) { return measured, nil }).AnyTimes()
	c, err := circuit.New(util.NewLogger("foo"), "root", 0, 10000, m, 0)
	require.NoError(t, err)

	site := &Site{
		log:           util.NewLogger("foo"),
		batteryMeters: []config.Device[api.Meter]{config.NewStaticDevice(config.Named{Name: "bat"}, bat)},
		batteryMode:   api.BatteryNormal,
		metersValid:   true,
	}
	withGridImportLimit(t, site, c, 5000)

	cycle := func(grid, battery float64) {
		measured = grid
		site.gridPower, site.battery.Power = grid, battery
		require.NoError(t, c.Update(nil))
		site.updateBatteryMode(false, false, api.Rate{}, 0)
	}

	gomock.InOrder(
		batCon.EXPECT().SetBatteryMode(api.BatteryNormal),
		batPow.EXPECT().SetBatteryPower(2000.0).Times(4),
		batPow.EXPECT().SetBatteryPower(0.0).Times(2),
		batCon.EXPECT().SetBatteryMode(api.BatteryNormal),
	)

	// 7 kW over 5 kW: discharge 2 kW
	cycle(7000, 0)
	assert.True(t, site.batteryPeakCover)

	// at the limit while discharging, small swings around it within the deadband keep the setpoint
	cycle(5000, 2000)
	cycle(5030, 2000)

	// the house load drops: rise needs two cycles, then no discharge
	cycle(3000, 2000)
	cycle(3000, 0)
	cycle(3000, 0)
	assert.True(t, site.batteryPeakCover)

	// the third cycle without discharge releases to normal
	cycle(3000, 0)
	assert.False(t, site.batteryPeakCover)
	assert.Equal(t, api.BatteryNormal, site.GetBatteryMode())

	ctrl.Finish()
}

// TestPeakCoverBelowLimit guards that below the grid import limit the battery stays in normal, battery boost and
// self-consumption work as upstream
func TestPeakCoverBelowLimit(t *testing.T) {
	ctrl := gomock.NewController(t)

	bat, _, _ := powerBattery(ctrl)

	site := &Site{
		log:           util.NewLogger("foo"),
		batteryMeters: []config.Device[api.Meter]{config.NewStaticDevice(config.Named{Name: "bat"}, bat)},
		batteryMode:   api.BatteryNormal,
		metersValid:   true,
		siteState:     siteState{gridPower: 4000},
	}
	withGridImportLimit(t, site, meteredCircuit(t, ctrl, 4000), 5000)

	// no mode and no setpoint is written
	site.updateBatteryMode(false, false, api.Rate{}, 0)
	assert.False(t, site.batteryPeakCover)

	ctrl.Finish()
}

// TestPeakCoverEnds guards T5: an ended grid import limit ends the peak cover at once
func TestPeakCoverEnds(t *testing.T) {
	ctrl := gomock.NewController(t)

	bat, batCon, batPow := powerBattery(ctrl)

	site := &Site{
		log:           util.NewLogger("foo"),
		batteryMeters: []config.Device[api.Meter]{config.NewStaticDevice(config.Named{Name: "bat"}, bat)},
		batteryMode:   api.BatteryNormal,
		metersValid:   true,
		siteState:     siteState{gridPower: 7000},
	}
	withGridImportLimit(t, site, meteredCircuit(t, ctrl, 7000), 5000)

	gomock.InOrder(
		batCon.EXPECT().SetBatteryMode(api.BatteryNormal),
		batPow.EXPECT().SetBatteryPower(2000.0),
		batCon.EXPECT().SetBatteryMode(api.BatteryNormal),
	)

	site.updateBatteryMode(false, false, api.Rate{}, 0)

	require.NoError(t, site.SetGridImportLimit(0, site.gridImportLimit.validUntil))
	site.updateBatteryMode(false, false, api.Rate{}, 0)
	assert.False(t, site.batteryPeakCover)

	ctrl.Finish()
}

// TestWithoutGridImportLimitUpstream guards that without grid import limit and without lock nothing changes
func TestWithoutGridImportLimitUpstream(t *testing.T) {
	ctrl := gomock.NewController(t)

	bat, _, _ := powerBattery(ctrl)

	site := &Site{
		log:           util.NewLogger("foo"),
		batteryMeters: []config.Device[api.Meter]{config.NewStaticDevice(config.Named{Name: "bat"}, bat)},
		batteryMode:   api.BatteryNormal,
		circuit:       meteredCircuit(t, ctrl, 9000),
		metersValid:   true,
		siteState:     siteState{gridPower: 9000},
	}

	site.updateBatteryMode(false, false, api.Rate{}, 0)
	assert.False(t, site.batteryPeakCover)

	ctrl.Finish()
}

// TestPeakCoverAfterRestart guards P1: after a restart the site mode is unknown, the peak cover starts nonetheless
func TestPeakCoverAfterRestart(t *testing.T) {
	ctrl := gomock.NewController(t)

	bat, batCon, batPow := powerBattery(ctrl)

	site := &Site{
		log:           util.NewLogger("foo"),
		batteryMeters: []config.Device[api.Meter]{config.NewStaticDevice(config.Named{Name: "bat"}, bat)},
		metersValid:   true,
		siteState:     siteState{gridPower: 7000},
	}
	withGridImportLimit(t, site, meteredCircuit(t, ctrl, 7000), 5000)

	batCon.EXPECT().SetBatteryMode(api.BatteryNormal)
	batPow.EXPECT().SetBatteryPower(2000.0)

	site.updateBatteryMode(false, false, api.Rate{}, 0)
	assert.True(t, site.batteryPeakCover)

	ctrl.Finish()
}

// TestBatteryDischargeModeBattery guards P2: a battery with modes discharging in its circuit relieves no fuse either,
// unreadable it counts with the discharge measured last
func TestBatteryDischargeModeBattery(t *testing.T) {
	ctrl := gomock.NewController(t)

	bat, _ := modeBattery(ctrl, 0) // no known limits

	c := meteredCircuit(t, ctrl, 6000) // 10 kW fuse
	site := &Site{
		log:           util.NewLogger("foo"),
		batteryMeters: []config.Device[api.Meter]{config.NewStaticDevice(config.Named{Name: "bat"}, bat)},
		batteryMode:   api.BatteryNormal,
		circuit:       c,
		metersValid:   true,
		siteState:     siteState{gridPower: 6000, battery: types.BatteryState{Power: 3000}},
	}

	// 10 - (6 + 3) = 1 kW, not 4 kW
	site.updateBatteryMode(false, false, api.Rate{}, 0)
	assert.Equal(t, 1000.0, c.ValidatePower(0, 9000))

	// unreadable: the discharge measured last counts
	require.NoError(t, c.Update(nil))
	site.battery.Power, site.batteryFailed = 0, true
	site.updateBatteryMode(false, false, api.Rate{}, 0)
	assert.Equal(t, 1000.0, c.ValidatePower(0, 9000))
}

// TestDischargeLockOptimizer guards that the optimizer's holddischarge wins over the house load cover
func TestDischargeLockOptimizer(t *testing.T) {
	enableAutomatic(t)
	settings.SetString(keys.OptimizerAutomatic, OptimizerAutomaticBattery)

	ctrl := gomock.NewController(t)

	bat, batCon, _ := powerBattery(ctrl)
	site, _ := lockSite(bat, 2500, 0)
	site.setSuggestions(map[string]types.Suggestion{
		batteryKey("bat"): {Action: api.BatteryHoldDischarge.String()},
	})

	batCon.EXPECT().SetBatteryMode(api.BatteryHoldDischarge)

	site.updateBatteryMode(false, false, api.Rate{}, 2000)
	assert.Equal(t, api.BatteryHoldDischarge, site.GetBatteryMode())
	assert.False(t, site.batteryPowerOverride)

	ctrl.Finish()
}

// TestDischargeLockExternalSetpoint guards that an external power setpoint wins over the house load cover
func TestDischargeLockExternalSetpoint(t *testing.T) {
	ctrl := gomock.NewController(t)

	bat, batCon, batPow := powerBattery(ctrl)
	site, _ := lockSite(bat, 2500, 0)
	require.NoError(t, site.SetBatteryPowerExternal(new(1000.0)))
	t.Cleanup(func() { _ = site.SetBatteryPowerExternal(nil) })

	batCon.EXPECT().SetBatteryMode(api.BatteryNormal)
	batPow.EXPECT().SetBatteryPower(1000.0)

	site.updateBatteryMode(false, false, api.Rate{}, 2000)
	assert.Equal(t, api.BatteryCharge, site.GetBatteryMode())
	assert.False(t, site.batteryPowerOverride)

	ctrl.Finish()
}
