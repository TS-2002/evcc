package guard

import (
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/benbjohnson/clock"
	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/api/implement"
)

// ErrHeld is returned to a loadpoint write that would raise a charger during the guard's hold: switching on or to
// more phases. Nothing was written.
var ErrHeld = errors.New("held by the guard")

// ChargerIntervention is what the guard did to a loadpoint. Until it ends no write raises the loadpoint above it.
type ChargerIntervention struct {
	Current float64 // highest current in A per phase, 0 = switched off
	Until   time.Time
}

// Off reports whether the guard switched the loadpoint off
func (iv ChargerIntervention) Off() bool {
	return iv.Current <= 0
}

// ChargerWriter is the one write path to a charger for the loadpoint and the guard. Its lock serializes every current
// and enable write of both, and the guard's ceiling is applied inside it at write time: a loadpoint write that raced
// an intervention cannot raise the charger during the hold. Everything else reaches the charger unchanged.
type ChargerWriter struct {
	implement.Caps
	mu      sync.Mutex
	clock   clock.Clock
	charger api.Charger

	current    float64 // last offered current in A, 0 = none
	enabled    *bool   // last written enable, nil = unknown
	phases     atomic.Int32
	minCurrent atomic.Uint64 // float64 bits, reported by the loadpoint

	iv    *ChargerIntervention
	fresh bool // the loadpoint has not seen the intervention or a bounded write yet
}

var (
	_ api.Charger   = (*ChargerWriter)(nil)
	_ api.Delegator = (*ChargerWriter)(nil)
)

// NewChargerWriter wraps a charger. Capabilities other than the writes are looked up on the charger itself.
func NewChargerWriter(charger api.Charger) *ChargerWriter {
	w := &ChargerWriter{Caps: implement.New(), clock: clock.New(), charger: charger}

	if ex, ok := api.Cap[api.ChargerEx](charger); ok {
		implement.Has(w, implement.ChargerEx(func(current float64) error {
			return w.setCurrent(current, ex.MaxCurrentMillis)
		}))
	}

	// switching to more phases raises the power at the same current
	if ps, ok := api.Cap[api.PhaseSwitcher](charger); ok {
		implement.Has(w, implement.PhaseSwitcher(func(phases int) error {
			return w.switchPhases(phases, ps.Phases1p3p)
		}))
	}

	return w
}

// Delegate returns the wrapped charger for all other capabilities
func (w *ChargerWriter) Delegate() any {
	return w.charger
}

// Status reads the charger
func (w *ChargerWriter) Status() (api.ChargeStatus, error) {
	return w.charger.Status()
}

// Enabled reads the charger
func (w *ChargerWriter) Enabled() (bool, error) {
	return w.charger.Enabled()
}

func (w *ChargerWriter) active() *ChargerIntervention {
	if w.iv != nil && !w.clock.Now().Before(w.iv.Until) {
		w.iv, w.fresh = nil, false
	}
	return w.iv
}

// Enable switches the charger for the loadpoint. Switched off by the guard it is not switched on during the hold.
func (w *ChargerWriter) Enable(enable bool) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if iv := w.active(); enable && iv != nil && iv.Off() {
		w.fresh = true
		return ErrHeld
	}

	if err := w.charger.Enable(enable); err != nil {
		return err
	}

	w.enabled = new(enable)
	return nil
}

// MaxCurrent sets the current for the loadpoint, bounded by a running intervention
func (w *ChargerWriter) MaxCurrent(current int64) error {
	return w.setCurrent(float64(current), func(c float64) error {
		return w.charger.MaxCurrent(int64(c))
	})
}

func (w *ChargerWriter) setCurrent(current float64, set func(float64) error) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if iv := w.active(); iv != nil {
		switch {
		case iv.Off():
			// switched off: the current is written again when the loadpoint may switch on
			w.fresh = true
			return ErrHeld
		case current > iv.Current:
			current, w.fresh = iv.Current, true
		}
	}

	if err := set(current); err != nil {
		return err
	}

	w.current = current
	return nil
}

func (w *ChargerWriter) switchPhases(phases int, set func(int) error) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if iv := w.active(); iv != nil && phases > int(w.phases.Load()) {
		w.fresh = true
		return ErrHeld
	}

	if err := set(phases); err != nil {
		return err
	}

	w.phases.Store(int32(phases))
	return nil
}

// SetLimits tells the guard the loadpoint's min current and the phases it charges with
func (w *ChargerWriter) SetLimits(minCurrent float64, phases int) {
	w.minCurrent.Store(math.Float64bits(minCurrent))
	if phases > 0 {
		w.phases.Store(int32(phases))
	}
}

// Bound returns the current the loadpoint may offer now, 0 when the guard switched it off
func (w *ChargerWriter) Bound(current float64) float64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	if iv := w.active(); iv != nil {
		return min(current, iv.Current)
	}
	return current
}

func (w *ChargerWriter) min() float64 {
	if v := math.Float64frombits(w.minCurrent.Load()); v > 0 {
		return v
	}
	return 6
}

// Take returns what the loadpoint must take over when the guard wrote or bounded a write since the last call: the
// offered current and the enable state
func (w *ChargerWriter) Take() (current float64, enabled bool, fresh bool) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.active()
	if !w.fresh {
		return 0, false, false
	}
	w.fresh = false

	enabled = w.enabled == nil || *w.enabled
	if iv := w.iv; iv != nil && iv.Off() {
		enabled = false
	}
	return w.current, enabled, true
}

// chargerPlan decides under the writer's lock what the guard writes, from what was offered last: a lower current or
// off, nothing when ok is false
type chargerPlan func(current float64, enabled bool, phases int) (target float64, ok bool)

// lower writes what the plan decides and records the intervention: a lower current, never below the min current,
// or off when the plan says 0. A loadpoint that is off or offers nothing is left alone.
func (w *ChargerWriter) lower(until time.Time, decide chargerPlan) (ChargerIntervention, bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	enabled := w.enabled == nil || *w.enabled
	if !enabled || w.current <= 0 {
		return ChargerIntervention{}, false, nil
	}

	phases := int(w.phases.Load())
	if phases == 0 {
		phases = 3
	}

	target, ok := decide(w.current, enabled, phases)
	if !ok || target >= w.current {
		return ChargerIntervention{}, false, nil
	}

	iv := ChargerIntervention{Current: target, Until: until}

	var err error
	if target <= 0 {
		iv.Current = 0
		if err = w.charger.Enable(false); err == nil {
			w.enabled = new(false)
		}
	} else {
		// a rest of the unit conversion never switches off
		target = max(target, w.min())
		iv.Current = target
		if target >= w.current {
			return ChargerIntervention{}, false, nil
		}

		if ex, ok := api.Cap[api.ChargerEx](w.charger); ok {
			err = ex.MaxCurrentMillis(target)
		} else {
			err = w.charger.MaxCurrent(int64(target))
		}
		if err == nil {
			w.current = target
		}
	}

	// recorded also when the write failed: the device state is unknown, the ceiling is the safe side
	w.iv, w.fresh = &iv, true

	return iv, true, err
}

// offered returns the power the loadpoint can draw at most from what was offered last, for the guard's share. It
// never blocks: a write in flight holds the lock, the loadpoint then counts with what it offered before.
func (w *ChargerWriter) offered() (current float64, phases int, ok bool) {
	if !w.mu.TryLock() {
		return 0, 0, false
	}
	defer w.mu.Unlock()

	if w.enabled != nil && !*w.enabled || w.current <= 0 {
		return 0, 0, false
	}

	phases = int(w.phases.Load())
	if phases == 0 {
		phases = 3
	}
	return w.current, phases, true
}

// SetIntervention records an intervention without writing, as if the guard had just lowered the loadpoint
func (w *ChargerWriter) SetIntervention(iv ChargerIntervention) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.iv, w.fresh = &iv, true
	if iv.Off() {
		w.enabled = new(false)
	} else {
		w.current = iv.Current
	}
}
