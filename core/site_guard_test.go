package core

import (
	"testing"
	"time"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/core/circuit"
	"github.com/evcc-io/evcc/core/guard"
	"github.com/evcc-io/evcc/core/types"
	"github.com/evcc-io/evcc/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func guardedSite(t *testing.T, ctrl *gomock.Controller, on bool) (*Site, powerBattery) {
	t.Helper()

	b := powerBatteryMock(ctrl)
	site := powerSite(b.meter)
	site.battery.Devices = []types.Measurement{limits(5000, 4000)}
	site.batteryPowerReleased = true

	c, err := circuit.New(util.NewLogger("foo"), "main", 0, 10000, api.NewMockMeter(ctrl), time.Minute)
	require.NoError(t, err)
	if on {
		cfg := circuit.DefaultGuardConfig()
		c.SetGuard(&cfg)
	}
	site.circuit = c

	site.configureGuards()

	return site, b
}

func TestSiteGuardWritesThroughWriter(t *testing.T) {
	ctrl := gomock.NewController(t)
	site, b := guardedSite(t, ctrl, true)

	require.NotNil(t, site.guard)
	w := site.batteryWriters["a"]
	require.NotNil(t, w)

	// the guard lowered charging: the cycle does not raise it during the hold
	w.SetIntervention(guard.Intervention{Direction: guard.Import, Power: new(-2000.0), Until: time.Now().Add(time.Minute)})
	assert.False(t, site.updateGuardInterventions())

	require.NoError(t, site.SetBatteryPowerExternal(new(-5000.0)))
	b.power.EXPECT().SetBatteryPower(-2000.0).Times(1)
	assert.True(t, site.updateBatteryPower())

	// the hold ended: reported once
	w.SetIntervention(guard.Intervention{Direction: guard.Import, Power: new(-2000.0), Until: time.Now().Add(-time.Second)})
	assert.True(t, site.updateGuardInterventions())
	assert.False(t, site.updateGuardInterventions())

	b.power.EXPECT().SetBatteryPower(-5000.0).Times(1)
	assert.True(t, site.updateBatteryPower())
}

func TestSiteGuardOff(t *testing.T) {
	ctrl := gomock.NewController(t)
	site, _ := guardedSite(t, ctrl, false)

	assert.Nil(t, site.guard)
	assert.Empty(t, site.batteryWriters)
}
