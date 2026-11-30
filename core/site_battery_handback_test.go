package core

import (
	"testing"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/core/types"
	"github.com/evcc-io/evcc/util"
	"github.com/evcc-io/evcc/util/config"
	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"
)

// TestHandBackBatteriesAtStart guards N18: the site hands every battery with a power setpoint back once before the
// first cycle, a failure is only reported, the meter retries
func TestHandBackBatteriesAtStart(t *testing.T) {
	ctrl := gomock.NewController(t)

	hb := api.NewMockBatteryHandBacker(ctrl)
	var withHandBack api.Meter = &struct {
		api.Meter
		api.BatteryHandBacker
	}{BatteryHandBacker: hb}

	failing := api.NewMockBatteryHandBacker(ctrl)
	var withFailing api.Meter = &struct {
		api.Meter
		api.BatteryHandBacker
	}{BatteryHandBacker: failing}

	without, _ := batteryControlMock(ctrl)

	site := &Site{
		log: util.NewLogger("foo"),
		batteryMeters: []config.Device[api.Meter]{
			config.NewStaticDevice(config.Named{Name: "a"}, withHandBack),
			config.NewStaticDevice(config.Named{Name: "b"}, withFailing),
			config.NewStaticDevice(config.Named{Name: "c"}, without),
		},
	}

	hb.EXPECT().HandBack().Return(nil)
	failing.EXPECT().HandBack().Return(assert.AnError)

	site.handBackBatteries()
}

// TestShutdownHandBack guards that the shutdown hands back a power setpoint held under a normal site mode, and does
// nothing without setpoint and with an unchanged mode
func TestShutdownHandBack(t *testing.T) {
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

	assert.False(t, site.shutdownHandBack(), "no setpoint, mode unchanged")

	// a setpoint under grid charging
	batCon.EXPECT().SetBatteryMode(api.BatteryNormal).AnyTimes()
	batPow.EXPECT().SetBatteryPower(gomock.Any()).AnyTimes()
	site.updateBatteryMode(true, false, api.Rate{}, 0)
	assert.True(t, site.shutdownHandBack())

	// the site mode back to normal, the setpoint still held: handed back
	site.batteryMode = api.BatteryNormal
	assert.True(t, site.shutdownHandBack(), "setpoint under a normal site mode")
}

// TestShutdownHandBackRace guards that the shutdown reads its condition while a cycle runs, without a data race
func TestShutdownHandBackRace(t *testing.T) {
	ctrl := gomock.NewController(t)

	bat, batCon, batPow := powerBattery(ctrl)
	c := powerCircuitFunc(ctrl, func() float64 { return 8000 })

	batCon.EXPECT().SetBatteryMode(gomock.Any()).AnyTimes()
	batPow.EXPECT().SetBatteryPower(gomock.Any()).AnyTimes()

	site := &Site{
		log:           util.NewLogger("foo"),
		batteryMeters: []config.Device[api.Meter]{config.NewStaticDevice(config.Named{Name: "bat"}, bat)},
		batteryMode:   api.BatteryNormal,
		circuit:       c,
		metersValid:   true,
		siteState:     siteState{battery: types.BatteryState{Power: -3000}},
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 50 {
			site.updateBatteryMode(true, false, api.Rate{}, 0)
		}
	}()

	for range 200 {
		_ = site.shutdownHandBack()
	}
	<-done
}
