package guard

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/benbjohnson/clock"
	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/api/implement"
	"github.com/evcc-io/evcc/core/circuit"
	"github.com/evcc-io/evcc/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeMeter is the circuit meter, it can hang and fail
type fakeMeter struct {
	mu    sync.Mutex
	power float64
	err   error
	hang  chan struct{} // reads block until closed
}

func (m *fakeMeter) CurrentPower() (float64, error) {
	m.mu.Lock()
	hang, power, err := m.hang, m.power, m.err
	m.mu.Unlock()
	if hang != nil {
		<-hang
	}
	return power, err
}

func (m *fakeMeter) set(power float64, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.power, m.err = power, err
}

// phaseMeter adds signed phase currents
type phaseMeter struct {
	*fakeMeter
	i, p [3]float64
}

func (m *phaseMeter) Currents() (float64, float64, float64, error) {
	return m.i[0], m.i[1], m.i[2], nil
}

func (m *phaseMeter) Powers() (float64, float64, float64, error) {
	return m.p[0], m.p[1], m.p[2], nil
}

// fakeBattery is a controllable battery with a power setpoint
type fakeBattery struct {
	mu                sync.Mutex
	power             float64 // measured, positive discharges
	charge, discharge float64
	hang              chan struct{} // writes block until closed
	readHang          chan struct{} // reads block until closed
	setpoints         []float64
	modes             []api.BatteryMode
}

func (b *fakeBattery) CurrentPower() (float64, error) {
	b.mu.Lock()
	hang := b.readHang
	b.mu.Unlock()
	if hang != nil {
		<-hang
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.power, nil
}

func (b *fakeBattery) BatteryModes() []api.BatteryMode {
	return []api.BatteryMode{api.BatteryNormal, api.BatteryHoldDischarge, api.BatteryCharge, api.BatteryDischarge}
}

func (b *fakeBattery) wait() {
	b.mu.Lock()
	hang := b.hang
	b.mu.Unlock()
	if hang != nil {
		<-hang
	}
}

func (b *fakeBattery) SetBatteryMode(mode api.BatteryMode) error {
	b.wait()
	b.mu.Lock()
	defer b.mu.Unlock()
	b.modes = append(b.modes, mode)
	return nil
}

func (b *fakeBattery) SetBatteryPower(power float64) error {
	b.wait()
	b.mu.Lock()
	defer b.mu.Unlock()
	b.setpoints = append(b.setpoints, power)
	return nil
}

func (b *fakeBattery) GetPowerLimits() (float64, float64, error) {
	return b.charge, b.discharge, nil
}

func (b *fakeBattery) written() ([]float64, []api.BatteryMode) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]float64(nil), b.setpoints...), append([]api.BatteryMode(nil), b.modes...)
}

// modeBattery has modes only
type modeBattery struct {
	b *fakeBattery
}

func (m modeBattery) CurrentPower() (float64, error)            { return m.b.CurrentPower() }
func (m modeBattery) BatteryModes() []api.BatteryMode           { return m.b.BatteryModes() }
func (m modeBattery) SetBatteryMode(mode api.BatteryMode) error { return m.b.SetBatteryMode(mode) }
func (m modeBattery) GetPowerLimits() (float64, float64, error) { return m.b.GetPowerLimits() }

type testGuard struct {
	*Guard
	clk *clock.Mock
}

// newTestGuard guards a circuit of 10 kW, 16 A and 6 kW export on a fake clock
func newTestGuard(t *testing.T, meter api.Meter, batteries ...Battery) *testGuard {
	t.Helper()

	cfg := circuit.DefaultGuardConfig()
	g := New(util.NewLogger("guard"), "main", cfg, meter, func() (float64, float64, float64) {
		return 10000, 16, 6000
	}, batteries, 3, NewCoordinator())

	clk := clock.NewMock()
	g.clock, g.coord.clock = clk, clk
	g.lastValid = clk.Now()

	return &testGuard{Guard: g, clk: clk}
}

// step runs one tick, advancing the fake clock past device timeouts while it waits
func (g *testGuard) step() {
	done := make(chan struct{})
	go func() {
		g.tick()
		close(done)
	}()

	for {
		select {
		case <-done:
			return
		case <-time.After(5 * time.Millisecond):
			g.clk.Add(100 * time.Millisecond)
		}
	}
}

// next advances the fake clock by one interval and runs a tick
func (g *testGuard) next() {
	g.clk.Add(g.cfg.Interval)
	g.step()
}

func powerBattery(name string, measured, written float64) (Battery, *fakeBattery) {
	b := &fakeBattery{power: measured, charge: 10000, discharge: 10000}
	return Battery{Name: name, Title: name, Meter: b}, b
}

// TestGuardImport guards S2.3: import over limit × 1.1 moves the setpoint by the excess to the limit, at once
func TestGuardImport(t *testing.T) {
	m := &fakeMeter{power: 11500}
	bat, fb := powerBattery("bat", -5000, -5000)
	g := newTestGuard(t, m, bat)
	g.coord.Report("bat", new(-5000.0), api.BatteryCharge)

	g.next()

	setpoints, _ := fb.written()
	assert.Equal(t, []float64{-3500}, setpoints, "charging lowered by the 1.5 kW over the limit")

	iv, fresh := g.coord.Take("bat")
	require.NotNil(t, iv)
	assert.True(t, fresh)
	assert.Equal(t, Import, iv.Direction)
	assert.Equal(t, -3500.0, *iv.Power)

	st := g.Status()
	require.NotNil(t, st.Last)
	assert.Equal(t, 1500.0, st.Last.Excess)
	assert.Equal(t, "import", st.Last.Direction)
}

// TestGuardMargin guards S2.2: within the margin the guard leaves it to the cycle, for power, current and export
func TestGuardMargin(t *testing.T) {
	for _, tc := range []struct {
		name  string
		meter api.Meter
	}{
		{"power 9 % over", &fakeMeter{power: 10900}},
		{"current 9 % over", &phaseMeter{fakeMeter: &fakeMeter{power: 9000}, i: [3]float64{17.4, 10, 10}, p: [3]float64{4000, 2300, 2300}}},
		{"export 9 % over", &fakeMeter{power: -6540}},
		{"export current 9 % over", &phaseMeter{fakeMeter: &fakeMeter{power: -3000}, i: [3]float64{17.4, 2, 2}, p: [3]float64{-4000, 500, 500}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bat, fb := powerBattery("bat", 2000, 2000)
			g := newTestGuard(t, tc.meter, bat)
			g.coord.Report("bat", new(2000.0), api.BatteryCharge)

			g.next()

			setpoints, modes := fb.written()
			assert.Empty(t, setpoints)
			assert.Empty(t, modes)
			assert.Nil(t, g.Status().Last)
		})
	}
}

// TestGuardCurrent guards S2.2 for the current: 2 A per phase over 16 A on a three-phase battery is 1380 W
func TestGuardCurrent(t *testing.T) {
	m := &phaseMeter{fakeMeter: &fakeMeter{power: 9500}, i: [3]float64{18, 12, 12}, p: [3]float64{4140, 2760, 2760}}
	bat, fb := powerBattery("bat", -4000, -4000)
	g := newTestGuard(t, m, bat)
	g.coord.Report("bat", new(-4000.0), api.BatteryCharge)

	g.next()

	setpoints, _ := fb.written()
	assert.Equal(t, []float64{-2620}, setpoints)
}

// TestGuardExport guards S2.3: export over limit × 1.1 lowers the discharge, never to charging
func TestGuardExport(t *testing.T) {
	m := &fakeMeter{power: -7000}
	bat, fb := powerBattery("bat", 3000, 3000)
	g := newTestGuard(t, m, bat)
	g.coord.Report("bat", new(3000.0), api.BatteryCharge)

	g.next()

	setpoints, _ := fb.written()
	assert.Equal(t, []float64{2000}, setpoints)

	// more export than the battery discharges: down to 0, not charging
	m.set(-12000, nil)
	g.coord.Report("bat", new(2000.0), api.BatteryCharge)
	fb.mu.Lock()
	fb.power = 2000
	fb.mu.Unlock()

	g.next()

	setpoints, _ = fb.written()
	assert.Equal(t, []float64{2000, 0}, setpoints)
}

// TestGuardNeverRaises guards G3: whatever is measured, no write moves a battery towards more load
func TestGuardNeverRaises(t *testing.T) {
	for _, power := range []float64{-20000, -8000, -6600, 0, 6600, 11001, 12000, 30000} {
		for _, measured := range []float64{-8000, -3000, 0, 3000, 8000} {
			for _, written := range []float64{-8000, -3000, 0, 3000, 8000} {
				m := &fakeMeter{power: power}
				bat, fb := powerBattery("bat", measured, written)
				g := newTestGuard(t, m, bat)
				g.coord.Report("bat", new(written), api.BatteryCharge)

				g.next()

				setpoints, _ := fb.written()
				for _, sp := range setpoints {
					if power > 0 {
						assert.GreaterOrEqual(t, sp, written, "import %v measured %v written %v", power, measured, written)
					} else {
						assert.LessOrEqual(t, sp, written, "export %v measured %v written %v", power, measured, written)
						assert.GreaterOrEqual(t, sp, min(written, 0.0), "export never charges")
					}
				}
			}
		}
	}
}

// TestGuardModeBattery guards S2.3.2: a forced mode against the direction is released to normal, the excess the
// setpoints do not cover
func TestGuardModeBattery(t *testing.T) {
	for _, tc := range []struct {
		name    string
		power   float64
		mode    api.BatteryMode
		release bool
	}{
		{"import, charging", 12000, api.BatteryCharge, true},
		{"import, holding", 12000, api.BatteryHoldDischarge, true},
		{"import, discharging", 12000, api.BatteryDischarge, false},
		{"import, never set", 12000, api.BatteryUnknown, false},
		{"export, discharging", -7000, api.BatteryDischarge, true},
		{"export, charging", -7000, api.BatteryCharge, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fb := &fakeBattery{}
			g := newTestGuard(t, &fakeMeter{power: tc.power}, Battery{Name: "bat", Title: "bat", Meter: modeBattery{fb}})
			if tc.mode != api.BatteryUnknown {
				g.coord.Report("bat", nil, tc.mode)
			}

			g.next()

			_, modes := fb.written()
			if tc.release {
				assert.Equal(t, []api.BatteryMode{api.BatteryNormal}, modes)
			} else {
				assert.Empty(t, modes)
			}
		})
	}
}

// TestGuardSetpointFirst guards F2: what the setpoint battery covers does not release the mode battery
func TestGuardSetpointFirst(t *testing.T) {
	bat, fp := powerBattery("power", -5000, -5000)
	fm := &fakeBattery{}

	g := newTestGuard(t, &fakeMeter{power: 12000}, bat, Battery{Name: "mode", Title: "mode", Meter: modeBattery{fm}})
	g.coord.Report("power", new(-5000.0), api.BatteryCharge)
	g.coord.Report("mode", nil, api.BatteryCharge)

	g.next()

	setpoints, _ := fp.written()
	assert.Equal(t, []float64{-3000}, setpoints)
	_, modes := fm.written()
	assert.Empty(t, modes)
}

// TestGuardUnmeasuredBattery guards G2: a setpoint battery that cannot be read is released, never moved blind
func TestGuardUnmeasuredBattery(t *testing.T) {
	bat, fb := powerBattery("bat", -5000, -5000)
	hang := make(chan struct{})
	defer close(hang)
	fb.readHang = hang

	g := newTestGuard(t, &fakeMeter{power: 12000}, bat)
	g.coord.Report("bat", new(-5000.0), api.BatteryCharge)

	g.next()

	// the write waits for the hanging read of the same device: not written in time, but bound for the cycle
	setpoints, _ := fb.written()
	assert.Empty(t, setpoints)

	iv, _ := g.coord.Take("bat")
	require.NotNil(t, iv)
	assert.True(t, iv.Normal())
}

// TestGuardHangingDevice guards S2.3: a device that hangs on writing does not hold up the others
func TestGuardHangingDevice(t *testing.T) {
	a, fa := powerBattery("a", -5000, -5000)
	b, fb := powerBattery("b", -5000, -5000)

	hang := make(chan struct{})
	defer close(hang)
	fa.hang = hang

	g := newTestGuard(t, &fakeMeter{power: 12000}, a, b)
	g.coord.Report("a", new(-5000.0), api.BatteryCharge)
	g.coord.Report("b", new(-5000.0), api.BatteryCharge)

	g.next()

	setpoints, _ := fb.written()
	assert.Equal(t, []float64{-4000}, setpoints, "half the excess each")

	// the next tick skips the hanging device and still writes the other
	g.coord.Report("b", new(-4000.0), api.BatteryCharge)
	fb.mu.Lock()
	fb.power = -4000
	fb.mu.Unlock()

	g.next()

	setpoints, _ = fb.written()
	assert.Len(t, setpoints, 2)
}

// TestGuardBlind guards S2.5: no circuit measurement for longer than the timeout releases the batteries to normal,
// once, and keeps them released while blind
func TestGuardBlind(t *testing.T) {
	m := &fakeMeter{err: errors.New("timeout")}
	bat, fb := powerBattery("bat", -5000, -5000)
	g := newTestGuard(t, m, bat)
	g.coord.Report("bat", new(-5000.0), api.BatteryCharge)

	// 10 s timeout at 5 s interval: blind at the third tick
	g.next()
	g.next()
	_, modes := fb.written()
	assert.Empty(t, modes)

	g.next()
	_, modes = fb.written()
	assert.Equal(t, []api.BatteryMode{api.BatteryNormal}, modes)
	assert.True(t, g.Status().Blind)

	for range 20 {
		g.next()
	}
	_, modes = fb.written()
	assert.Len(t, modes, 1, "released once")

	iv, _ := g.coord.Take("bat")
	require.NotNil(t, iv, "released while blind")
	assert.True(t, iv.Normal())

	// measuring again
	m.set(5000, nil)
	g.next()
	assert.False(t, g.Status().Blind)
}

// TestGuardHangingMeter guards S2.1: a hanging circuit meter delays no tick beyond the device timeout and makes
// the guard blind, a hanging read is not started twice
func TestGuardHangingMeter(t *testing.T) {
	hang := make(chan struct{})
	defer close(hang)

	m := &fakeMeter{power: 12000, hang: hang}
	bat, fb := powerBattery("bat", -5000, -5000)
	g := newTestGuard(t, m, bat)
	g.coord.Report("bat", new(-5000.0), api.BatteryCharge)

	for range 3 {
		g.next()
	}

	_, modes := fb.written()
	assert.Equal(t, []api.BatteryMode{api.BatteryNormal}, modes)
}

// TestInterventionBound guards S2.4: during the hold the cycle writes no more load than the guard
func TestInterventionBound(t *testing.T) {
	imp := Intervention{Direction: Import, Power: new(-3000.0)}
	assert.Equal(t, -3000.0, imp.Bound(-5000))
	assert.Equal(t, -1000.0, imp.Bound(-1000))
	assert.Equal(t, 2000.0, imp.Bound(2000))

	exp := Intervention{Direction: Export, Power: new(1000.0)}
	assert.Equal(t, 1000.0, exp.Bound(3000))
	assert.Equal(t, -2000.0, exp.Bound(-2000))

	rel := Intervention{Direction: Release}
	assert.True(t, rel.Allows(api.BatteryNormal))
	assert.False(t, rel.Allows(api.BatteryCharge))
	assert.False(t, rel.Allows(api.BatteryDischarge))

	impRel := Intervention{Direction: Import}
	assert.False(t, impRel.Allows(api.BatteryCharge))
	assert.False(t, impRel.Allows(api.BatteryHoldDischarge))
	assert.True(t, impRel.Allows(api.BatteryDischarge))
}

// TestInterventionHold guards S2.4: an intervention ends after the hold
func TestInterventionHold(t *testing.T) {
	m := &fakeMeter{power: 11500}
	bat, _ := powerBattery("bat", -5000, -5000)
	g := newTestGuard(t, m, bat)
	g.coord.Report("bat", new(-5000.0), api.BatteryCharge)

	g.next()

	iv, fresh := g.coord.Take("bat")
	require.NotNil(t, iv)
	assert.True(t, fresh)

	g.clk.Add(30 * time.Second)
	iv, fresh = g.coord.Take("bat")
	require.NotNil(t, iv)
	assert.False(t, fresh, "taken over once")

	g.clk.Add(31 * time.Second)
	iv, _ = g.coord.Take("bat")
	assert.Nil(t, iv, "hold ended")
}

// decoratedBattery exposes its capabilities through the registry only, as the configurable meter does
type decoratedBattery struct {
	implement.Caps
	b *fakeBattery
}

func (d *decoratedBattery) CurrentPower() (float64, error) { return d.b.CurrentPower() }

// TestGuardDecoratedBattery guards that the guard finds the capabilities of a decorated meter
func TestGuardDecoratedBattery(t *testing.T) {
	fb := &fakeBattery{power: -5000, charge: 10000, discharge: 10000}
	d := &decoratedBattery{Caps: implement.New(), b: fb}
	implement.Has(d, implement.BatteryController(implement.BatteryModes(fb.BatteryModes()...), fb.SetBatteryMode))
	implement.Has(d, implement.BatteryPowerController(fb.SetBatteryPower))
	implement.Has(d, implement.BatteryPowerLimiter(fb.GetPowerLimits))

	g := newTestGuard(t, &fakeMeter{power: 11500}, Battery{Name: "bat", Title: "bat", Meter: d})
	g.coord.Report("bat", new(-5000.0), api.BatteryCharge)

	g.next()

	setpoints, _ := fb.written()
	assert.Equal(t, []float64{-3500}, setpoints)
}

// TestGuardRunWithinTwoTicks guards the acceptance of S2.1: the loop alone, without any control cycle, lowers a
// circuit 15 % over the limit within two ticks (≤ 10 s)
func TestGuardRunWithinTwoTicks(t *testing.T) {
	bat, fb := powerBattery("bat", -5000, -5000)
	g := newTestGuard(t, &fakeMeter{power: 11500}, bat)
	g.coord.Report("bat", new(-5000.0), api.BatteryCharge)

	ticked := make(chan struct{}, 1)
	g.onTick = func() {
		select {
		case ticked <- struct{}{}:
		default:
		}
	}

	go g.Run(t.Context())

	for range 2 {
		require.Eventually(t, func() bool {
			g.clk.Add(g.cfg.Interval)
			select {
			case <-ticked:
				return true
			default:
				return false
			}
		}, time.Second, 10*time.Millisecond)

		if setpoints, _ := fb.written(); len(setpoints) > 0 {
			break
		}
	}

	setpoints, _ := fb.written()
	assert.Equal(t, []float64{-3500}, setpoints)
}
