package core

import (
	"testing"
	"time"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/core/circuit"
	"github.com/evcc-io/evcc/core/guard"
	"github.com/evcc-io/evcc/core/loadpoint"
	"github.com/evcc-io/evcc/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// guardedLoadpoint is a meterless loadpoint whose charger is written through a guard writer
func guardedLoadpoint(t *testing.T, chg api.Charger, offered float64) (*Loadpoint, *guard.ChargerWriter) {
	t.Helper()

	c, err := circuit.New(util.NewLogger("circuit"), "main", 32, 0, nil, 0)
	require.NoError(t, err)

	w := guard.NewChargerWriter(chg)
	lp := meterlessLoadpoint(w, c, api.StatusC, offered)
	lp.guardWriter = w
	siteCycle(t, c, lp)

	return lp, w
}

// TestLoadpointGuardCeiling guards S2.4 for loadpoints: the loadpoint takes over the guard's lower current and does
// not raise it during the hold, lower currents pass
func TestLoadpointGuardCeiling(t *testing.T) {
	ctrl := gomock.NewController(t)

	chg := api.NewMockCharger(ctrl)
	lp, w := guardedLoadpoint(t, chg, 16)

	w.SetIntervention(guard.ChargerIntervention{Current: 10, Until: time.Now().Add(time.Minute)})

	// taken over, the ceiling holds: nothing to write
	require.NoError(t, lp.setLimit(16))
	assert.Equal(t, 10.0, lp.offeredCurrent)
	assert.True(t, lp.enabled)

	chg.EXPECT().MaxCurrent(int64(8)).Return(nil)
	require.NoError(t, lp.setLimit(8))
	assert.Equal(t, 8.0, lp.offeredCurrent)
}

// TestLoadpointGuardOff guards that a loadpoint the guard switched off is taken over as off, stays off for the hold
// and switches on again afterwards
func TestLoadpointGuardOff(t *testing.T) {
	ctrl := gomock.NewController(t)

	chg := api.NewMockCharger(ctrl)
	lp, w := guardedLoadpoint(t, chg, 16)

	w.SetIntervention(guard.ChargerIntervention{Until: time.Now().Add(time.Minute)})

	require.NoError(t, lp.setLimit(16))
	assert.False(t, lp.enabled, "taken over as off")
	assert.Zero(t, lp.offeredCurrent)

	// the hold ended: on again
	w.SetIntervention(guard.ChargerIntervention{Until: time.Now().Add(-time.Second)})
	chg.EXPECT().MaxCurrent(int64(16)).Return(nil)
	chg.EXPECT().Enable(true).Return(nil)

	require.NoError(t, lp.setLimit(16))
	assert.True(t, lp.enabled)
	assert.Equal(t, 16.0, lp.offeredCurrent)
}

// TestLoadpointGuardPhases guards M1: during the hold the loadpoint does not switch to more phases
func TestLoadpointGuardPhases(t *testing.T) {
	ctrl := gomock.NewController(t)

	mc := api.NewMockCharger(ctrl)
	ps := api.NewMockPhaseSwitcher(ctrl)
	var chg api.Charger = &struct {
		*api.MockCharger
		*api.MockPhaseSwitcher
	}{mc, ps}

	lp, w := guardedLoadpoint(t, chg, 10)
	w.SetLimits(6, 1)
	w.SetIntervention(guard.ChargerIntervention{Current: 10, Until: time.Now().Add(time.Minute)})

	// drops to min current before scaling up, then the switch is held: nothing reaches the charger
	mc.EXPECT().MaxCurrent(int64(6)).Return(nil)
	require.NoError(t, lp.scalePhases(3))
	assert.Equal(t, 1, lp.GetPhases())
}

// controllerCharger is a charger that wants access to its loadpoint
type controllerCharger struct {
	api.Charger
	lp loadpoint.API
}

func (c *controllerCharger) LoadpointControl(lp loadpoint.API) { c.lp = lp }

// TestLoadpointGuardController guards that a charger behind the guard writer still finds its loadpoint
func TestLoadpointGuardController(t *testing.T) {
	ctrl := gomock.NewController(t)

	cc := &controllerCharger{Charger: api.NewMockCharger(ctrl)}
	w := guard.NewChargerWriter(cc)

	ctl, ok := api.Cap[loadpoint.Controller](w)
	require.True(t, ok)
	ctl.LoadpointControl(nil)
}
