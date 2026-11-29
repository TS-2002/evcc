package meter

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/benbjohnson/clock"
	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/plugin"
	"github.com/evcc-io/evcc/util"
	"github.com/stretchr/testify/require"
)

// TestBatteryLimitSocWithBatteryMode covers limitsoc and batterymode configured together:
// the reserve soc is written first, then the mode
func TestBatteryLimitSocWithBatteryMode(t *testing.T) {
	ctx := context.TODO()

	vm := vmName("compose")
	js := func(script string) map[string]any {
		return map[string]any{"source": "js", "vm": vm, "script": script}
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

	vm := vmName("power")
	js := func(script string) map[string]any {
		return map[string]any{"source": "js", "vm": vm, "script": script}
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

	t.Run("timeout above the device fallback", func(t *testing.T) {
		cfg := base()
		cfg["batterypower"] = js(`batteryPower`)
		cfg["batterypowerrefresh"] = "30s"
		cfg["batterypowerfallback"] = "1m"
		cfg["batterypowertimeout"] = "2m"

		_, err := NewConfigurableFromConfig(ctx, cfg)
		require.ErrorContains(t, err, "must not exceed the device fallback")
	})

	t.Run("timeout requires batterypower", func(t *testing.T) {
		cfg := base()
		cfg["batterypowertimeout"] = "30s"

		_, err := NewConfigurableFromConfig(ctx, cfg)
		require.ErrorContains(t, err, "requires batterypower")
	})

	t.Run("refresh ends with a mode", func(t *testing.T) {
		vm := vmName("refresh")
		js := func(script string) map[string]any {
			return map[string]any{"source": "js", "vm": vm, "script": script}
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

// vmSeq names a fresh JS VM per test run, -count>1 must not see the state of an earlier run
var vmSeq atomic.Int64

func vmName(name string) string {
	return fmt.Sprintf("%s-%d", name, vmSeq.Add(1))
}

// powerRecorder records what the refresher writes to the device
type powerRecorder struct {
	mu      sync.Mutex
	writes  []float64
	normals int
	setErr  error
	normErr []error // returned by the next normal writes, then nil
}

func (p *powerRecorder) set(power float64) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.setErr != nil {
		return p.setErr
	}
	p.writes = append(p.writes, power)
	return nil
}

func (p *powerRecorder) normal() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.normErr) > 0 {
		err := p.normErr[0]
		p.normErr = p.normErr[1:]
		return err
	}
	p.normals++
	return nil
}

func (p *powerRecorder) counts() (int, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.writes), p.normals
}

// newTestRefresher returns a refresher on a fake clock and a step that advances it by one check and waits for it
func newTestRefresher(t *testing.T, refresh, timeout time.Duration) (*batteryPowerRefresher, *powerRecorder, *clock.Mock, func()) {
	t.Helper()

	rec := new(powerRecorder)
	r := newBatteryPowerRefresher(t.Context(), rec.set, rec.normal, refresh, timeout)

	clk := clock.NewMock()
	r.clock = clk

	checked := make(chan struct{}, 1)
	r.onCheck = func() { checked <- struct{}{} }

	step := func() {
		t.Helper()
		clk.Add(r.checkInterval())
		select {
		case <-checked:
		case <-time.After(time.Second):
			t.Fatal("no check")
		}
	}

	return r, rec, clk, step
}

// TestBatteryPowerTimeout guards the timeout: three control cycles by default, never longer than the device's own
// fallback, never shorter than two cycles
func TestBatteryPowerTimeout(t *testing.T) {
	for _, tc := range []struct {
		name                                  string
		configured, refresh, fallback, period time.Duration
		expect                                time.Duration
		err                                   string
	}{
		{"three cycles", 0, 0, 0, 10 * time.Second, 30 * time.Second, ""},
		{"cut to the device fallback", 0, 30 * time.Second, time.Minute, 30 * time.Second, time.Minute, ""},
		{"configured", 45 * time.Second, 30 * time.Second, time.Minute, 10 * time.Second, 45 * time.Second, ""},
		{"configured above the fallback", 2 * time.Minute, 30 * time.Second, time.Minute, 10 * time.Second, 0, "must not exceed the device fallback"},
		{"refresh not inside the fallback", 0, time.Minute, time.Minute, 10 * time.Second, 0, "must be shorter than the device fallback"},
		{"fallback below two cycles", 0, 30 * time.Second, time.Minute, time.Minute, 0, "at least two control cycles"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := batteryPowerTimeout(tc.configured, tc.refresh, tc.fallback, tc.period)
			if tc.err != "" {
				require.ErrorContains(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.expect, res)
		})
	}
}

// TestBatteryPowerConfirm guards C1 (Timo 29.11.): the setpoint holds only while the control cycle confirms it.
// Timeout 30s (3 cycles of 10s), refresh 20s, checks every 7.5s.
func TestBatteryPowerConfirm(t *testing.T) {
	const (
		refresh = 20 * time.Second
		timeout = 30 * time.Second
	)

	t.Run("restart: nothing written without a cycle", func(t *testing.T) {
		r, rec, clk, _ := newTestRefresher(t, refresh, timeout)

		clk.Add(10 * time.Minute)
		time.Sleep(10 * time.Millisecond)

		writes, normals := rec.counts()
		require.Zero(t, writes)
		require.Zero(t, normals)
		require.Nil(t, r.cancel)
	})

	t.Run("confirmation in time: no hand back", func(t *testing.T) {
		r, rec, _, step := newTestRefresher(t, refresh, timeout)

		require.NoError(t, r.SetBatteryPower(-2000))

		// confirmed every 15s for a minute, rewritten every 15s (early rather than late)
		for i := range 8 {
			step()
			if i%2 == 1 {
				require.NoError(t, r.SetBatteryPower(-2000))
			}
		}

		writes, normals := rec.counts()
		require.Equal(t, 1+4, writes)
		require.Zero(t, normals)
	})

	t.Run("cycle hangs: normal after three cycles", func(t *testing.T) {
		r, rec, _, step := newTestRefresher(t, refresh, timeout)

		require.NoError(t, r.SetBatteryPower(-2000))

		// up to 30s the setpoint holds, refreshed at 15 and 30s
		for range 4 {
			step()
		}
		writes, normals := rec.counts()
		require.Equal(t, 3, writes)
		require.Zero(t, normals)

		// at 37.5s, one check after the timeout: normal written at once, no refresh
		step()
		writes, normals = rec.counts()
		require.Equal(t, 3, writes)
		require.Equal(t, 1, normals)

		// nothing runs any more
		r.mu.Lock()
		require.Nil(t, r.cancel)
		require.False(t, r.active)
		r.mu.Unlock()

		// the cycle recovers: told once, then the setpoint is written anew
		require.ErrorIs(t, r.SetBatteryPower(-2000), api.ErrBatteryPowerExpired)
		writes, _ = rec.counts()
		require.Equal(t, 3, writes)

		require.NoError(t, r.SetBatteryPower(-2000))
		writes, _ = rec.counts()
		require.Equal(t, 4, writes)
	})

	t.Run("normal fails: retried next check", func(t *testing.T) {
		r, rec, _, step := newTestRefresher(t, refresh, timeout)
		rec.normErr = []error{errors.New("timeout"), errors.New("timeout")}

		require.NoError(t, r.SetBatteryPower(-2000))
		for range 7 { // expires at 37.5s, fails twice, succeeds at 52.5s
			step()
		}
		writes, normals := rec.counts()
		require.Equal(t, 3, writes) // no refresh after expiry
		require.Equal(t, 1, normals)

		r.mu.Lock()
		require.Nil(t, r.cancel)
		r.mu.Unlock()
	})

	t.Run("failed refresh: no extension, normal at once", func(t *testing.T) {
		r, rec, _, step := newTestRefresher(t, refresh, timeout)

		require.NoError(t, r.SetBatteryPower(-2000))
		rec.mu.Lock()
		rec.setErr = errors.New("timeout")
		rec.mu.Unlock()

		// confirmed every check, the refresh at 15s fails
		step()
		require.NoError(t, r.SetBatteryPower(-2000))
		step()

		_, normals := rec.counts()
		require.Equal(t, 1, normals)
		require.ErrorIs(t, r.SetBatteryPower(-2000), api.ErrBatteryPowerExpired)
	})

	t.Run("failed setpoint write: normal next check", func(t *testing.T) {
		r, rec, _, step := newTestRefresher(t, refresh, timeout)
		rec.setErr = errors.New("timeout")

		err := r.SetBatteryPower(-2000)
		require.Error(t, err)
		require.NotErrorIs(t, err, api.ErrBatteryPowerExpired)

		step()
		_, normals := rec.counts()
		require.Equal(t, 1, normals)
	})

	t.Run("a new setpoint is written, a mode stops", func(t *testing.T) {
		r, rec, clk, _ := newTestRefresher(t, refresh, timeout)

		require.NoError(t, r.SetBatteryPower(-2000))
		require.NoError(t, r.SetBatteryPower(1000))
		writes, _ := rec.counts()
		require.Equal(t, 2, writes)

		r.Stop()
		clk.Add(10 * time.Minute)
		time.Sleep(10 * time.Millisecond)
		writes, normals := rec.counts()
		require.Equal(t, 2, writes)
		require.Zero(t, normals)
	})
}
