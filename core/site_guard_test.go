package core

import (
	"strings"
	"testing"
	"time"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/core/circuit"
	"github.com/evcc-io/evcc/core/guard"
	"github.com/evcc-io/evcc/core/types"
	"github.com/evcc-io/evcc/util"
	"github.com/evcc-io/evcc/util/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// TestGuardBoundInCycle guards S2.4: for the hold the cycle writes no more charging than the guard, a battery the
// guard released stays normal without power control, after the hold the cycle raises again
func TestGuardBoundInCycle(t *testing.T) {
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
	w := guard.NewWriter(bat)
	site.batteryWriters = map[string]*guard.Writer{"bat": w}

	// the cycle charges with the headroom
	gomock.InOrder(
		batCon.EXPECT().SetBatteryMode(api.BatteryNormal),
		batPow.EXPECT().SetBatteryPower(-5000.0),
	)
	site.updateBatteryMode(true, false, api.Rate{}, 0)

	// the guard lowered the charging: the cycle writes no more for the hold
	w.SetIntervention(guard.Intervention{Direction: guard.Import, Power: new(-2000.0), Until: time.Now().Add(time.Minute)})
	batPow.EXPECT().SetBatteryPower(-2000.0).Times(2)
	site.updateBatteryMode(true, false, api.Rate{}, 0)
	site.updateBatteryMode(true, false, api.Rate{}, 0)
	assert.Equal(t, -2000.0, site.batteryPowerWritten["bat"].power)

	// the guard released the battery: no power control, nothing written, the guard wrote normal already
	w.SetIntervention(guard.Intervention{Direction: guard.Release, Until: time.Now().Add(time.Minute)})
	site.updateBatteryMode(true, false, api.Rate{}, 0)
	_, held := site.batteryPowerWritten["bat"]
	assert.False(t, held)
	assert.Equal(t, api.BatteryNormal, site.batteryModeApplied["bat"])

	// the hold ended: power control is entered anew
	w.SetIntervention(guard.Intervention{Direction: guard.Release, Until: time.Now().Add(-time.Second)})
	gomock.InOrder(
		batCon.EXPECT().SetBatteryMode(api.BatteryNormal),
		batPow.EXPECT().SetBatteryPower(-5000.0),
	)
	site.updateBatteryMode(true, false, api.Rate{}, 0)

	ctrl.Finish()
}

// TestGuardModeReleasedInCycle guards S2.4 for a battery with modes: released by the guard it stays normal for the
// hold, the forced charge is not applied again
func TestGuardModeReleasedInCycle(t *testing.T) {
	ctrl := gomock.NewController(t)

	bat, batCon := batteryControlMock(ctrl)

	site := &Site{
		log:           util.NewLogger("foo"),
		batteryMeters: []config.Device[api.Meter]{config.NewStaticDevice(config.Named{Name: "bat"}, bat)},
		batteryMode:   api.BatteryNormal,
	}
	site.battery.Devices = []types.Measurement{batteryMeasurement(50, 0, 80)}
	w := guard.NewWriter(bat)
	site.batteryWriters = map[string]*guard.Writer{"bat": w}

	batCon.EXPECT().SetBatteryMode(api.BatteryCharge)
	site.updateBatteryMode(true, false, api.Rate{}, 0)

	w.SetIntervention(guard.Intervention{Direction: guard.Import, Until: time.Now().Add(time.Minute)})
	for range 3 {
		site.updateBatteryMode(true, false, api.Rate{}, 0)
	}
	assert.Equal(t, api.BatteryNormal, site.batteryModeApplied["bat"])

	// the hold ended: the forced charge is applied anew, once
	w.SetIntervention(guard.Intervention{Direction: guard.Import, Until: time.Now().Add(-time.Second)})
	batCon.EXPECT().SetBatteryMode(api.BatteryCharge)
	for range 3 {
		site.updateBatteryMode(true, false, api.Rate{}, 0)
	}

	ctrl.Finish()
}

// TestGuardOffWarning guards S2.0: a circuit whose guard is off reports its controlled devices once, a circuit
// without them stays quiet
func TestGuardOffWarning(t *testing.T) {
	ctrl := gomock.NewController(t)

	bat, _, _ := powerBattery(ctrl)
	c := meteredCircuit(t, ctrl, 0)

	site := &Site{
		log:           util.NewLogger("foo"),
		batteryMeters: []config.Device[api.Meter]{config.NewStaticDevice(config.Named{Name: "bat"}, bat)},
		circuit:       c,
	}

	msg := site.guardOffWarning(c, site.guardedBatteries(c))
	assert.True(t, strings.HasPrefix(msg, "guard disabled for circuit root (limit 10000W)"), msg)
	assert.Contains(t, msg, "bat (charge 5000W, discharge 3000W)")

	assert.Empty(t, site.guardOffWarning(c, nil), "no controlled devices")
}

// TestGuardedBatteries guards that a guard covers the batteries of its circuit and of its children only
func TestGuardedBatteries(t *testing.T) {
	ctrl := gomock.NewController(t)

	bat, _, _ := powerBattery(ctrl)
	root := meteredCircuit(t, ctrl, 0)

	child, err := circuit.New(util.NewLogger("foo"), "child", 0, 5000, nil, 0)
	require.NoError(t, err)

	site := &Site{
		log:           util.NewLogger("foo"),
		batteryMeters: []config.Device[api.Meter]{config.NewStaticDevice(config.Named{Name: "bat"}, bat)},
		circuit:       root,
	}

	// batteries in the root circuit: the root guards them, a child does not
	assert.Len(t, site.guardedBatteries(root), 1)
	assert.Empty(t, site.guardedBatteries(child))
}

// TestGuardRaceBoundsCycleWrite guards M1: an intervention that lands after the cycle took over the interventions and
// before it writes still bounds the write, inside the writer
func TestGuardRaceBoundsCycleWrite(t *testing.T) {
	ctrl := gomock.NewController(t)

	bat, _, batPow := powerBattery(ctrl)
	w := guard.NewWriter(bat)

	site := &Site{
		log:            util.NewLogger("foo"),
		batteryWriters: map[string]*guard.Writer{"bat": w},
	}

	batPow.EXPECT().SetBatteryPower(-5000.0)
	_, err := site.writeBatteryPower("bat", site.batteryPowerSetter("bat", batPow), -5000, time.Now())
	require.NoError(t, err)

	// the guard intervenes between the takeover and the write
	_, _ = site.guardInterventions()
	w.SetIntervention(guard.Intervention{Direction: guard.Import, Power: new(-2000.0), Until: time.Now().Add(time.Minute)})

	batPow.EXPECT().SetBatteryPower(-2000.0)
	_, err = site.writeBatteryPower("bat", site.batteryPowerSetter("bat", batPow), -6000, time.Now())
	require.NoError(t, err)

	// the next cycle sees the bounded write
	iv, _ := site.guardInterventions()
	require.NotNil(t, iv["bat"])
}
