package meter

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/benbjohnson/clock"
	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/plugin"
	"github.com/evcc-io/evcc/util"
	"github.com/stretchr/testify/require"
)

// modeRecorder records the modes the lease writes to the device
type modeRecorder struct {
	mu    sync.Mutex
	modes []api.BatteryMode
}

func (m *modeRecorder) set(mode api.BatteryMode) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.modes = append(m.modes, mode)
	return nil
}

func (m *modeRecorder) normal() error {
	return m.set(api.BatteryNormal)
}

func (m *modeRecorder) written() []api.BatteryMode {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]api.BatteryMode(nil), m.modes...)
}

// newTestModeLease returns a mode lease on a fake clock and a step that advances it by one check and waits for it
func newTestModeLease(t *testing.T, timeout time.Duration) (*batteryLease[api.BatteryMode], *modeRecorder, func()) {
	t.Helper()

	rec := new(modeRecorder)
	l := newBatteryModeLease(t.Context(), rec.set, rec.normal, timeout)

	clk := clock.NewMock()
	l.clock = clk

	checked := make(chan struct{}, 1)
	l.onCheck = func() { checked <- struct{}{} }

	step := func() {
		t.Helper()
		clk.Add(l.checkInterval())
		select {
		case <-checked:
		case <-time.After(time.Second):
			t.Fatal("no check")
		}
	}

	return l, rec, step
}

// TestBatteryModeLease guards N12: a forced mode, which a device watchdog keeps rewriting, holds only while the
// control cycle confirms it. A hanging cycle hands control back after the timeout of the power setpoint.
func TestBatteryModeLease(t *testing.T) {
	const timeout = 30 * time.Second

	t.Run("not confirmed: normal after the timeout, reported once", func(t *testing.T) {
		l, rec, step := newTestModeLease(t, timeout)

		require.NoError(t, l.Set(api.BatteryCharge))

		// four checks per timeout, the fifth is past it
		for range 4 {
			step()
		}
		require.Equal(t, []api.BatteryMode{api.BatteryCharge}, rec.written())

		step()
		require.Equal(t, []api.BatteryMode{api.BatteryCharge, api.BatteryNormal}, rec.written())

		require.ErrorIs(t, l.Confirm(), api.ErrBatteryModeExpired)
		require.NoError(t, l.Confirm(), "reported once")
	})

	t.Run("confirmed each cycle: holds", func(t *testing.T) {
		l, rec, step := newTestModeLease(t, timeout)

		require.NoError(t, l.Set(api.BatteryDischarge))

		for range 12 {
			step()
			require.NoError(t, l.Confirm())
		}

		require.Equal(t, []api.BatteryMode{api.BatteryDischarge}, rec.written())
	})

	t.Run("unchanged mode confirms without writing", func(t *testing.T) {
		l, rec, step := newTestModeLease(t, timeout)

		require.NoError(t, l.Set(api.BatteryCharge))
		for range 12 {
			step()
			require.NoError(t, l.Set(api.BatteryCharge))
		}

		require.Equal(t, []api.BatteryMode{api.BatteryCharge}, rec.written())
	})

	t.Run("stopped: nothing handed back", func(t *testing.T) {
		l, rec, _ := newTestModeLease(t, timeout)

		require.NoError(t, l.Set(api.BatteryCharge))
		l.Stop()
		require.Nil(t, l.cancel)
		require.NoError(t, l.Confirm())
		require.Equal(t, []api.BatteryMode{api.BatteryCharge}, rec.written())
	})
}

// TestBatteryModeLeaseMeter guards the meter wiring: only forced modes are leased, unchanged ones are not written
// again, and the meter offers the confirmation
func TestBatteryModeLeaseMeter(t *testing.T) {
	ctx := context.TODO()

	vm := vmName("modelease")
	js := func(script string) map[string]any {
		return map[string]any{"source": "js", "vm": vm, "script": script}
	}

	m, err := NewConfigurableFromConfig(ctx, map[string]any{
		"power":        map[string]any{"source": "const", "value": 0},
		"soc":          map[string]any{"source": "const", "value": 42},
		"batterymode":  js(`log = (typeof log === "undefined" ? "" : log) + batteryMode + ";"`),
		"batterymodes": []string{"normal", "holddischarge", "charge"},
	})
	require.NoError(t, err)

	ctrl, ok := api.Cap[api.BatteryController](m)
	require.True(t, ok)

	conf, ok := api.Cap[api.BatteryModeConfirmer](m)
	require.True(t, ok)

	require.NoError(t, ctrl.SetBatteryMode(api.BatteryCharge))
	require.NoError(t, ctrl.SetBatteryMode(api.BatteryCharge))
	require.NoError(t, conf.ConfirmBatteryMode())
	require.NoError(t, ctrl.SetBatteryMode(api.BatteryHoldDischarge))
	require.NoError(t, ctrl.SetBatteryMode(api.BatteryHoldDischarge))
	require.NoError(t, ctrl.SetBatteryMode(api.BatteryNormal))

	var cc plugin.Config
	require.NoError(t, util.DecodeOther(js("log"), &cc))
	logG, err := cc.StringGetter(ctx)
	require.NoError(t, err)

	log, err := logG()
	require.NoError(t, err)

	// charge (3) once, holddischarge (2) is not leased and written as before, normal (1)
	require.Equal(t, "3;2;2;1;", log)
}
