package meter

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/plugin"
	"github.com/evcc-io/evcc/util"
	"github.com/stretchr/testify/require"
)

// TestBatteryLimitSocWithBatteryMode covers limitsoc and batterymode configured together:
// the reserve soc is written first, then the mode
func TestBatteryLimitSocWithBatteryMode(t *testing.T) {
	ctx := context.TODO()

	js := func(script string) map[string]any {
		return map[string]any{"source": "js", "vm": "compose", "script": script}
	}

	m, err := NewConfigurableFromConfig(ctx, map[string]any{
		"power":        map[string]any{"source": "const", "value": 0},
		"soc":          map[string]any{"source": "const", "value": 42},
		"minsoc":       10,
		"maxsoc":       80,
		"limitsoc":     js(`log = (typeof log === "undefined" ? "" : log) + "L" + limitSoc + ";"`),
		"batterymode":  js(`log = (typeof log === "undefined" ? "" : log) + "M" + batteryMode + ";"`),
		"batterymodes": []string{"normal", "holddischarge", "charge", "holdcharge"},
	})
	require.NoError(t, err)

	ctrl, ok := api.Cap[api.BatteryController](m)
	require.True(t, ok)
	require.Equal(t, []api.BatteryMode{api.BatteryNormal, api.BatteryHoldDischarge, api.BatteryCharge, api.BatteryHoldCharge}, ctrl.BatteryModes())

	for _, mode := range ctrl.BatteryModes() {
		require.NoError(t, ctrl.SetBatteryMode(mode))
	}

	var cc plugin.Config
	require.NoError(t, util.DecodeOther(js("log"), &cc))
	logG, err := cc.StringGetter(ctx)
	require.NoError(t, err)

	log, err := logG()
	require.NoError(t, err)

	// holdcharge is not expressible via limit soc, only the mode is written
	require.Equal(t, "L10;M1;L42;M2;L80;M3;M4;", log)
}

// TestBatteryPower covers the batterypower setter: it receives the signed setpoint and requires batterymode
func TestBatteryPower(t *testing.T) {
	ctx := context.TODO()

	js := func(script string) map[string]any {
		return map[string]any{"source": "js", "vm": "power", "script": script}
	}

	base := func() map[string]any {
		return map[string]any{
			"power":             map[string]any{"source": "const", "value": 0},
			"soc":               map[string]any{"source": "const", "value": 42},
			"batterymode":       js(`batteryMode`),
			"batterymodes":      []string{"normal", "charge"},
			"maxchargepower":    5000,
			"maxdischargepower": 3000,
		}
	}

	t.Run("setpoint", func(t *testing.T) {
		cfg := base()
		cfg["batterypower"] = js(`log = (typeof log === "undefined" ? "" : log) + batteryPower + ";"`)

		m, err := NewConfigurableFromConfig(ctx, cfg)
		require.NoError(t, err)

		ctrl, ok := api.Cap[api.BatteryPowerController](m)
		require.True(t, ok)

		for _, p := range []float64{-2000, 0, 1500} {
			require.NoError(t, ctrl.SetBatteryPower(p))
		}

		var cc plugin.Config
		require.NoError(t, util.DecodeOther(js("log"), &cc))
		logG, err := cc.StringGetter(ctx)
		require.NoError(t, err)

		log, err := logG()
		require.NoError(t, err)
		require.Equal(t, "-2000;0;1500;", log)
	})

	t.Run("requires batterymode", func(t *testing.T) {
		cfg := base()
		delete(cfg, "batterymode")
		delete(cfg, "batterymodes")
		cfg["batterypower"] = js(`batteryPower`)

		_, err := NewConfigurableFromConfig(ctx, cfg)
		require.ErrorContains(t, err, "requires batterymode")
	})

	t.Run("requires power limits", func(t *testing.T) {
		cfg := base()
		delete(cfg, "maxchargepower")
		delete(cfg, "maxdischargepower")
		cfg["batterypower"] = js(`batteryPower`)

		_, err := NewConfigurableFromConfig(ctx, cfg)
		require.ErrorContains(t, err, "requires maxchargepower")
	})

	t.Run("optional", func(t *testing.T) {
		m, err := NewConfigurableFromConfig(ctx, base())
		require.NoError(t, err)

		_, ok := api.Cap[api.BatteryPowerController](m)
		require.False(t, ok)
	})

	t.Run("refresh requires batterypower", func(t *testing.T) {
		cfg := base()
		cfg["batterypowerrefresh"] = "1m"

		_, err := NewConfigurableFromConfig(ctx, cfg)
		require.ErrorContains(t, err, "requires batterypower")
	})

	t.Run("refresh ends with a mode", func(t *testing.T) {
		js := func(script string) map[string]any {
			return map[string]any{"source": "js", "vm": "refresh", "script": script}
		}

		cfg := base()
		cfg["batterymode"] = js(`batteryMode`)
		cfg["batterypower"] = js(`n = (typeof n === "undefined" ? 0 : n) + 1`)
		cfg["batterypowerrefresh"] = "10ms"

		m, err := NewConfigurableFromConfig(ctx, cfg)
		require.NoError(t, err)

		var cc plugin.Config
		require.NoError(t, util.DecodeOther(js("typeof n === 'undefined' ? 0 : n"), &cc))
		countG, err := cc.IntGetter(ctx)
		require.NoError(t, err)

		count := func() int64 {
			n, err := countG()
			require.NoError(t, err)
			return n
		}

		bpc, ok := api.Cap[api.BatteryPowerController](m)
		require.True(t, ok)
		require.NoError(t, bpc.SetBatteryPower(-1000))
		require.Eventually(t, func() bool { return count() >= 3 }, time.Second, time.Millisecond)

		bc, ok := api.Cap[api.BatteryController](m)
		require.True(t, ok)
		require.NoError(t, bc.SetBatteryMode(api.BatteryNormal))
		n := count()
		time.Sleep(50 * time.Millisecond)
		require.Equal(t, n, count())
	})

	t.Run("circuit and phases", func(t *testing.T) {
		cfg := base()
		cfg["circuit"] = "sub"
		cfg["phases"] = 1

		_, err := NewConfigurableFromConfig(ctx, cfg)
		require.NoError(t, err)

		delete(cfg, "soc")
		_, err = NewConfigurableFromConfig(ctx, cfg)
		require.ErrorContains(t, err, "require soc")
	})
}

// TestBatteryPowerRefresh guards that the meter rewrites the setpoint until a battery mode is set (S3): the core
// writes on change only, the template declares how often the device needs it
func TestBatteryPowerRefresh(t *testing.T) {
	var (
		mu     sync.Mutex
		writes []float64
	)

	r := newBatteryPowerRefresher(context.Background(), func(p float64) error {
		mu.Lock()
		defer mu.Unlock()
		writes = append(writes, p)
		return nil
	}, 10*time.Millisecond)

	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(writes)
	}

	require.NoError(t, r.SetBatteryPower(-2000))
	require.Eventually(t, func() bool { return count() >= 3 }, time.Second, time.Millisecond)

	// a new setpoint replaces the refreshed one
	require.NoError(t, r.SetBatteryPower(1000))
	n := count()
	require.Eventually(t, func() bool { return count() >= n+2 }, time.Second, time.Millisecond)

	mu.Lock()
	require.Equal(t, 1000.0, writes[len(writes)-1])
	mu.Unlock()

	// a mode ends the refresh
	r.Stop()
	n = count()
	time.Sleep(50 * time.Millisecond)
	require.Equal(t, n, count())
}
