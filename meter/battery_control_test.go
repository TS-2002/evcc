package meter

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/benbjohnson/clock"
	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/plugin"
	"github.com/evcc-io/evcc/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type batteryWrite struct {
	mode  api.BatteryMode
	power *float64
}

func testBatteryControl(timeout time.Duration) (*batteryControl, *clock.Mock, *[]batteryWrite, *error) {
	var (
		writes []batteryWrite
		fail   error
	)

	b := newBatteryControl(func(mode api.BatteryMode) error {
		writes = append(writes, batteryWrite{mode: mode})
		return fail
	}, func(power float64) error {
		writes = append(writes, batteryWrite{power: &power})
		return fail
	}, timeout)

	clk := clock.NewMock()
	b.clock = clk

	return b, clk, &writes, &fail
}

func take(writes *[]batteryWrite) []batteryWrite {
	res := *writes
	*writes = nil
	return res
}

func powerWrite(p float64) batteryWrite {
	return batteryWrite{power: &p}
}

func TestBatteryControlPower(t *testing.T) {
	b, clk, writes, _ := testBatteryControl(time.Minute)

	require.NoError(t, b.SetBatteryPower(1000))
	assert.Equal(t, []batteryWrite{powerWrite(1000)}, take(writes))

	// unchanged: not written
	require.NoError(t, b.SetBatteryPower(1000))
	assert.Empty(t, take(writes))

	// changed: written
	require.NoError(t, b.SetBatteryPower(-500))
	assert.Equal(t, []batteryWrite{powerWrite(-500)}, take(writes))

	// refresh only after a quarter of the device timeout
	clk.Add(14 * time.Second)
	require.NoError(t, b.RefreshBattery())
	assert.Empty(t, take(writes))

	clk.Add(time.Second)
	require.NoError(t, b.RefreshBattery())
	assert.Equal(t, []batteryWrite{powerWrite(-500)}, take(writes))

	// a mode ends the setpoint, the next setpoint is written again
	require.NoError(t, b.SetBatteryMode(api.BatteryNormal))
	require.NoError(t, b.SetBatteryPower(-500))
	assert.Equal(t, []batteryWrite{{mode: api.BatteryNormal}, powerWrite(-500)}, take(writes))
}

func TestBatteryControlModeRefresh(t *testing.T) {
	b, clk, writes, _ := testBatteryControl(time.Minute)

	require.NoError(t, b.SetBatteryMode(api.BatteryCharge))
	take(writes)

	clk.Add(20 * time.Second)
	require.NoError(t, b.RefreshBattery())
	assert.Equal(t, []batteryWrite{{mode: api.BatteryCharge}}, take(writes))

	// normal is the device's own control, nothing to refresh
	require.NoError(t, b.SetBatteryMode(api.BatteryNormal))
	take(writes)

	clk.Add(time.Minute)
	require.NoError(t, b.RefreshBattery())
	assert.Empty(t, take(writes))
}

func TestBatteryControlFailedWrite(t *testing.T) {
	b, clk, writes, fail := testBatteryControl(time.Minute)

	*fail = errors.New("fail")
	require.Error(t, b.SetBatteryPower(1000))
	take(writes)

	// unknown device state: the same setpoint is written again
	*fail = nil
	require.NoError(t, b.SetBatteryPower(1000))
	assert.Equal(t, []batteryWrite{powerWrite(1000)}, take(writes))

	// a failed refresh keeps the setpoint and is retried in the next cycle
	clk.Add(20 * time.Second)
	*fail = errors.New("fail")
	require.Error(t, b.RefreshBattery())
	*fail = nil
	require.NoError(t, b.RefreshBattery())
	assert.Equal(t, []batteryWrite{powerWrite(1000), powerWrite(1000)}, take(writes))
}

func TestBatteryPowerConfig(t *testing.T) {
	ctx := context.TODO()

	js := func(script string) map[string]any {
		return map[string]any{"source": "js", "vm": "battery-power", "script": script}
	}

	base := func() map[string]any {
		return map[string]any{
			"power":             map[string]any{"source": "const", "value": 0},
			"soc":               map[string]any{"source": "const", "value": 50},
			"maxchargepower":    5000,
			"maxdischargepower": 4000,
			"batterymode":       js(`log = (typeof log === "undefined" ? "" : log) + "M" + batteryMode + ";"`),
			"batterymodes":      []string{"normal", "holddischarge", "charge"},
			"batterypower":      js(`log = (typeof log === "undefined" ? "" : log) + "P" + batteryPower + ";"`),
			"batterygridcharge": js(`log = (typeof log === "undefined" ? "" : log) + "G" + batteryGridCharge + ";"`),
			"batterytimeout":    "1m",
		}
	}

	m, err := NewConfigurableFromConfig(ctx, base())
	require.NoError(t, err)

	bpc, ok := api.Cap[api.BatteryPowerController](m)
	require.True(t, ok)

	r, ok := api.Cap[api.BatteryRefresher](m)
	require.True(t, ok)
	assert.Equal(t, time.Minute, r.BatteryTimeout())

	bc, ok := api.Cap[api.BatteryController](m)
	require.True(t, ok)

	gc, ok := api.Cap[api.BatteryGridChargeController](m)
	require.True(t, ok)

	require.NoError(t, gc.SetBatteryGridCharge(true))
	require.NoError(t, bpc.SetBatteryPower(1500))
	require.NoError(t, bpc.SetBatteryPower(1500))
	require.NoError(t, bc.SetBatteryMode(api.BatteryNormal))
	require.NoError(t, gc.SetBatteryGridCharge(false))

	var cc plugin.Config
	require.NoError(t, util.DecodeOther(js("log"), &cc))
	logG, err := cc.StringGetter(ctx)
	require.NoError(t, err)

	log, err := logG()
	require.NoError(t, err)
	assert.Equal(t, "Gtrue;P1500;M1;Gfalse;", log)

	// optional
	c := base()
	delete(c, "batterygridcharge")
	m, err = NewConfigurableFromConfig(ctx, c)
	require.NoError(t, err)
	assert.False(t, api.HasCap[api.BatteryGridChargeController](m))

	for _, tc := range []struct {
		name   string
		modify func(map[string]any)
	}{
		{"no timeout", func(c map[string]any) { delete(c, "batterytimeout") }},
		{"no power limits", func(c map[string]any) { delete(c, "maxchargepower") }},
		{"no mode", func(c map[string]any) { delete(c, "batterymode"); delete(c, "batterymodes") }},
		{"grid charge without power", func(c map[string]any) { delete(c, "batterypower") }},
	} {
		c := base()
		tc.modify(c)
		_, err := NewConfigurableFromConfig(ctx, c)
		assert.Error(t, err, tc.name)
	}
}
