package meter

import (
	"context"
	"testing"
	"time"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/plugin"
	"github.com/evcc-io/evcc/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// handBackMeter builds a battery meter whose writes are logged as p<power>; m<mode>; l<limitSoc>;
func handBackMeter(t *testing.T, name string, extra map[string]any) (api.Meter, func() string) {
	t.Helper()
	ctx := context.TODO()

	vm := vmName(name)
	js := func(script string) map[string]any {
		return map[string]any{"source": "js", "vm": vm, "script": script}
	}
	logged := func(prefix, v string) map[string]any {
		return js(`log = (typeof log === "undefined" ? "" : log) + "` + prefix + `" + ` + v + ` + ";"`)
	}

	cfg := map[string]any{
		"power":             map[string]any{"source": "const", "value": 0},
		"soc":               map[string]any{"source": "const", "value": 42},
		"maxchargepower":    5000,
		"maxdischargepower": 3000,
		"batterypower":      logged("p", "batteryPower"),
	}
	for k, v := range extra {
		switch v {
		case "mode":
			cfg[k] = logged("m", "batteryMode")
		case "limit":
			cfg[k] = logged("l", "limitSoc")
		default:
			cfg[k] = v
		}
	}

	m, err := NewConfigurableFromConfig(ctx, cfg)
	require.NoError(t, err)

	var cc plugin.Config
	require.NoError(t, util.DecodeOther(js(`typeof log === "undefined" ? "" : log`), &cc))
	logG, err := cc.StringGetter(ctx)
	require.NoError(t, err)

	return m, func() string {
		t.Helper()
		log, err := logG()
		require.NoError(t, err)
		return log
	}
}

// handBack hands the battery back as the site does at start
func handBack(t *testing.T, m api.Meter) error {
	t.Helper()
	hb, ok := api.Cap[api.BatteryHandBacker](m)
	require.True(t, ok)
	return hb.HandBack()
}

// TestBatteryHandBackWithMode guards N18: a battery with a setpoint and a mode register is handed back with 0 W first,
// then normal, also at start before the first cycle. Building the meter writes nothing.
func TestBatteryHandBackWithMode(t *testing.T) {
	m, log := handBackMeter(t, "handback-mode", map[string]any{
		"batterymode":  "mode",
		"batterymodes": []string{"normal", "charge"},
	})

	assert.Empty(t, log(), "building writes nothing")
	require.NoError(t, handBack(t, m))
	assert.Equal(t, "p0;m1;", log(), "handed back at start")

	bpc, ok := api.Cap[api.BatteryPowerController](m)
	require.True(t, ok)
	bc, ok := api.Cap[api.BatteryController](m)
	require.True(t, ok)

	require.NoError(t, bpc.SetBatteryPower(-2000))
	require.NoError(t, bc.SetBatteryMode(api.BatteryNormal))

	assert.Equal(t, "p0;m1;p-2000;p0;m1;", log())
}

// TestBatteryHandBackPowerFails guards that a failing 0 W does not keep normal from being written, and reports it so
// the hand back is retried
func TestBatteryHandBackPowerFails(t *testing.T) {
	m, log := handBackMeter(t, "handback-fail", map[string]any{
		"batterypower":        map[string]any{"source": "js", "vm": vmName("handback-fail"), "script": `throw "unreachable"`},
		"batterymode":         "mode",
		"batterymodes":        []string{"normal", "charge"},
		"batterypowertimeout": "1h",
	})

	bc, ok := api.Cap[api.BatteryController](m)
	require.True(t, ok)

	require.Error(t, bc.SetBatteryMode(api.BatteryNormal), "the failed 0 W is reported")
	assert.Equal(t, "m1;", log(), "normal written despite 0 W failing")

	require.Error(t, handBack(t, m), "the start hand back reports it too, the meter retries")
	assert.Equal(t, "m1;m1;", log())
}

// TestBatteryHandBackWithoutMode guards N18: a battery with a setpoint but no mode register has no normal of its
// own, every mode it offers is a 0 W setpoint, written at start too
func TestBatteryHandBackWithoutMode(t *testing.T) {
	m, log := handBackMeter(t, "handback-nomode", nil)

	assert.Empty(t, log(), "building writes nothing")
	require.NoError(t, handBack(t, m))
	assert.Equal(t, "p0;", log(), "handed back at start")

	bc, ok := api.Cap[api.BatteryController](m)
	require.True(t, ok, "a battery with a setpoint keeps its modes")
	assert.Equal(t, []api.BatteryMode{api.BatteryNormal, api.BatteryHoldDischarge, api.BatteryHoldCharge}, bc.BatteryModes(),
		"no forced charge or discharge without a setpoint")

	bpc, ok := api.Cap[api.BatteryPowerController](m)
	require.True(t, ok)

	require.NoError(t, bpc.SetBatteryPower(-2000))
	require.NoError(t, bc.SetBatteryMode(api.BatteryNormal))
	require.NoError(t, bc.SetBatteryMode(api.BatteryHoldDischarge))

	assert.Equal(t, "p0;p-2000;p0;p0;", log())
}

// TestBatteryHandBackWithoutModeLimitSoc guards that the soc limit comes on top of the 0 W setpoint
func TestBatteryHandBackWithoutModeLimitSoc(t *testing.T) {
	m, log := handBackMeter(t, "handback-limit", map[string]any{
		"minsoc":   10,
		"maxsoc":   80,
		"limitsoc": "limit",
	})

	require.NoError(t, handBack(t, m))
	assert.Equal(t, "p0;l10;", log(), "handed back at start")

	bc, ok := api.Cap[api.BatteryController](m)
	require.True(t, ok)

	require.NoError(t, bc.SetBatteryMode(api.BatteryHoldDischarge))
	assert.Equal(t, "p0;l10;p0;l42;", log())
}

// TestBatteryLeaseHandBack guards the start hand back: a failure is retried each check until it succeeds
func TestBatteryLeaseHandBack(t *testing.T) {
	r, rec, _, step := newTestRefresher(t, 0, 30*time.Second)
	rec.normErr = []error{assert.AnError}

	require.Error(t, r.HandBack())
	_, normals := rec.counts()
	assert.Zero(t, normals, "first try failed")

	step()
	_, normals = rec.counts()
	assert.Equal(t, 1, normals, "retried")

	r.mu.Lock()
	assert.Nil(t, r.cancel, "no more checks after success")
	r.mu.Unlock()

	require.NoError(t, r.Set(-2000), "no expiry reported, nothing was held")
}
