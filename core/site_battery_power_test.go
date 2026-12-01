package core

import (
	"testing"
	"time"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/core/types"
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

func powerSite(batteries ...api.Meter) *Site {
	site := &Site{log: util.NewLogger("foo")}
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
