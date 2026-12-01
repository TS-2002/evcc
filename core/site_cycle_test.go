package core

import (
	"errors"
	"testing"
	"time"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/core/keys"
	"github.com/evcc-io/evcc/core/types"
	"github.com/evcc-io/evcc/util"
	"github.com/evcc-io/evcc/util/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// cycleGolden is the cycle message of the contract with an external controller: topic <root>/site/cycle, one JSON
// object, byte for byte. gridPower W, positive imports; batteryPower W, positive discharges; batterySoc % only when
// read in this cycle; maxChargePower/maxDischargePower W, positive, summed over the batteries with a power setpoint as
// capped in this cycle, left out when one is unknown; batteryPowerRequested/batteryPowerEffective W, the external
// setpoint of this cycle and as applied after capping, left out without one; batteryPowerCapReason max, gridCharge,
// gridDischarge or noMeasurement, left out when not capped; batteryGridCharge/batteryGridDischarge the switches.
const cycleGolden = `{"cycle":1,"time":"2026-12-01T10:00:00Z","gridPower":-1200,"batteryPower":-800,"batterySoc":55,"maxChargePower":5000,"maxDischargePower":4000,"batteryPowerRequested":-3000,"batteryPowerEffective":-2000,"batteryPowerCapReason":"gridCharge","batteryGridCharge":false,"batteryGridDischarge":true}`

func cycleSite(t *testing.T) (*Site, chan util.Param) {
	site, _, ch := cycleSiteBattery(t)
	return site, ch
}

func cycleSiteBattery(t *testing.T) (*Site, powerBattery, chan util.Param) {
	t.Helper()

	ctrl := gomock.NewController(t)
	b := powerBatteryMock(ctrl)

	ch := make(chan util.Param, 1)
	site := powerSite(b.meter)
	site.valueChan = ch

	site.gridFresh, site.gridPower = true, 1200
	site.batteryPowerFresh, site.batterySocFresh = true, true
	site.battery.Power, site.battery.Soc = -800, 55
	m := limits(5000, 4000)
	m.Soc, m.Power = new(55.0), -800
	site.battery.Devices = []types.Measurement{m}
	site.batteriesFresh = []bool{true}

	return site, b, ch
}

var cycleTime = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func TestCycleGolden(t *testing.T) {
	site, b, ch := cycleSiteBattery(t)
	site.gridPower = -1200
	site.batteryGridCharge = false
	site.batteryPowerReleased = true

	// grid charging off: the charge is capped at the surplus, grid plus battery
	require.NoError(t, site.SetBatteryPowerExternal(new(-3000.0)))
	<-ch // batteryPowerExternal
	b.power.EXPECT().SetBatteryPower(-2000.0).Times(1)
	require.True(t, site.updateBatteryPower())

	site.publishCycle(cycleTime)

	p := <-ch
	require.Equal(t, keys.Cycle, p.Key)

	c := p.Val.(cycleState)
	res, err := c.MarshalBytes()
	require.NoError(t, err)
	assert.Equal(t, cycleGolden, string(res))

	// one MQTT message
	var _ api.BytesMarshaler = c
}

// TestCycleSetpointLeftOut guards that without a setpoint its fields are left out and the switches are sent
func TestCycleSetpointLeftOut(t *testing.T) {
	site, ch := cycleSite(t)
	site.publishCycle(cycleTime)

	res, err := (<-ch).Val.(cycleState).MarshalBytes()
	require.NoError(t, err)
	assert.Equal(t, `{"cycle":1,"time":"2026-12-01T10:00:00Z","gridPower":1200,"batteryPower":-800,"batterySoc":55,"maxChargePower":5000,"maxDischargePower":4000,"batteryGridCharge":true,"batteryGridDischarge":true}`, string(res))
}

func TestCycleIncomplete(t *testing.T) {
	// grid or battery power not read in this cycle: no message
	for _, tc := range []func(*Site){
		func(s *Site) { s.gridFresh = false },
		func(s *Site) { s.batteryPowerFresh = false },
	} {
		site, ch := cycleSite(t)
		tc(site)
		site.publishCycle(cycleTime)
		assert.Empty(t, ch)
		assert.Zero(t, site.cycle, "counter unchanged")
	}

	// soc not read: message without soc, never 0 or the last value
	site, ch := cycleSite(t)
	site.batterySocFresh = false
	site.publishCycle(cycleTime)
	c := (<-ch).Val.(cycleState)
	assert.Nil(t, c.BatterySoc)

	// a battery's limit unknown: both limits left out
	site, ch = cycleSite(t)
	site.battery.Devices = []types.Measurement{{MaxChargePower: new(5000.0), Soc: new(55.0)}}
	site.publishCycle(cycleTime)
	c = (<-ch).Val.(cycleState)
	assert.Nil(t, c.MaxChargePower)
	assert.Nil(t, c.MaxDischargePower)
}

// TestCycleBatteryReadFailed guards that a failed battery power read, which the measurement shows as 0 W, suppresses
// the message, and a failed soc read leaves the soc out
func TestCycleBatteryReadFailed(t *testing.T) {
	ctrl := gomock.NewController(t)

	meter := api.NewMockMeter(ctrl)
	soc := api.NewMockBattery(ctrl)

	site := &Site{
		log: util.NewLogger("foo"),
		batteryMeters: []config.Device[api.Meter]{config.NewStaticDevice(config.Named{Name: "bat"}, api.Meter(&struct {
			api.Meter
			api.Battery
		}{meter, soc}))},
	}
	site.gridFresh = true

	meter.EXPECT().CurrentPower().Return(0.0, errors.New("timeout")).AnyTimes()
	soc.EXPECT().Soc().Return(50.0, nil).Times(1)
	site.updateBatteryMeters()

	_, ok := site.cycleMessage(cycleTime)
	assert.False(t, ok, "battery power not read")

	ctrl = gomock.NewController(t)
	meter = api.NewMockMeter(ctrl)
	soc = api.NewMockBattery(ctrl)
	site.batteryMeters = []config.Device[api.Meter]{config.NewStaticDevice(config.Named{Name: "bat"}, api.Meter(&struct {
		api.Meter
		api.Battery
	}{meter, soc}))}

	meter.EXPECT().CurrentPower().Return(-500.0, nil).AnyTimes()
	soc.EXPECT().Soc().Return(0.0, errors.New("timeout")).Times(1)
	site.updateBatteryMeters()

	c, ok := site.cycleMessage(cycleTime)
	require.True(t, ok)
	assert.Equal(t, -500.0, c.BatteryPower)
	assert.Nil(t, c.BatterySoc, "soc not read")
}

func TestCycleWithoutBattery(t *testing.T) {
	ch := make(chan util.Param, 1)
	site := &Site{log: util.NewLogger("foo"), valueChan: ch}
	site.gridFresh, site.gridPower = true, 300

	site.publishCycle(cycleTime)
	c := (<-ch).Val.(cycleState)

	b, err := c.MarshalBytes()
	require.NoError(t, err)
	assert.Equal(t, `{"cycle":1,"time":"2026-12-01T10:00:00Z","gridPower":300,"batteryPower":0,"batteryGridCharge":false,"batteryGridDischarge":false}`, string(b))
}

// TestCycleSocMissing guards that a battery without soc leaves the summed soc out, it would count as 0
func TestCycleSocMissing(t *testing.T) {
	site, ch := cycleSite(t)
	site.batteryMeters = append(site.batteryMeters, config.NewStaticDevice(config.Named{Name: "b"}, api.Meter(nil)))
	site.battery.Devices = append(site.battery.Devices, types.Measurement{})

	site.publishCycle(cycleTime)
	c := (<-ch).Val.(cycleState)
	assert.Nil(t, c.BatterySoc)
}

// TestCycleNotAvailable guards that grid or battery power reported as not available, as a NaN marker is, suppresses
// the message and a soc not available leaves it out
func TestCycleNotAvailable(t *testing.T) {
	ctrl := gomock.NewController(t)

	grid := api.NewMockMeter(ctrl)
	site := &Site{log: util.NewLogger("foo"), gridMeter: config.NewStaticDevice(config.Named{Name: "grid"}, api.Meter(grid))}

	grid.EXPECT().CurrentPower().Return(0.0, api.ErrNotAvailable).Times(1)
	require.NoError(t, site.updateGridMeter())
	_, ok := site.cycleMessage(cycleTime)
	assert.False(t, ok, "grid not available")

	grid.EXPECT().CurrentPower().Return(100.0, nil).Times(1)
	require.NoError(t, site.updateGridMeter())
	_, ok = site.cycleMessage(cycleTime)
	assert.True(t, ok)

	meter := api.NewMockMeter(ctrl)
	soc := api.NewMockBattery(ctrl)
	site.batteryMeters = []config.Device[api.Meter]{config.NewStaticDevice(config.Named{Name: "bat"}, api.Meter(&struct {
		api.Meter
		api.Battery
	}{meter, soc}))}

	meter.EXPECT().CurrentPower().Return(0.0, api.ErrNotAvailable).Times(1)
	soc.EXPECT().Soc().Return(50.0, nil).Times(1)
	site.updateBatteryMeters()
	_, ok = site.cycleMessage(cycleTime)
	assert.False(t, ok, "battery power not available")

	meter.EXPECT().CurrentPower().Return(-500.0, nil).Times(1)
	soc.EXPECT().Soc().Return(0.0, api.ErrNotAvailable).Times(1)
	site.updateBatteryMeters()
	c, ok := site.cycleMessage(cycleTime)
	require.True(t, ok)
	assert.Nil(t, c.BatterySoc, "soc not available")
}

// TestGridNotAvailableWithPowerControl guards that with a power controlled battery a grid power marked as not
// available fails like a read error, the balance keeps no old value, and is ignored as before without one
func TestGridNotAvailableWithPowerControl(t *testing.T) {
	ctrl := gomock.NewController(t)

	grid := api.NewMockMeter(ctrl)
	site := powerSite(powerBatteryMock(ctrl).meter)
	site.gridMeter = config.NewStaticDevice(config.Named{Name: "grid"}, api.Meter(grid))

	grid.EXPECT().CurrentPower().Return(0.0, api.ErrNotAvailable).Times(1)
	assert.Error(t, site.updateGridMeter())
	assert.False(t, site.gridFresh)

	without := &Site{log: util.NewLogger("foo"), gridMeter: site.gridMeter}
	grid.EXPECT().CurrentPower().Return(0.0, api.ErrNotAvailable).Times(1)
	assert.NoError(t, without.updateGridMeter())
}
