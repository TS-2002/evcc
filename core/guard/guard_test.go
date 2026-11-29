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

// fakeMeter is a circuit meter, it can hang and fail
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

// currentMeter adds phase currents
type currentMeter struct {
	*fakeMeter
	i [3]float64
}

func (m *currentMeter) Currents() (float64, float64, float64, error) {
	return m.i[0], m.i[1], m.i[2], nil
}

// phaseMeter adds phase powers, which sign the currents
type phaseMeter struct {
	*currentMeter
	p [3]float64
}

func (m *phaseMeter) Powers() (float64, float64, float64, error) {
	return m.p[0], m.p[1], m.p[2], nil
}

// fakeBattery is a controllable battery with a power setpoint and an override
type fakeBattery struct {
	mu                sync.Mutex
	power             float64 // measured, positive discharges
	charge, discharge float64
	hang              chan struct{} // writes block until closed
	readHang          chan struct{} // reads block until closed
	setpoints         []float64     // written by the cycle
	overrides         []float64     // written by the guard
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

func (b *fakeBattery) OverrideBatteryPower(power float64) error {
	b.wait()
	b.mu.Lock()
	defer b.mu.Unlock()
	b.overrides = append(b.overrides, power)
	return nil
}

func (b *fakeBattery) GetPowerLimits() (float64, float64, error) {
	return b.charge, b.discharge, nil
}

func (b *fakeBattery) setPower(p float64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.power = p
}

// written returns the guard's writes: overrides and modes
func (b *fakeBattery) written() ([]float64, []api.BatteryMode) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]float64(nil), b.overrides...), append([]api.BatteryMode(nil), b.modes...)
}

// reset forgets the writes of the setup
func (b *fakeBattery) reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.setpoints, b.overrides, b.modes = nil, nil, nil
}

// modeBattery has modes only
type modeBattery struct {
	b *fakeBattery
}

func (m modeBattery) CurrentPower() (float64, error)            { return m.b.CurrentPower() }
func (m modeBattery) BatteryModes() []api.BatteryMode           { return m.b.BatteryModes() }
func (m modeBattery) SetBatteryMode(mode api.BatteryMode) error { return m.b.SetBatteryMode(mode) }

type testGuard struct {
	*Guard
	clk *clock.Mock
}

// limits of the test circuits: 10 kW, 16 A, 6 kW export
func testLimits() (float64, float64, float64) { return 10000, 16, 6000 }

type testCircuit struct {
	name      string
	meter     api.Meter
	limits    Limits
	batteries []string
	cfg       *circuit.GuardConfig
}

// newTestGuard guards the circuits on a fake clock, the batteries' writers on the same clock
func newTestGuard(t *testing.T, cc []testCircuit, bb ...Battery) *testGuard {
	t.Helper()

	clk := clock.NewMock()

	var circuits []Circuit
	for _, c := range cc {
		cfg := circuit.DefaultGuardConfig()
		if c.cfg != nil {
			cfg = *c.cfg
		}
		if c.limits == nil {
			c.limits = testLimits
		}
		circuits = append(circuits, Circuit{Name: c.name, Title: c.name, Config: cfg, Meter: c.meter, Limits: c.limits, Batteries: c.batteries})
	}

	for i := range bb {
		bb[i].Writer.clock = clk
	}

	g := New(util.NewLogger("guard"), circuits, bb)
	g.clock = clk
	g.start()

	return &testGuard{Guard: g, clk: clk}
}

// one circuit with all batteries
func newSimpleGuard(t *testing.T, meter api.Meter, bb ...Battery) *testGuard {
	var names []string
	for _, b := range bb {
		names = append(names, b.Name)
	}
	return newTestGuard(t, []testCircuit{{name: "main", meter: meter, batteries: names}}, bb...)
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
	g.clk.Add(g.interval)
	g.step()
}

// powerBattery is a setpoint battery the cycle set to written, measuring measured
func powerBattery(t *testing.T, name string, measured, written float64) (Battery, *fakeBattery) {
	t.Helper()
	fb := &fakeBattery{power: measured, charge: 10000, discharge: 10000}
	w := NewWriter(fb)
	require.NoError(t, w.SetBatteryPower(written))
	fb.reset()
	return Battery{Name: name, Title: name, Meter: fb, Writer: w}, fb
}

// TestGuardImport guards S2.3: import over limit × 1.1 moves the setpoint by the excess to the limit, at once, through
// the override that never confirms the setpoint
func TestGuardImport(t *testing.T) {
	bat, fb := powerBattery(t, "bat", -5000, -5000)
	g := newSimpleGuard(t, &fakeMeter{power: 11500}, bat)

	g.next()

	overrides, _ := fb.written()
	assert.Equal(t, []float64{-3500}, overrides, "charging lowered by the 1.5 kW over the limit")
	assert.Empty(t, fb.setpoints, "not written as a confirmed setpoint")

	iv, fresh := bat.Writer.Take()
	require.NotNil(t, iv)
	assert.True(t, fresh)
	assert.Equal(t, Import, iv.Direction)
	assert.Equal(t, -3500.0, *iv.Power)

	st, ok := g.Status("main")
	require.True(t, ok)
	require.NotNil(t, st.Last)
	assert.Equal(t, 1500.0, st.Last.Excess)
	assert.Equal(t, "import", st.Last.Direction)
}

// TestGuardMargin guards S2.2: within the margin the guard leaves it to the cycle, for power, current and export
func TestGuardMargin(t *testing.T) {
	signed := func(power float64, i, p [3]float64) api.Meter {
		return &phaseMeter{currentMeter: &currentMeter{fakeMeter: &fakeMeter{power: power}, i: i}, p: p}
	}

	for _, tc := range []struct {
		name  string
		meter api.Meter
	}{
		{"power 9 % over", &fakeMeter{power: 10900}},
		{"current 9 % over", signed(9000, [3]float64{17.4, 10, 10}, [3]float64{4000, 2300, 2300})},
		{"export 9 % over", &fakeMeter{power: -6540}},
		{"export current 9 % over", signed(-3000, [3]float64{17.4, 2, 2}, [3]float64{-4000, 500, 500})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bat, fb := powerBattery(t, "bat", 2000, 2000)
			g := newSimpleGuard(t, tc.meter, bat)

			g.next()

			overrides, modes := fb.written()
			assert.Empty(t, overrides)
			assert.Empty(t, modes)
			st, _ := g.Status("main")
			assert.Nil(t, st.Last)
		})
	}
}

// TestGuardNoLimit guards that a limit of 0 is none: nothing is checked against it, whatever is measured
func TestGuardNoLimit(t *testing.T) {
	for _, tc := range []struct {
		name   string
		meter  api.Meter
		limits Limits
	}{
		{"no max power", &fakeMeter{power: 50000}, func() (float64, float64, float64) { return 0, 16, 6000 }},
		{"no max current", &phaseMeter{currentMeter: &currentMeter{fakeMeter: &fakeMeter{power: 5000}, i: [3]float64{60, 60, 60}}, p: [3]float64{1, 1, 1}}, func() (float64, float64, float64) { return 100000, 0, 6000 }},
		{"no max export", &fakeMeter{power: -50000}, func() (float64, float64, float64) { return 10000, 16, 0 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bat, fb := powerBattery(t, "bat", 2000, 2000)
			g := newTestGuard(t, []testCircuit{{name: "main", meter: tc.meter, limits: tc.limits, batteries: []string{"bat"}}}, bat)

			for range 3 {
				g.next()
			}

			overrides, modes := fb.written()
			assert.Empty(t, overrides)
			assert.Empty(t, modes)
		})
	}
}

// TestGuardCurrent guards the current with signed currents: 2 A per phase over 16 A on a three-phase battery is
// 1380 W, a single-phase battery covers the same current with a third
func TestGuardCurrent(t *testing.T) {
	meter := func() api.Meter {
		return &phaseMeter{currentMeter: &currentMeter{fakeMeter: &fakeMeter{power: 9500}, i: [3]float64{18, 12, 12}}, p: [3]float64{4140, 2760, 2760}}
	}

	bat, fb := powerBattery(t, "bat", -4000, -4000)
	g := newSimpleGuard(t, meter(), bat)
	g.next()

	overrides, _ := fb.written()
	assert.Equal(t, []float64{-2620}, overrides)

	single, fs := powerBattery(t, "single", -4000, -4000)
	single.Phases = 1
	g = newSimpleGuard(t, meter(), single)
	g.next()

	overrides, _ = fs.written()
	assert.Equal(t, []float64{-3540}, overrides)
}

// TestGuardUnsignedCurrent guards that a current overload without signed currents, which may be export read as
// import, only lowers charging: never more discharging, a held battery stays held
func TestGuardUnsignedCurrent(t *testing.T) {
	meter := func() api.Meter {
		return &currentMeter{fakeMeter: &fakeMeter{power: 2000}, i: [3]float64{20, 5, 5}}
	}

	t.Run("charging battery: less charging, not discharging", func(t *testing.T) {
		bat, fb := powerBattery(t, "bat", -2000, -2000)
		g := newSimpleGuard(t, meter(), bat)
		g.next()

		overrides, _ := fb.written()
		assert.Equal(t, []float64{0}, overrides, "4 A × 690 W covers more than the charging: stops at 0")
	})

	t.Run("feeding 20 A per phase read as drawn: no more discharging", func(t *testing.T) {
		bat, fb := powerBattery(t, "bat", 3000, 3000)
		g := newSimpleGuard(t, &currentMeter{fakeMeter: &fakeMeter{power: -4000}, i: [3]float64{20, 20, 20}}, bat)
		g.next()

		overrides, _ := fb.written()
		assert.Empty(t, overrides)
	})

	t.Run("discharging battery: untouched", func(t *testing.T) {
		bat, fb := powerBattery(t, "bat", 3000, 3000)
		g := newSimpleGuard(t, meter(), bat)
		g.next()

		overrides, _ := fb.written()
		assert.Empty(t, overrides)
	})

	for _, tc := range []struct {
		mode    api.BatteryMode
		release bool
	}{
		{api.BatteryCharge, true},
		{api.BatteryHoldDischarge, false},
		{api.BatteryDischarge, true},
	} {
		t.Run("mode "+tc.mode.String(), func(t *testing.T) {
			fb := &fakeBattery{}
			w := NewWriter(modeBattery{fb})
			require.NoError(t, w.SetBatteryMode(tc.mode))
			fb.reset()

			g := newSimpleGuard(t, meter(), Battery{Name: "bat", Title: "bat", Meter: modeBattery{fb}, Writer: w})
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

// TestGuardExport guards S2.3: export over limit × 1.1 lowers the discharge, never to charging
func TestGuardExport(t *testing.T) {
	m := &fakeMeter{power: -7000}
	bat, fb := powerBattery(t, "bat", 3000, 3000)
	g := newSimpleGuard(t, m, bat)

	g.next()

	overrides, _ := fb.written()
	assert.Equal(t, []float64{2000}, overrides)

	// more export than the battery discharges: down to 0, not charging
	m.set(-12000, nil)
	fb.setPower(2000)

	g.next()

	overrides, _ = fb.written()
	assert.Equal(t, []float64{2000, 0}, overrides)
}

// TestGuardNeverRaises guards G3: whatever is measured, no write moves a battery towards more load
func TestGuardNeverRaises(t *testing.T) {
	for _, power := range []float64{-20000, -8000, -6600, 0, 6600, 11001, 12000, 30000} {
		for _, measured := range []float64{-8000, -3000, 0, 3000, 8000} {
			for _, written := range []float64{-8000, -3000, 0, 3000, 8000} {
				bat, fb := powerBattery(t, "bat", measured, written)
				g := newSimpleGuard(t, &fakeMeter{power: power}, bat)

				g.next()

				overrides, _ := fb.written()
				for _, sp := range overrides {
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

// TestGuardModeBattery guards S2.3.2: a mode against the direction is released to normal, the excess the setpoints
// do not cover. A battery evcc never set or one in normal controls itself.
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
		{"import, normal", 12000, api.BatteryNormal, false},
		{"export, discharging", -7000, api.BatteryDischarge, true},
		{"export, charging", -7000, api.BatteryCharge, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fb := &fakeBattery{}
			w := NewWriter(modeBattery{fb})
			if tc.mode != api.BatteryUnknown {
				require.NoError(t, w.SetBatteryMode(tc.mode))
			}
			fb.reset()

			g := newSimpleGuard(t, &fakeMeter{power: tc.power}, Battery{Name: "bat", Title: "bat", Meter: modeBattery{fb}, Writer: w})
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
	bat, fp := powerBattery(t, "power", -5000, -5000)

	fm := &fakeBattery{}
	wm := NewWriter(modeBattery{fm})
	require.NoError(t, wm.SetBatteryMode(api.BatteryCharge))
	fm.reset()

	g := newSimpleGuard(t, &fakeMeter{power: 12000}, bat, Battery{Name: "mode", Title: "mode", Meter: modeBattery{fm}, Writer: wm})

	g.next()

	overrides, _ := fp.written()
	assert.Equal(t, []float64{-3000}, overrides)
	_, modes := fm.written()
	assert.Empty(t, modes)
}

// TestGuardNormalLeftAlone guards G2: a battery whose setpoint ended, now normal, is not written by the guard
func TestGuardNormalLeftAlone(t *testing.T) {
	bat, fb := powerBattery(t, "bat", -5000, -5000)
	require.NoError(t, bat.Writer.SetBatteryMode(api.BatteryNormal))
	fb.reset()

	g := newSimpleGuard(t, &fakeMeter{power: 12000}, bat)
	g.next()

	overrides, modes := fb.written()
	assert.Empty(t, overrides)
	assert.Empty(t, modes)
}

// TestGuardTree guards S3: parent and child both over the limit lower the battery once, by the larger requirement
func TestGuardTree(t *testing.T) {
	bat, fb := powerBattery(t, "bat", -5000, -5000)

	child := func() (float64, float64, float64) { return 6000, 0, 0 }
	g := newTestGuard(t, []testCircuit{
		{name: "parent", meter: &fakeMeter{power: 11500}, batteries: []string{"bat"}},              // 1.5 kW over
		{name: "child", meter: &fakeMeter{power: 9000}, limits: child, batteries: []string{"bat"}}, // 3 kW over
	}, bat)

	g.next()

	overrides, _ := fb.written()
	assert.Equal(t, []float64{-2000}, overrides, "one write, the larger relief")

	for _, name := range []string{"parent", "child"} {
		st, _ := g.Status(name)
		require.NotNil(t, st.Last, name)
		assert.Equal(t, []string{"bat -2000W"}, st.Last.Devices, name)
	}
}

// TestGuardUnmeasuredBattery guards G2: a setpoint battery that cannot be read is released, never moved blind, and
// its hanging read does not keep the release from being tried
func TestGuardUnmeasuredBattery(t *testing.T) {
	bat, fb := powerBattery(t, "bat", -5000, -5000)
	hang := make(chan struct{})
	defer close(hang)
	fb.readHang = hang

	g := newSimpleGuard(t, &fakeMeter{power: 12000}, bat)
	g.next()

	overrides, modes := fb.written()
	assert.Empty(t, overrides)
	assert.Equal(t, []api.BatteryMode{api.BatteryNormal}, modes)

	iv, _ := bat.Writer.Take()
	require.NotNil(t, iv)
	assert.True(t, iv.Normal())
}

// TestGuardHangingDevice guards S2.3: a device that hangs on writing does not hold up the others, and the cycle's
// write to it waits for the guard's instead of interleaving (M1)
func TestGuardHangingDevice(t *testing.T) {
	a, fa := powerBattery(t, "a", -5000, -5000)
	b, fb := powerBattery(t, "b", -5000, -5000)

	hang := make(chan struct{})
	fa.mu.Lock()
	fa.hang = hang
	fa.mu.Unlock()

	g := newSimpleGuard(t, &fakeMeter{power: 12000}, a, b)

	g.next()

	overrides, _ := fb.written()
	assert.Equal(t, []float64{-4000}, overrides, "half the excess each")

	// the cycle writes to the hanging device: it waits for the guard's write to finish
	cycle := make(chan struct{})
	go func() {
		_ = a.Writer.SetBatteryPower(-6000)
		close(cycle)
	}()

	select {
	case <-cycle:
		t.Fatal("the cycle's write did not wait for the guard's")
	case <-time.After(20 * time.Millisecond):
	}

	fa.mu.Lock()
	fa.hang = nil
	fa.mu.Unlock()
	close(hang)
	<-cycle

	// written after the guard, bounded by its intervention
	fa.mu.Lock()
	defer fa.mu.Unlock()
	assert.Equal(t, []float64{-4000}, fa.overrides)
	assert.Equal(t, []float64{-4000}, fa.setpoints, "the cycle does not raise during the hold")
}

// TestGuardBlind guards S2.5: no circuit measurement for longer than the timeout releases the batteries to normal,
// once, and keeps them released while blind
func TestGuardBlind(t *testing.T) {
	m := &fakeMeter{err: errors.New("timeout")}
	bat, fb := powerBattery(t, "bat", -5000, -5000)
	g := newSimpleGuard(t, m, bat)

	// 10 s timeout at 5 s interval: blind at the third tick
	g.next()
	g.next()
	_, modes := fb.written()
	assert.Empty(t, modes)

	g.next()
	_, modes = fb.written()
	assert.Equal(t, []api.BatteryMode{api.BatteryNormal}, modes)
	st, _ := g.Status("main")
	assert.True(t, st.Blind)

	for range 20 {
		g.next()
	}
	_, modes = fb.written()
	assert.Len(t, modes, 1, "released once")

	iv, _ := bat.Writer.Take()
	require.NotNil(t, iv, "released while blind")
	assert.True(t, iv.Normal())

	// measuring again
	m.set(5000, nil)
	g.next()
	st, _ = g.Status("main")
	assert.False(t, st.Blind)
}

// TestGuardHangingMeter guards S2.1: a hanging circuit meter delays no tick beyond the device timeout and makes the
// guard blind, a hanging read is not started twice
func TestGuardHangingMeter(t *testing.T) {
	hang := make(chan struct{})
	defer close(hang)

	bat, fb := powerBattery(t, "bat", -5000, -5000)
	g := newSimpleGuard(t, &fakeMeter{power: 12000, hang: hang}, bat)

	for range 3 {
		g.next()
	}

	_, modes := fb.written()
	assert.Equal(t, []api.BatteryMode{api.BatteryNormal}, modes)
}

// TestGuardBand guards the band within the margin: off by default, on it acts after hold or when the cycle hangs,
// down to the limit
func TestGuardBand(t *testing.T) {
	band := circuit.DefaultGuardConfig()
	band.Band = true

	t.Run("off", func(t *testing.T) {
		bat, fb := powerBattery(t, "bat", -5000, -5000)
		g := newSimpleGuard(t, &fakeMeter{power: 10500}, bat)
		g.SetCycleInterval(10 * time.Second)

		for range 30 {
			g.next()
		}

		overrides, _ := fb.written()
		assert.Empty(t, overrides)
	})

	t.Run("lasting overload", func(t *testing.T) {
		bat, fb := powerBattery(t, "bat", -5000, -5000)
		g := newTestGuard(t, []testCircuit{{name: "main", meter: &fakeMeter{power: 10500}, batteries: []string{"bat"}, cfg: &band}}, bat)

		for range 12 {
			g.CycleDone()
			g.next()
		}
		overrides, _ := fb.written()
		assert.Empty(t, overrides, "within the hold")

		g.CycleDone()
		g.next()
		overrides, _ = fb.written()
		assert.Equal(t, []float64{-4500}, overrides, "down to the limit, not below")
	})

	t.Run("hanging cycle", func(t *testing.T) {
		bat, fb := powerBattery(t, "bat", -5000, -5000)
		g := newTestGuard(t, []testCircuit{{name: "main", meter: &fakeMeter{power: 10500}, batteries: []string{"bat"}, cfg: &band}}, bat)
		g.SetCycleInterval(10 * time.Second)
		g.CycleDone()

		// three cycles missed after more than 30 s
		for range 6 {
			g.next()
		}
		overrides, _ := fb.written()
		assert.Empty(t, overrides)

		g.next()
		overrides, _ = fb.written()
		assert.Equal(t, []float64{-4500}, overrides)
	})
}

// TestGuardConcurrentRead guards S4: the guard reads a meter while the cycle reads it
func TestGuardConcurrentRead(t *testing.T) {
	m := &phaseMeter{currentMeter: &currentMeter{fakeMeter: &fakeMeter{power: 5000}, i: [3]float64{8, 8, 8}}, p: [3]float64{1700, 1700, 1600}}
	bat, _ := powerBattery(t, "bat", -1000, -1000)
	g := newSimpleGuard(t, m, bat)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 200 {
			_, _ = m.CurrentPower()
			_, _, _, _ = m.Currents()
		}
	}()

	for range 5 {
		g.next()
	}
	<-done
}

// TestInterventionBound guards S2.4: during the hold no write moves a battery against the guard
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

	unknown := Intervention{Direction: Import, ChargeOnly: true}
	assert.False(t, unknown.Allows(api.BatteryCharge))
	assert.True(t, unknown.Allows(api.BatteryHoldDischarge))
	assert.False(t, unknown.Allows(api.BatteryDischarge))
}

// TestWriterBoundsAtWriteTime guards M1: a cycle write that raced an intervention is bounded inside the writer, and
// the cycle sees it as taken over
func TestWriterBoundsAtWriteTime(t *testing.T) {
	fb := &fakeBattery{}
	w := NewWriter(fb)

	require.NoError(t, w.SetBatteryPower(-5000))
	w.SetIntervention(Intervention{Direction: Import, Power: new(-2000.0), Until: time.Now().Add(time.Minute)})
	_, _ = w.Take()

	require.NoError(t, w.SetBatteryPower(-5000))
	assert.Equal(t, []float64{-5000, -2000}, fb.setpoints)

	_, fresh := w.Take()
	assert.True(t, fresh, "the bounded write is reported to the cycle")

	// a released battery is not forced during the hold
	w.SetIntervention(Intervention{Direction: Import, Until: time.Now().Add(time.Minute)})
	require.NoError(t, w.SetBatteryMode(api.BatteryCharge))
	require.NoError(t, w.SetBatteryMode(api.BatteryDischarge))
	assert.Equal(t, []api.BatteryMode{api.BatteryNormal, api.BatteryDischarge}, fb.modes)
}

// TestWriterReleasedNoSetpoint guards G2: a battery the guard released gets no setpoint from the cycle during the
// hold, also when the release lands between the cycle's takeover and its write
func TestWriterReleasedNoSetpoint(t *testing.T) {
	fb := &fakeBattery{}
	w := NewWriter(fb)

	require.NoError(t, w.SetBatteryPower(-5000))
	_, _ = w.Take()

	w.SetIntervention(Intervention{Direction: Release, Until: time.Now().Add(time.Hour)})
	require.ErrorIs(t, w.SetBatteryPower(-40000), api.ErrBatteryPowerExpired)
	assert.Equal(t, []float64{-5000}, fb.setpoints, "no setpoint reaches the meter")

	_, fresh := w.Take()
	assert.True(t, fresh, "reported to the cycle")

	// normal stays allowed
	require.NoError(t, w.SetBatteryMode(api.BatteryNormal))
	assert.Equal(t, []api.BatteryMode{api.BatteryNormal}, fb.modes)
}

// TestInterventionHold guards S2.4: an intervention ends after the hold
func TestInterventionHold(t *testing.T) {
	bat, _ := powerBattery(t, "bat", -5000, -5000)
	g := newSimpleGuard(t, &fakeMeter{power: 11500}, bat)

	g.next()

	iv, fresh := bat.Writer.Take()
	require.NotNil(t, iv)
	assert.True(t, fresh)

	g.clk.Add(30 * time.Second)
	iv, fresh = bat.Writer.Take()
	require.NotNil(t, iv)
	assert.False(t, fresh, "taken over once")

	g.clk.Add(31 * time.Second)
	iv, _ = bat.Writer.Take()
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
	implement.Has(d, implement.BatteryPowerOverrider(fb.OverrideBatteryPower))
	implement.Has(d, implement.BatteryPowerLimiter(fb.GetPowerLimits))

	w := NewWriter(d)
	require.NoError(t, w.SetBatteryPower(-5000))

	g := newSimpleGuard(t, &fakeMeter{power: 11500}, Battery{Name: "bat", Title: "bat", Meter: d, Writer: w})
	g.next()

	overrides, _ := fb.written()
	assert.Equal(t, []float64{-3500}, overrides)
}

// TestGuardRunWithinTwoTicks guards the acceptance of S2.1: the loop alone, without any control cycle, lowers a
// circuit 15 % over the limit within two ticks (≤ 10 s)
func TestGuardRunWithinTwoTicks(t *testing.T) {
	bat, fb := powerBattery(t, "bat", -5000, -5000)
	g := newSimpleGuard(t, &fakeMeter{power: 11500}, bat)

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
			g.clk.Add(g.interval)
			select {
			case <-ticked:
				return true
			default:
				return false
			}
		}, time.Second, 10*time.Millisecond)

		if overrides, _ := fb.written(); len(overrides) > 0 {
			break
		}
	}

	overrides, _ := fb.written()
	assert.Equal(t, []float64{-3500}, overrides)
}
