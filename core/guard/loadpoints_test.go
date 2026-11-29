package guard

import (
	"sync"
	"testing"
	"time"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/api/implement"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeCharger is a charger with millis current and phase switching, it can hang on writing
type fakeCharger struct {
	mu       sync.Mutex
	enabled  bool
	currents []float64
	enables  []bool
	phases   []int
	hang     chan struct{}
}

func (c *fakeCharger) wait() {
	c.mu.Lock()
	hang := c.hang
	c.mu.Unlock()
	if hang != nil {
		<-hang
	}
}

func (c *fakeCharger) Status() (api.ChargeStatus, error) { return api.StatusC, nil }

func (c *fakeCharger) Enabled() (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.enabled, nil
}

func (c *fakeCharger) Enable(enable bool) error {
	c.wait()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.enabled = enable
	c.enables = append(c.enables, enable)
	return nil
}

func (c *fakeCharger) MaxCurrent(current int64) error {
	return c.MaxCurrentMillis(float64(current))
}

func (c *fakeCharger) MaxCurrentMillis(current float64) error {
	c.wait()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.currents = append(c.currents, current)
	return nil
}

func (c *fakeCharger) Phases1p3p(phases int) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.phases = append(c.phases, phases)
	return nil
}

func (c *fakeCharger) writes() ([]float64, []bool, []int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]float64(nil), c.currents...), append([]bool(nil), c.enables...), append([]int(nil), c.phases...)
}

func (c *fakeCharger) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.currents, c.enables, c.phases = nil, nil, nil
}

// chargingLoadpoint is a loadpoint the cycle set to current on phases, enabled
func chargingLoadpoint(t *testing.T, name string, current float64, phases int) (Loadpoint, *fakeCharger) {
	t.Helper()
	fc := &fakeCharger{}
	w := NewChargerWriter(fc)
	w.SetLimits(6, phases)
	require.NoError(t, w.Enable(true))
	require.NoError(t, w.MaxCurrent(int64(current)))
	fc.reset()
	return Loadpoint{Name: name, Title: name, Writer: w}, fc
}

func lpGuard(t *testing.T, meter api.Meter, lps []Loadpoint, bb ...Battery) *testGuard {
	var lpNames, batNames []string
	for _, lp := range lps {
		lpNames = append(lpNames, lp.Name)
	}
	for _, b := range bb {
		batNames = append(batNames, b.Name)
	}
	return newTestGuardLP(t, []testCircuit{{name: "main", meter: meter, batteries: batNames, loadpoints: lpNames}}, lps, bb...)
}

// TestGuardLoadpointAfterBattery guards F2: what the battery covers leaves the loadpoints alone
func TestGuardLoadpointAfterBattery(t *testing.T) {
	lp, fc := chargingLoadpoint(t, "lp", 16, 3)
	bat, fb := powerBattery(t, "bat", -5000, -5000)

	g := lpGuard(t, &fakeMeter{power: 11500}, []Loadpoint{lp}, bat)
	g.next()

	overrides, _ := fb.written()
	assert.Equal(t, []float64{-3500}, overrides)
	currents, enables, _ := fc.writes()
	assert.Empty(t, currents)
	assert.Empty(t, enables)
}

// TestGuardLoadpointLowered guards S2.3.3: what no battery covers lowers the loadpoint by the excess, at once
func TestGuardLoadpointLowered(t *testing.T) {
	lp, fc := chargingLoadpoint(t, "lp", 16, 3)

	g := lpGuard(t, &fakeMeter{power: 12000}, []Loadpoint{lp})
	g.next()

	// 2 kW over at three phases: 2.899 A less
	currents, _, _ := fc.writes()
	require.Len(t, currents, 1)
	assert.InDelta(t, 13.101, currents[0], 0.001)

	st, _ := g.Status("main")
	require.NotNil(t, st.Last)
	assert.Equal(t, []string{"lp 13.1A"}, st.Last.Devices)
}

// TestGuardLoadpointMargin guards S2.2 for loadpoints: 9 % over leaves them to the cycle
func TestGuardLoadpointMargin(t *testing.T) {
	lp, fc := chargingLoadpoint(t, "lp", 16, 3)

	g := lpGuard(t, &fakeMeter{power: 10900}, []Loadpoint{lp})
	g.next()

	currents, enables, _ := fc.writes()
	assert.Empty(t, currents)
	assert.Empty(t, enables)
}

// TestGuardLoadpointSettles guards M2: the car follows a lower current only after seconds. Within the settle window
// the guard computes from the current before its reduction: one load step, one reduction, no min, no off.
func TestGuardLoadpointSettles(t *testing.T) {
	lp, fc := chargingLoadpoint(t, "lp", 16, 3)
	m := &fakeMeter{power: 12000}

	g := lpGuard(t, m, []Loadpoint{lp})

	g.next() // lowered
	g.next() // the car has not followed yet: still 12 kW measured

	currents, enables, _ := fc.writes()
	assert.Len(t, currents, 1, "one reduction")
	assert.Empty(t, enables)

	// followed after 6 s
	m.set(10000, nil)
	g.next()
	g.next()

	currents, enables, _ = fc.writes()
	assert.Len(t, currents, 1)
	assert.Empty(t, enables)
}

// TestGuardLoadpointMinThenOff guards (a): first all to min current, then off after the settle window, the last
// loadpoint first, only as many as needed
func TestGuardLoadpointMinThenOff(t *testing.T) {
	a, fa := chargingLoadpoint(t, "a", 16, 3)
	b, fb := chargingLoadpoint(t, "b", 16, 3)

	// 15 kW over: both to 6 A give 13.8 kW, 1.2 kW stay
	m := &fakeMeter{power: 25000}
	g := lpGuard(t, m, []Loadpoint{a, b})

	g.next()
	for _, fc := range []*fakeCharger{fa, fb} {
		currents, enables, _ := fc.writes()
		assert.Equal(t, []float64{6}, currents)
		assert.Empty(t, enables, "no off within the settle window")
	}

	// the cars follow: 1.2 kW over remain
	m.set(11200, nil)

	g.next() // within the settle window: nothing
	_, enables, _ := fb.writes()
	assert.Empty(t, enables)

	g.next() // window over, still over the limit: the last one goes off

	_, enables, _ = fb.writes()
	assert.Equal(t, []bool{false}, enables)
	_, enables, _ = fa.writes()
	assert.Empty(t, enables, "one off covers the rest")

	_, enabled, fresh := b.Writer.Take()
	assert.True(t, fresh)
	assert.False(t, enabled)
}

// TestGuardLoadpointExportAndBlind guards that lowering a loadpoint is no answer to export, and that a blind guard
// leaves the loadpoints to the circuit's timeout in the cycle
func TestGuardLoadpointExportAndBlind(t *testing.T) {
	lp, fc := chargingLoadpoint(t, "lp", 16, 3)
	m := &fakeMeter{power: -8000}

	g := lpGuard(t, m, []Loadpoint{lp})
	g.next()

	m.set(0, assert.AnError)
	for range 4 {
		g.next()
	}

	currents, enables, _ := fc.writes()
	assert.Empty(t, currents)
	assert.Empty(t, enables)
}

// TestGuardLoadpointCurrent guards S3: a phase current excess is shared by the three-phase loadpoints, a
// single-phase one counts only after them
func TestGuardLoadpointCurrent(t *testing.T) {
	meter := func() api.Meter {
		return &phaseMeter{currentMeter: &currentMeter{fakeMeter: &fakeMeter{power: 9000}, i: [3]float64{20, 10, 10}}, p: [3]float64{4600, 2300, 2300}}
	}

	// 4 A over: two three-phase loadpoints 2 A each, the single-phase one untouched
	a, fa := chargingLoadpoint(t, "a", 16, 3)
	b, fb := chargingLoadpoint(t, "b", 16, 3)
	c, fc := chargingLoadpoint(t, "c", 16, 1)

	g := lpGuard(t, meter(), []Loadpoint{a, b, c})
	g.next()

	for _, f := range []*fakeCharger{fa, fb} {
		currents, _, _ := f.writes()
		assert.Equal(t, []float64{14}, currents)
	}
	currents, _, _ := fc.writes()
	assert.Empty(t, currents)

	// the single-phase one counts fully once the three-phase ones are used up
	d, fd := chargingLoadpoint(t, "d", 7, 3)
	e, fe := chargingLoadpoint(t, "e", 16, 1)

	g = lpGuard(t, meter(), []Loadpoint{d, e})
	g.next()

	currents, _, _ = fd.writes()
	assert.Equal(t, []float64{6}, currents)
	currents, _, _ = fe.writes()
	assert.Equal(t, []float64{13}, currents, "the 3 A left in full")
}

// TestChargerWriterHold guards S2.4 for loadpoints: during the hold the loadpoint neither raises the current, nor
// switches on, nor switches to more phases (M1). Fewer phases and lower currents pass.
func TestChargerWriterHold(t *testing.T) {
	lp, fc := chargingLoadpoint(t, "lp", 16, 1)
	w := lp.Writer

	iv, ok, err := w.lower(time.Now().Add(time.Minute), func(float64, bool, int) (float64, bool) { return 10, true })
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, 10.0, iv.Current)

	require.NoError(t, w.MaxCurrent(16))
	require.NoError(t, w.MaxCurrent(8))
	assert.Equal(t, 10.0, w.Bound(16))

	ps, ok := api.Cap[api.PhaseSwitcher](w)
	require.True(t, ok)
	require.ErrorIs(t, ps.Phases1p3p(3), ErrHeld)
	require.NoError(t, ps.Phases1p3p(1))

	currents, _, phases := fc.writes()
	assert.Equal(t, []float64{10, 10, 8}, currents, "the raise is bounded")
	assert.Equal(t, []int{1}, phases, "no switch to more phases")

	current, enabled, fresh := w.Take()
	assert.True(t, fresh)
	assert.True(t, enabled)
	assert.Equal(t, 8.0, current)

	// switched off: not switched on during the hold
	_, _, err = w.lower(time.Now().Add(time.Minute), func(float64, bool, int) (float64, bool) { return 0, true })
	require.NoError(t, err)
	require.ErrorIs(t, w.Enable(true), ErrHeld)
	require.ErrorIs(t, w.MaxCurrent(6), ErrHeld)
	assert.Zero(t, w.Bound(16))

	_, enables, _ := fc.writes()
	assert.Equal(t, []bool{false}, enables)

	_, enabled, fresh = w.Take()
	assert.True(t, fresh)
	assert.False(t, enabled)
}

// TestChargerWriterHoldEnds guards that the loadpoint raises again after the hold
func TestChargerWriterHoldEnds(t *testing.T) {
	lp, fc := chargingLoadpoint(t, "lp", 16, 3)
	w := lp.Writer

	_, _, err := w.lower(time.Now().Add(-time.Second), func(float64, bool, int) (float64, bool) { return 0, true })
	require.NoError(t, err)

	require.NoError(t, w.Enable(true))
	require.NoError(t, w.MaxCurrent(16))

	currents, enables, _ := fc.writes()
	assert.Equal(t, []float64{16}, currents)
	assert.Equal(t, []bool{false, true}, enables)
}

// TestGuardHangingCharger guards that a charger that hangs on writing holds up neither the guard nor the others
func TestGuardHangingCharger(t *testing.T) {
	a, fa := chargingLoadpoint(t, "a", 16, 3)
	b, fb := chargingLoadpoint(t, "b", 16, 3)

	hang := make(chan struct{})
	defer close(hang)
	fa.mu.Lock()
	fa.hang = hang
	fa.mu.Unlock()

	g := lpGuard(t, &fakeMeter{power: 12000}, []Loadpoint{a, b})
	g.next()

	currents, _, _ := fb.writes()
	require.Len(t, currents, 1)
	assert.InDelta(t, 14.551, currents[0], 0.001, "half the excess")
}

// TestChargerWriterCapabilities guards that the writer offers the charger's capabilities: millis and phase
// switching only when the charger has them, everything else through the delegate
func TestChargerWriterCapabilities(t *testing.T) {
	plain := &struct{ api.Charger }{&fakeCharger{}}
	w := NewChargerWriter(plain)
	assert.False(t, api.HasCap[api.ChargerEx](w))
	assert.False(t, api.HasCap[api.PhaseSwitcher](w))

	fc := &fakeCharger{}
	decorated := &decoratedCharger{Caps: implement.New(), fakeCharger: fc}
	implement.Has(decorated, implement.ChargerEx(fc.MaxCurrentMillis))
	implement.Has(decorated, implement.Meter(func() (float64, error) { return 4200, nil }))

	w = NewChargerWriter(decorated)
	ex, ok := api.Cap[api.ChargerEx](w)
	require.True(t, ok)
	require.NoError(t, ex.MaxCurrentMillis(7.5))
	currents, _, _ := fc.writes()
	assert.Equal(t, []float64{7.5}, currents, "through the writer")

	m, ok := api.Cap[api.Meter](w)
	require.True(t, ok, "other capabilities through the delegate")
	p, _ := m.CurrentPower()
	assert.Equal(t, 4200.0, p)
}

type decoratedCharger struct {
	implement.Caps
	*fakeCharger
}

// TestChargerWriterConcurrentRead guards that the guard writes while the loadpoint reads the charger
func TestChargerWriterConcurrentRead(t *testing.T) {
	lp, fc := chargingLoadpoint(t, "lp", 16, 3)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 200 {
			_, _ = lp.Writer.Status()
			_, _ = lp.Writer.Enabled()
			_, _, _ = lp.Writer.Take()
		}
	}()

	g := lpGuard(t, &fakeMeter{power: 12000}, []Loadpoint{lp})
	for range 5 {
		g.next()
	}
	<-done

	currents, _, _ := fc.writes()
	assert.NotEmpty(t, currents)
}

// TestGuardLoadpointFractionalMin guards that a fractional current lowered to min current stays at min: the unit
// conversion leaves 5.999999 A, which must not switch the loadpoint off past its settle window
func TestGuardLoadpointFractionalMin(t *testing.T) {
	fc := &fakeCharger{}
	w := NewChargerWriter(fc)
	w.SetLimits(6, 3)
	require.NoError(t, w.Enable(true))
	ex, ok := api.Cap[api.ChargerEx](w)
	require.True(t, ok)
	require.NoError(t, ex.MaxCurrentMillis(10.8))
	fc.reset()

	g := lpGuard(t, &fakeMeter{power: 13500}, []Loadpoint{{Name: "lp", Title: "lp", Writer: w}})
	g.next()

	currents, enables, _ := fc.writes()
	assert.Equal(t, []float64{6}, currents)
	assert.Empty(t, enables, "not switched off")
}
