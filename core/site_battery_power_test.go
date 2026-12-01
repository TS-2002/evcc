package core

import (
	"errors"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/core/keys"
	"github.com/evcc-io/evcc/core/types"
	"github.com/evcc-io/evcc/db"
	"github.com/evcc-io/evcc/db/settings"
	"github.com/evcc-io/evcc/util"
	"github.com/evcc-io/evcc/util/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

type powerBattery struct {
	meter api.Meter
	mode  *api.MockBatteryController
	power *api.MockBatteryPowerController
}

func powerBatteryMock(ctrl *gomock.Controller) powerBattery {
	b := powerBattery{
		mode:  batteryControllerMock(ctrl),
		power: api.NewMockBatteryPowerController(ctrl),
	}
	b.meter = &struct {
		api.Meter
		api.BatteryController
		api.BatteryPowerController
	}{
		BatteryController:      b.mode,
		BatteryPowerController: b.power,
	}
	return b
}

// powerSite has both grid switches on, only the max power caps the setpoint
func powerSite(batteries ...api.Meter) *Site {
	site := &Site{log: util.NewLogger("foo"), batteryGridCharge: true, batteryGridDischarge: true}
	for i, b := range batteries {
		site.batteryMeters = append(site.batteryMeters, config.NewStaticDevice(config.Named{Name: string(rune('a' + i))}, b))
	}
	return site
}

func limits(charge, discharge float64) types.Measurement {
	return types.Measurement{MaxChargePower: new(charge), MaxDischargePower: new(discharge)}
}

func TestBatteryPowerSetpoint(t *testing.T) {
	ctrl := gomock.NewController(t)
	b := powerBatteryMock(ctrl)

	site := powerSite(b.meter)
	site.battery.Devices = []types.Measurement{limits(5000, 4000)}
	site.checkBatteryTimeouts(10 * time.Second)

	// startup hands the battery back to normal once
	b.mode.EXPECT().SetBatteryMode(api.BatteryNormal).Times(1)
	assert.False(t, site.updateBatteryPower())
	assert.False(t, site.updateBatteryPower())

	require.NoError(t, site.SetBatteryPowerExternal(new(1000.0)))

	// applied within the limits, no mode written while it holds
	b.power.EXPECT().SetBatteryPower(1000.0).Times(1)
	assert.True(t, site.updateBatteryPower())

	require.NoError(t, site.SetBatteryPowerExternal(new(-9000.0)))
	b.power.EXPECT().SetBatteryPower(-5000.0).Times(1)
	assert.True(t, site.updateBatteryPower())

	require.NoError(t, site.SetBatteryPowerExternal(new(9000.0)))
	b.power.EXPECT().SetBatteryPower(4000.0).Times(1)
	assert.True(t, site.updateBatteryPower())

	// released: back to normal once
	require.NoError(t, site.SetBatteryPowerExternal(nil))
	b.mode.EXPECT().SetBatteryMode(api.BatteryNormal).Times(1)
	assert.False(t, site.updateBatteryPower())
	assert.False(t, site.updateBatteryPower())
	assert.Equal(t, api.BatteryNormal, site.GetBatteryMode())
}

func TestBatteryPowerExpires(t *testing.T) {
	ctrl := gomock.NewController(t)
	b := powerBatteryMock(ctrl)

	site := powerSite(b.meter)
	site.battery.Devices = []types.Measurement{limits(5000, 4000)}
	site.batteryPowerReleased = true

	require.NoError(t, site.SetBatteryPowerExternal(new(1000.0)))
	b.power.EXPECT().SetBatteryPower(1000.0).Times(1)
	assert.True(t, site.updateBatteryPower())

	// not set again for longer than the timeout
	site.batteryPowerExternalTimer = time.Now().Add(-batteryPowerExternalTimeout - time.Second)
	b.mode.EXPECT().SetBatteryMode(api.BatteryNormal).Times(1)
	assert.False(t, site.updateBatteryPower())
	assert.Nil(t, site.GetBatteryPowerExternal())
}

func TestBatteryPowerWithoutLimits(t *testing.T) {
	ctrl := gomock.NewController(t)
	b := powerBatteryMock(ctrl)

	site := powerSite(b.meter)
	site.battery.Devices = []types.Measurement{{}}
	site.batteryPowerReleased = true

	// no limits read: no command
	require.NoError(t, site.SetBatteryPowerExternal(new(1000.0)))
	assert.True(t, site.updateBatteryPower())
}

func TestBatteryPowerModeOnlyUntouched(t *testing.T) {
	ctrl := gomock.NewController(t)
	b := powerBatteryMock(ctrl)
	modeOnly := batteryControllerMock(ctrl)

	site := powerSite(b.meter, &struct {
		api.Meter
		api.BatteryController
	}{BatteryController: modeOnly})
	site.battery.Devices = []types.Measurement{limits(5000, 4000), {}}
	site.batteryPowerReleased = true

	require.NoError(t, site.SetBatteryPowerExternal(new(-2000.0)))
	b.power.EXPECT().SetBatteryPower(-2000.0).Times(1)
	assert.True(t, site.updateBatteryPower())
}

func TestBatteryPowerShares(t *testing.T) {
	bb := []batteryPowerShare{
		{charge: new(3000.0), discharge: new(1000.0)},
		{charge: new(1000.0), discharge: new(3000.0)},
	}
	assert.Equal(t, []float64{1000, 3000}, batteryPowerShares(bb, 4000))
	assert.Equal(t, []float64{-3000, -1000}, batteryPowerShares(bb, -4000))

	bb[1].charge = nil
	assert.Equal(t, []float64{-2000, -2000}, batteryPowerShares(bb, -4000))
}

func TestBatteryPowerModeReplacesSetpoint(t *testing.T) {
	ctrl := gomock.NewController(t)
	b := powerBatteryMock(ctrl)

	site := powerSite(b.meter)

	require.NoError(t, site.SetBatteryPowerExternal(new(1000.0)))
	require.NoError(t, site.SetBatteryModeExternal(api.BatteryHoldDischarge))
	assert.Nil(t, site.GetBatteryPowerExternal())

	// a setpoint replaces the external mode
	require.NoError(t, site.SetBatteryPowerExternal(new(1000.0)))
	assert.Equal(t, api.BatteryUnknown, site.GetBatteryModeExternal())

	// clearing the mode leaves the setpoint alone
	require.NoError(t, site.SetBatteryModeExternal(api.BatteryUnknown))
	assert.NotNil(t, site.GetBatteryPowerExternal())
}

// batteryCycle runs the battery part of a control cycle: the setpoint, or the modes without one, and the device grid
// charging. It reports whether the setpoint holds.
func batteryCycle(site *Site) bool {
	site.updateBatteries(false, false, api.Rate{})
	return site.GetBatteryPowerExternal() != nil
}

// an external mode set after a setpoint held longer than the mode timeout expires as well
func TestBatteryPowerThenModeExpires(t *testing.T) {
	ctrl := gomock.NewController(t)
	b := powerBatteryMock(ctrl)

	site := powerSite(b.meter)
	site.battery.Devices = []types.Measurement{limits(5000, 5000)}
	site.batteryPowerReleased = true

	require.NoError(t, site.SetBatteryModeExternal(api.BatteryHoldDischarge))
	b.mode.EXPECT().SetBatteryMode(api.BatteryHoldDischarge).Times(1)
	batteryCycle(site)

	// the setpoint replaces the mode and is held for longer than the mode timeout
	require.NoError(t, site.SetBatteryPowerExternal(new(1000.0)))
	b.power.EXPECT().SetBatteryPower(1000.0).Times(1)
	batteryCycle(site)

	site.batteryModeExternalTimer = site.batteryModeExternalTimer.Add(-time.Hour)
	require.NoError(t, site.SetBatteryPowerExternal(new(1000.0)))
	b.power.EXPECT().SetBatteryPower(1000.0).Times(1)
	batteryCycle(site)

	// a new mode replaces the setpoint, written once without normal before
	require.NoError(t, site.SetBatteryModeExternal(api.BatteryHoldDischarge))
	b.mode.EXPECT().SetBatteryMode(api.BatteryHoldDischarge).Times(1)
	batteryCycle(site)
	batteryCycle(site)
	assert.Equal(t, api.BatteryHoldDischarge, site.GetBatteryMode())

	// the client stops calling: the mode expires and the battery returns to normal
	site.batteryModeExternalTimer = site.batteryModeExternalTimer.Add(-time.Hour)
	b.mode.EXPECT().SetBatteryMode(api.BatteryNormal).Times(1)
	batteryCycle(site)
	batteryCycle(site)

	assert.Equal(t, api.BatteryUnknown, site.GetBatteryModeExternal())
	assert.Equal(t, api.BatteryNormal, site.GetBatteryMode())
	assert.True(t, site.batteryModeExternalTimer.IsZero())
}

// a failed mode write after a setpoint is retried, the battery is not handed back to normal in between
func TestBatteryPowerToModeRetried(t *testing.T) {
	ctrl := gomock.NewController(t)
	b := powerBatteryMock(ctrl)

	site := powerSite(b.meter)
	site.battery.Devices = []types.Measurement{limits(5000, 5000)}
	site.batteryPowerReleased = true

	require.NoError(t, site.SetBatteryPowerExternal(new(-1000.0)))
	b.power.EXPECT().SetBatteryPower(-1000.0).Times(1)
	batteryCycle(site)

	require.NoError(t, site.SetBatteryModeExternal(api.BatteryCharge))
	b.mode.EXPECT().SetBatteryMode(api.BatteryCharge).Return(errors.New("offline")).Times(1)
	batteryCycle(site)

	b.mode.EXPECT().SetBatteryMode(api.BatteryCharge).Times(1)
	batteryCycle(site)
	assert.Equal(t, api.BatteryCharge, site.GetBatteryMode())
}

func TestBatteryPowerNotAvailable(t *testing.T) {
	ctrl := gomock.NewController(t)

	site := powerSite(&struct {
		api.Meter
		api.BatteryController
	}{BatteryController: batteryControllerMock(ctrl)})

	assert.ErrorIs(t, site.SetBatteryPowerExternal(new(1000.0)), ErrBatteryControlNotAvailable)
}

func TestBatteryTimeoutTooShort(t *testing.T) {
	ctrl := gomock.NewController(t)
	b := powerBatteryMock(ctrl)

	refresher := api.NewMockBatteryRefresher(ctrl)
	refresher.EXPECT().BatteryTimeout().Return(time.Minute).AnyTimes()

	meter := &struct {
		api.Meter
		api.BatteryController
		api.BatteryPowerController
		api.BatteryRefresher
	}{
		BatteryController:      b.mode,
		BatteryPowerController: b.power,
		BatteryRefresher:       refresher,
	}

	site := powerSite(meter)

	site.checkBatteryTimeouts(30 * time.Second)
	assert.True(t, site.hasBatteryPowerControl())

	site.checkBatteryTimeouts(31 * time.Second)
	assert.False(t, site.hasBatteryPowerControl())

	// refreshed once per cycle
	refresher.EXPECT().RefreshBattery().Times(1)
	site.refreshBatteries()
}

// TestCapBatteryPower runs the cap table of the contract: max 5000 W each way, measurement read in this cycle unless
// said otherwise. Signs: setpoint and battery positive discharge, grid positive imports.
func TestCapBatteryPower(t *testing.T) {
	const on, off = true, false
	read := func(f float64) *float64 { return &f }

	for _, tc := range []struct {
		name              string
		charge, discharge bool
		grid, battery     *float64 // nil = not read in this cycle
		power, effective  float64
		reason            string
	}{
		{"charge off: surplus", off, on, read(-3000), read(0), -5000, -3000, batteryCapGridCharge},
		{"charge off: import", off, on, read(800), read(0), -2000, 0, batteryCapGridCharge},
		{"charge off: surplus plus charging", off, on, read(-500), read(-2000), -4000, -2500, batteryCapGridCharge},
		{"charge on", on, on, read(800), read(0), -5000, -5000, ""},
		{"discharge off: load", on, off, read(1000), read(3000), 6000, 4000, batteryCapGridDischarge},
		{"discharge off: load drop", on, off, read(-2000), read(3000), 3000, 1000, batteryCapGridDischarge},
		{"discharge off: export", on, off, read(-1000), read(0), 2000, 0, batteryCapGridDischarge},
		{"discharge on", on, on, read(-1000), read(0), 2000, 2000, ""},
		{"both off: max narrower", off, off, read(20000), read(0), 8000, 5000, batteryCapMax},
		{"discharge off: max narrower than load", on, off, read(9000), read(0), 8000, 5000, batteryCapMax},
		{"discharge off: load narrower than max", on, off, read(3000), read(0), 8000, 3000, batteryCapGridDischarge},
		{"tie: max", on, off, read(5000), read(0), 8000, 5000, batteryCapMax},
		{"0 W never capped", off, off, read(1234), read(-500), 0, 0, ""},
		{"0 W never capped, not read", off, off, nil, nil, 0, 0, ""},
		{"grid not read", off, on, nil, read(1000), -2000, 0, batteryCapNoMeasurement},
		{"battery not read", on, off, read(4000), nil, 3000, 0, batteryCapNoMeasurement},
		{"not read, direction on", off, on, nil, read(0), 3000, 3000, ""},
		{"not read, max", on, off, read(4000), nil, -8000, -5000, batteryCapMax},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			b := powerBatteryMock(ctrl)

			site := powerSite(b.meter)
			site.batteryGridCharge, site.batteryGridDischarge = tc.charge, tc.discharge
			site.batteryPowerReleased = true

			m := limits(5000, 5000)
			if tc.grid != nil {
				site.gridFresh, site.gridPower = true, *tc.grid
			}
			site.batteriesFresh = []bool{tc.battery != nil}
			if tc.battery != nil {
				m.Power = *tc.battery
			}
			site.battery.Devices = []types.Measurement{m}

			require.NoError(t, site.SetBatteryPowerExternal(new(tc.power)))
			b.power.EXPECT().SetBatteryPower(tc.effective).Times(1)
			assert.True(t, site.updateBatteryPower())

			applied := site.batteryPowerApplied
			require.NotNil(t, applied.requested)
			assert.Equal(t, tc.power, *applied.requested)
			assert.Equal(t, tc.effective, *applied.effective)
			assert.Equal(t, tc.reason, applied.reason)
		})
	}
}

// TestCapBatteryPowerWithoutGridMeter guards that a site without grid meter, its grid power estimated, caps every
// direction switched off at 0
func TestCapBatteryPowerWithoutGridMeter(t *testing.T) {
	for _, power := range []float64{3000, -3000} {
		ctrl := gomock.NewController(t)
		b := powerBatteryMock(ctrl)

		site := powerSite(b.meter)
		site.batteryGridCharge, site.batteryGridDischarge = false, false
		site.batteryPowerReleased = true
		site.battery.Devices = []types.Measurement{limits(5000, 5000)}
		site.batteriesFresh = []bool{true}

		require.NoError(t, site.updateGridMeter())
		site.gridPower = 3000 // estimated

		require.NoError(t, site.SetBatteryPowerExternal(new(power)))
		b.power.EXPECT().SetBatteryPower(0.0).Times(1)
		assert.True(t, site.updateBatteryPower())
		assert.Equal(t, batteryCapNoMeasurement, site.batteryPowerApplied.reason)
	}
}

// TestCapBatteryPowerTwoBatteries guards that the total is capped before the split: the battery without known
// limits gets no setpoint and the sum stays within the cap
func TestCapBatteryPowerTwoBatteries(t *testing.T) {
	ctrl := gomock.NewController(t)
	a, b := powerBatteryMock(ctrl), powerBatteryMock(ctrl)

	site := powerSite(a.meter, b.meter)
	site.batteryGridDischarge = false
	site.batteryPowerReleased = true
	site.gridFresh, site.gridPower = true, 4000
	site.batteriesFresh = []bool{true, true}
	site.battery.Devices = []types.Measurement{limits(5000, 5000), {}}

	require.NoError(t, site.SetBatteryPowerExternal(new(6000.0)))
	a.power.EXPECT().SetBatteryPower(2000.0).Times(1)
	assert.True(t, site.updateBatteryPower())

	assert.Equal(t, 4000.0, *site.batteryPowerApplied.effective)
	assert.Equal(t, batteryCapGridDischarge, site.batteryPowerApplied.reason)
}

// TestBatteryPowerNoCapWithoutSetpoint guards that without a setpoint nothing is capped or reported
func TestBatteryPowerNoCapWithoutSetpoint(t *testing.T) {
	ctrl := gomock.NewController(t)
	b := powerBatteryMock(ctrl)

	site := powerSite(b.meter)
	site.batteryGridCharge, site.batteryGridDischarge = false, false
	site.batteryPowerReleased = true

	assert.False(t, site.updateBatteryPower())
	assert.Equal(t, batteryPowerCap{}, site.batteryPowerApplied)
}

// cleanSwitchSettings removes the switches persisted by a test, from the settings only: another test may have left a
// database without them
func cleanSwitchSettings(t *testing.T) {
	t.Helper()

	instance := db.Instance
	db.Instance = nil

	clean := func() {
		require.NoError(t, settings.Delete(keys.BatteryGridCharge))
		require.NoError(t, settings.Delete(keys.BatteryGridDischarge))
	}
	clean()

	t.Cleanup(func() {
		clean()
		db.Instance = instance
	})
}

type gridChargeBattery struct {
	powerBattery
	grid *api.MockBatteryGridChargeController
}

func gridChargeBatteryMock(ctrl *gomock.Controller) gridChargeBattery {
	b := gridChargeBattery{powerBattery: powerBatteryMock(ctrl), grid: api.NewMockBatteryGridChargeController(ctrl)}
	b.meter = &struct {
		api.Meter
		api.BatteryController
		api.BatteryPowerController
		api.BatteryGridChargeController
	}{
		BatteryController:           b.mode,
		BatteryPowerController:      b.power,
		BatteryGridChargeController: b.grid,
	}
	return b
}

// TestBatteryGridChargeDevice guards the device's grid charging: enabled while a setpoint holds and grid charging is
// on, written before the setpoint and on change only, disabled once on switch off, release, expiry and at startup,
// retried in the next cycle after a failed write
func TestBatteryGridChargeDevice(t *testing.T) {
	cleanSwitchSettings(t)
	ctrl := gomock.NewController(t)
	b := gridChargeBatteryMock(ctrl)

	site := powerSite(b.meter)
	site.batteryGridCharge = false
	site.battery.Devices = []types.Measurement{limits(5000, 5000)}
	site.batteriesFresh = []bool{true}
	site.gridFresh, site.gridPower = true, 0
	site.checkBatteryTimeouts(10 * time.Second)

	// startup: back to normal, then disabled once
	gomock.InOrder(
		b.mode.EXPECT().SetBatteryMode(api.BatteryNormal).Times(1),
		b.grid.EXPECT().SetBatteryGridCharge(false).Times(1),
	)
	assert.False(t, batteryCycle(site))
	assert.False(t, batteryCycle(site))

	// grid charging on, the setpoint begins: enabled before it is written
	require.NoError(t, site.SetBatteryGridCharge(true))
	require.NoError(t, site.SetBatteryPowerExternal(new(-2000.0)))
	gomock.InOrder(
		b.grid.EXPECT().SetBatteryGridCharge(true).Times(1),
		b.power.EXPECT().SetBatteryPower(-2000.0).Times(1),
	)
	assert.True(t, batteryCycle(site))

	// no more writes, not on a sign change either
	for _, p := range []float64{-1000, 1000, 0, -3000} {
		require.NoError(t, site.SetBatteryPowerExternal(new(p)))
		b.power.EXPECT().SetBatteryPower(p).Times(1)
		assert.True(t, batteryCycle(site))
	}

	// switched off: disabled once, the cap carries the rest
	require.NoError(t, site.SetBatteryGridCharge(false))
	b.grid.EXPECT().SetBatteryGridCharge(false).Times(1)
	b.power.EXPECT().SetBatteryPower(0.0).Times(2)
	assert.True(t, batteryCycle(site))
	assert.True(t, batteryCycle(site))

	// on again, then released: disabled once
	require.NoError(t, site.SetBatteryGridCharge(true))
	b.grid.EXPECT().SetBatteryGridCharge(true).Times(1)
	b.power.EXPECT().SetBatteryPower(-3000.0).Times(1)
	assert.True(t, batteryCycle(site))

	require.NoError(t, site.SetBatteryPowerExternal(nil))
	b.grid.EXPECT().SetBatteryGridCharge(false).Times(1)
	b.mode.EXPECT().SetBatteryMode(api.BatteryNormal).Times(1)
	assert.False(t, batteryCycle(site))
	assert.False(t, batteryCycle(site))

	// expiry: disabled once
	require.NoError(t, site.SetBatteryPowerExternal(new(-1000.0)))
	b.grid.EXPECT().SetBatteryGridCharge(true).Times(1)
	b.power.EXPECT().SetBatteryPower(-1000.0).Times(1)
	assert.True(t, batteryCycle(site))

	site.batteryPowerExternalTimer = time.Now().Add(-batteryPowerExternalTimeout - time.Second)
	b.grid.EXPECT().SetBatteryGridCharge(false).Times(1)
	b.mode.EXPECT().SetBatteryMode(api.BatteryNormal).Times(1)
	assert.False(t, batteryCycle(site))
	assert.False(t, batteryCycle(site))

	// a failed write is retried in the next cycle, the setpoint is written anyway
	require.NoError(t, site.SetBatteryPowerExternal(new(-1000.0)))
	gomock.InOrder(
		b.grid.EXPECT().SetBatteryGridCharge(true).Return(errors.New("timeout")).Times(1),
		b.grid.EXPECT().SetBatteryGridCharge(true).Times(1),
	)
	b.power.EXPECT().SetBatteryPower(-1000.0).Times(3)
	assert.True(t, batteryCycle(site))
	assert.True(t, batteryCycle(site))
	assert.True(t, batteryCycle(site))
}

// TestBatteryGridSwitchesRestore guards that after a restart the switches are off unless stored, and stored ones
// are restored
func TestBatteryGridSwitchesRestore(t *testing.T) {
	ctrl := gomock.NewController(t)
	b := powerBatteryMock(ctrl)

	cleanSwitchSettings(t)

	site := powerSite(b.meter)
	site.batteryGridCharge, site.batteryGridDischarge = false, false
	require.NoError(t, site.restoreBatteryGridSwitches())
	assert.False(t, site.GetBatteryGridCharge())
	assert.False(t, site.GetBatteryGridDischarge())

	require.NoError(t, site.SetBatteryGridCharge(true))
	require.NoError(t, site.SetBatteryGridDischarge(true))

	restarted := powerSite(b.meter)
	restarted.batteryGridCharge, restarted.batteryGridDischarge = false, false
	require.NoError(t, restarted.restoreBatteryGridSwitches())
	assert.True(t, restarted.GetBatteryGridCharge())
	assert.True(t, restarted.GetBatteryGridDischarge())
}

// TestBatteryGridChargeSetpointOnly guards that a battery with a power setpoint only enables the switches
func TestBatteryGridChargeSetpointOnly(t *testing.T) {
	cleanSwitchSettings(t)
	ctrl := gomock.NewController(t)

	site := powerSite(&struct {
		api.Meter
		api.BatteryPowerController
	}{BatteryPowerController: api.NewMockBatteryPowerController(ctrl)})

	assert.True(t, site.hasBatteryControl())
	assert.NoError(t, site.SetBatteryGridCharge(true))
	assert.NoError(t, site.SetBatteryGridDischarge(true))

	assert.ErrorIs(t, powerSite().SetBatteryGridCharge(true), ErrBatteryControlNotAvailable)
}

// TestBatteryGridChargeShutdown guards that shutdown disables the device grid charging and hands the battery back
func TestBatteryGridChargeShutdown(t *testing.T) {
	cleanSwitchSettings(t)
	ctrl := gomock.NewController(t)
	b := gridChargeBatteryMock(ctrl)

	site := powerSite(b.meter)
	site.battery.Devices = []types.Measurement{limits(5000, 5000)}
	site.batteriesFresh = []bool{true}
	site.gridFresh = true
	site.batteryPowerReleased = true

	require.NoError(t, site.SetBatteryPowerExternal(new(-1000.0)))
	b.grid.EXPECT().SetBatteryGridCharge(true).Times(1)
	b.power.EXPECT().SetBatteryPower(-1000.0).Times(1)
	assert.True(t, site.updateBatteryPower())

	gomock.InOrder(
		b.mode.EXPECT().SetBatteryMode(api.BatteryNormal).Times(1),
		b.grid.EXPECT().SetBatteryGridCharge(false).Times(1),
	)
	site.releaseBatteriesOnShutdown()
}

// TestBatteryGridChargeExcluded guards that a battery excluded from the power setpoint gets its grid charging disabled
func TestBatteryGridChargeExcluded(t *testing.T) {
	cleanSwitchSettings(t)
	ctrl := gomock.NewController(t)
	b := gridChargeBatteryMock(ctrl)

	refresher := api.NewMockBatteryRefresher(ctrl)
	refresher.EXPECT().BatteryTimeout().Return(time.Minute).AnyTimes()
	refresher.EXPECT().RefreshBattery().AnyTimes()

	meter := &struct {
		api.Meter
		api.BatteryController
		api.BatteryPowerController
		api.BatteryGridChargeController
		api.BatteryRefresher
	}{
		BatteryController:           b.mode,
		BatteryPowerController:      b.power,
		BatteryGridChargeController: b.grid,
		BatteryRefresher:            refresher,
	}

	site := powerSite(meter)
	site.battery.Devices = []types.Measurement{limits(5000, 5000)}
	site.batteriesFresh = []bool{true}
	site.gridFresh = true
	site.checkBatteryTimeouts(10 * time.Second)
	site.batteryPowerReleased = true

	require.NoError(t, site.SetBatteryPowerExternal(new(-1000.0)))
	b.grid.EXPECT().SetBatteryGridCharge(true).Times(1)
	b.power.EXPECT().SetBatteryPower(-1000.0).Times(1)
	assert.True(t, batteryCycle(site))

	// excluded, the device timeout too short for the interval: no setpoint for it, grid charging off once
	site.checkBatteryTimeouts(time.Minute)
	b.grid.EXPECT().SetBatteryGridCharge(false).Times(1)
	batteryCycle(site)
	batteryCycle(site)
}

// TestCheckGridMeterPowerControl guards the warning about a grid meter of the same template without the setpoint's
// not available handling
func TestCheckGridMeterPowerControl(t *testing.T) {
	ctrl := gomock.NewController(t)
	b := powerBatteryMock(ctrl)

	for _, tc := range []struct {
		grid config.Named
		warn bool
	}{
		{config.Named{Name: "grid", Type: "template", Other: map[string]any{"template": "huawei-sun2000-hybrid"}}, true},
		{config.Named{Name: "grid", Type: "template", Other: map[string]any{"template": "huawei-sun2000-hybrid", "batteryPowerControl": "true"}}, false},
		{config.Named{Name: "grid", Type: "template", Other: map[string]any{"template": "other"}}, false},
		{config.Named{Name: "grid", Type: "custom"}, false},
	} {
		site := &Site{log: util.NewLogger("foo")}
		site.batteryMeters = []config.Device[api.Meter]{config.NewStaticDevice(config.Named{
			Name: "a", Type: "template", Other: map[string]any{"template": "huawei-sun2000-hybrid", "batterypowercontrol": true},
		}, b.meter)}
		site.gridMeter = config.NewStaticDevice(tc.grid, api.Meter(nil))

		if tc.warn {
			assert.Equal(t, []string{"a"}, site.checkGridMeterPowerControl(), tc.grid)
		} else {
			assert.Empty(t, site.checkGridMeterPowerControl(), tc.grid)
		}
	}
}

// TestBatteryGridChargeMode guards the device grid charging without setpoint: enabled for the charge mode while grid
// charging is allowed, written after the mode and on change only, so a held mode writes nothing. A change between
// setpoint and mode writes it at most once.
func TestBatteryGridChargeMode(t *testing.T) {
	cleanSwitchSettings(t)
	ctrl := gomock.NewController(t)
	b := gridChargeBatteryMock(ctrl)

	site := powerSite(b.meter)
	site.battery.Devices = []types.Measurement{limits(5000, 5000)}
	site.batteriesFresh = []bool{true}
	site.gridFresh = true
	site.checkBatteryTimeouts(10 * time.Second)

	// startup: normal, then disabled once
	gomock.InOrder(
		b.mode.EXPECT().SetBatteryMode(api.BatteryNormal),
		b.grid.EXPECT().SetBatteryGridCharge(false),
	)
	batteryCycle(site)
	batteryCycle(site)

	// charge mode with grid charging allowed: enabled after the mode, then held without writes
	require.NoError(t, site.SetBatteryModeExternal(api.BatteryCharge))
	gomock.InOrder(
		b.mode.EXPECT().SetBatteryMode(api.BatteryCharge),
		b.grid.EXPECT().SetBatteryGridCharge(true),
	)
	for range 10 {
		batteryCycle(site)
	}

	// switched off and on while the mode holds: once each
	require.NoError(t, site.SetBatteryGridCharge(false))
	b.grid.EXPECT().SetBatteryGridCharge(false)
	batteryCycle(site)
	batteryCycle(site)

	require.NoError(t, site.SetBatteryGridCharge(true))
	b.grid.EXPECT().SetBatteryGridCharge(true)
	batteryCycle(site)
	batteryCycle(site)

	// a setpoint takes over: no grid charge write, it is enabled already
	require.NoError(t, site.SetBatteryPowerExternal(new(-1000.0)))
	b.power.EXPECT().SetBatteryPower(-1000.0).Times(2)
	assert.True(t, batteryCycle(site))
	assert.True(t, batteryCycle(site))

	// a hold mode replaces it: the mode, then disabled once
	require.NoError(t, site.SetBatteryModeExternal(api.BatteryHoldDischarge))
	gomock.InOrder(
		b.mode.EXPECT().SetBatteryMode(api.BatteryHoldDischarge),
		b.grid.EXPECT().SetBatteryGridCharge(false),
	)
	for range 5 {
		assert.False(t, batteryCycle(site))
	}

	// back to the charge mode: the mode, then enabled once
	require.NoError(t, site.SetBatteryModeExternal(api.BatteryCharge))
	gomock.InOrder(
		b.mode.EXPECT().SetBatteryMode(api.BatteryCharge),
		b.grid.EXPECT().SetBatteryGridCharge(true),
	)
	batteryCycle(site)
	batteryCycle(site)

	// grid charging off: the charge mode charges from pv only
	require.NoError(t, site.SetBatteryGridCharge(false))
	b.grid.EXPECT().SetBatteryGridCharge(false)
	batteryCycle(site)
}

// TestBatteryGridChargeModeSetpointToCharge guards the change from a setpoint to the charge mode with grid charging
// allowed: the mode write leaves the device grid charging unknown, it is written once right after the mode
func TestBatteryGridChargeModeSetpointToCharge(t *testing.T) {
	cleanSwitchSettings(t)
	ctrl := gomock.NewController(t)
	b := gridChargeBatteryMock(ctrl)

	site := powerSite(b.meter)
	site.battery.Devices = []types.Measurement{limits(5000, 5000)}
	site.batteriesFresh = []bool{true}
	site.gridFresh = true
	site.batteryPowerReleased = true

	require.NoError(t, site.SetBatteryPowerExternal(new(-1000.0)))
	gomock.InOrder(
		b.grid.EXPECT().SetBatteryGridCharge(true),
		b.power.EXPECT().SetBatteryPower(-1000.0),
	)
	batteryCycle(site)

	require.NoError(t, site.SetBatteryModeExternal(api.BatteryCharge))
	gomock.InOrder(
		b.mode.EXPECT().SetBatteryMode(api.BatteryCharge),
		b.grid.EXPECT().SetBatteryGridCharge(true),
	)
	for range 5 {
		batteryCycle(site)
	}
}

// TestBatteryGridChargeWithoutPowerControl guards that a battery with modes only is left as upstream: no grid charge
// is written, the charge mode is
func TestBatteryGridChargeWithoutPowerControl(t *testing.T) {
	cleanSwitchSettings(t)
	ctrl := gomock.NewController(t)
	mode := batteryControllerMock(ctrl)

	site := powerSite(&struct {
		api.Meter
		api.BatteryController
	}{BatteryController: mode})
	site.checkBatteryTimeouts(10 * time.Second)
	require.NoError(t, site.SetBatteryGridCharge(true))

	require.NoError(t, site.SetBatteryModeExternal(api.BatteryCharge))
	mode.EXPECT().SetBatteryMode(api.BatteryCharge)
	for range 3 {
		batteryCycle(site)
	}
}

// TestBatteryShutdownDuringCycle guards that the release on shutdown waits for a running cycle and that no later
// cycle writes a setpoint or enables grid charging again
func TestBatteryShutdownDuringCycle(t *testing.T) {
	cleanSwitchSettings(t)
	ctrl := gomock.NewController(t)
	b := gridChargeBatteryMock(ctrl)

	var (
		mu     sync.Mutex
		writes []string
	)
	record := func(s string) {
		mu.Lock()
		writes = append(writes, s)
		mu.Unlock()
	}

	b.power.EXPECT().SetBatteryPower(gomock.Any()).DoAndReturn(func(float64) error {
		record("power")
		return nil
	}).AnyTimes()
	b.grid.EXPECT().SetBatteryGridCharge(gomock.Any()).DoAndReturn(func(v bool) error {
		record(fmt.Sprintf("grid %t", v))
		return nil
	}).AnyTimes()
	b.mode.EXPECT().SetBatteryMode(gomock.Any()).DoAndReturn(func(m api.BatteryMode) error {
		record("mode " + m.String())
		return nil
	}).AnyTimes()

	site := powerSite(b.meter)
	site.battery.Devices = []types.Measurement{limits(5000, 5000)}
	site.batteriesFresh = []bool{true}
	site.gridFresh = true
	site.batteryPowerReleased = true

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 200 {
			// alternating setpoints, each written
			_ = site.SetBatteryPowerExternal(new(-1000.0 - float64(i%2)*100))
			batteryCycle(site)
		}
	}()

	for {
		mu.Lock()
		n := len(writes)
		mu.Unlock()
		if n > 10 {
			break
		}
		runtime.Gosched()
	}

	site.releaseBatteriesOnShutdown()

	mu.Lock()
	released := len(writes)
	assert.Equal(t, []string{"mode normal", "grid false"}, writes[released-2:])
	mu.Unlock()

	<-done

	mu.Lock()
	defer mu.Unlock()
	assert.Len(t, writes, released, "written after the release: %v", writes[released:])
}
