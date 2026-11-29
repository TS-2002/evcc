package guard

import (
	"errors"
	"sync"
	"time"

	"github.com/benbjohnson/clock"
	"github.com/evcc-io/evcc/api"
)

// Direction says which load the guard lowered
type Direction int

const (
	Release Direction = iota // blind or unmeasured: the battery is released to normal
	Import                   // import over the limit: less charging, more discharging
	Export                   // export over the limit: less discharging
)

func (d Direction) String() string {
	switch d {
	case Import:
		return "import"
	case Export:
		return "export"
	default:
		return "release"
	}
}

// Intervention is what the guard did to a battery. Until it ends no write moves the battery back against the
// direction, a released battery stays normal.
type Intervention struct {
	Direction  Direction
	ChargeOnly bool     // the guard could not tell the direction of a current overload: no more discharging either
	Power      *float64 // setpoint written, positive discharges; nil = released to normal
	Until      time.Time
}

// Normal reports whether the guard released the battery to normal
func (iv Intervention) Normal() bool {
	return iv.Power == nil
}

// Bound returns the setpoint that may be written during the intervention: never more charging after an import
// intervention, never more discharging after an export intervention
func (iv Intervention) Bound(power float64) float64 {
	if iv.Power == nil {
		return power
	}
	if iv.Direction == Export {
		return min(power, *iv.Power)
	}
	return max(power, *iv.Power)
}

// Allows reports whether a battery mode may be applied during the intervention of a released battery. Normal always,
// otherwise only a mode that lowers the load in the direction the guard lowered it.
func (iv Intervention) Allows(mode api.BatteryMode) bool {
	switch {
	case iv.Power != nil || mode == api.BatteryNormal:
		return true
	case iv.Direction == Import && iv.ChargeOnly:
		// without the current's direction holding is safe, discharging may feed an export overload
		return mode == api.BatteryHoldDischarge || mode == api.BatteryHoldCharge
	case iv.Direction == Import:
		return mode == api.BatteryDischarge || mode == api.BatteryHoldCharge
	case iv.Direction == Export:
		return mode == api.BatteryCharge || mode == api.BatteryHoldDischarge || mode == api.BatteryHoldCharge
	default:
		return false
	}
}

// Writer is the one write path to a battery for the control cycle and the guard. Its lock serializes every mode and
// power write of both, so multi-register sequences never interleave, and the guard's bound is applied inside it at
// write time: a write of the cycle that raced an intervention cannot raise the battery during the hold. What either
// wrote last is what the guard lowers from.
type Writer struct {
	mu    sync.Mutex
	clock clock.Clock
	meter api.Meter

	written *float64        // last setpoint, nil = none held
	mode    api.BatteryMode // last mode, BatteryUnknown = never set
	iv      *Intervention
	fresh   bool // the cycle has not seen the intervention or a bounded write yet
}

// NewWriter creates the write path of a battery meter
func NewWriter(meter api.Meter) *Writer {
	return &Writer{clock: clock.New(), meter: meter}
}

// active returns the running intervention, nil when there is none or it ended
func (w *Writer) active() *Intervention {
	if w.iv != nil && !w.clock.Now().Before(w.iv.Until) {
		w.iv, w.fresh = nil, false
	}
	return w.iv
}

// SetBatteryMode applies a mode for the control cycle. During an intervention a mode it does not allow is written as
// normal.
func (w *Writer) SetBatteryMode(mode api.BatteryMode) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if iv := w.active(); iv != nil && !iv.Allows(mode) {
		mode, w.fresh = api.BatteryNormal, true
	}

	bc, ok := api.Cap[api.BatteryController](w.meter)
	if !ok {
		return api.ErrNotAvailable
	}

	if err := bc.SetBatteryMode(mode); err != nil {
		return err
	}

	// a mode ends a setpoint
	w.written, w.mode = nil, mode
	return nil
}

// SetBatteryPower writes a setpoint for the control cycle, bounded by a running intervention. A battery the guard
// released gets no setpoint during the hold.
func (w *Writer) SetBatteryPower(power float64) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if iv := w.active(); iv != nil {
		// released by the guard: no setpoint without its measurement, the device stays normal. Reported like an
		// expiry, the cycle enters power control anew after the hold.
		if iv.Normal() {
			w.written, w.mode, w.fresh = nil, api.BatteryNormal, true
			return api.ErrBatteryPowerExpired
		}

		if bound := iv.Bound(power); bound != power {
			power, w.fresh = bound, true
		}
	}

	bpc, ok := api.Cap[api.BatteryPowerController](w.meter)
	if !ok {
		return api.ErrNotAvailable
	}

	err := bpc.SetBatteryPower(power)
	switch {
	case err == nil:
		w.written = new(power)
	case errors.Is(err, api.ErrBatteryPowerExpired):
		// the meter handed control back
		w.written, w.mode = nil, api.BatteryNormal
	}

	return err
}

// ConfirmBatteryMode confirms the held mode for the control cycle
func (w *Writer) ConfirmBatteryMode() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	conf, ok := api.Cap[api.BatteryModeConfirmer](w.meter)
	if !ok {
		return nil
	}

	err := conf.ConfirmBatteryMode()
	if errors.Is(err, api.ErrBatteryModeExpired) {
		w.mode = api.BatteryNormal
	}
	return err
}

// Bound returns the setpoint the cycle may write now, for its reservation. The write itself is bounded again.
func (w *Writer) Bound(power float64) float64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	if iv := w.active(); iv != nil {
		return iv.Bound(power)
	}
	return power
}

// Take returns the running intervention and whether the cycle sees it, or a write it bounded, for the first time
func (w *Writer) Take() (*Intervention, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()

	iv := w.active()
	if iv == nil {
		return nil, false
	}

	res, fresh := *iv, w.fresh
	w.fresh = false
	return &res, fresh
}

// plan decides under the writer's lock what the guard writes, from what was written last: a setpoint, normal, or
// nothing
type plan func(written *float64, mode api.BatteryMode) (power *float64, release bool)

// lower writes what the plan decides and records the intervention. A setpoint goes through the override, which never
// extends the setpoint's timeout: only the cycle confirms. A battery that holds no setpoint is left alone.
func (w *Writer) lower(iv Intervention, decide plan) (Intervention, bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	power, release := decide(w.written, w.mode)
	if power == nil && !release {
		return iv, false, nil
	}

	var err error
	if power != nil {
		if o, ok := api.Cap[api.BatteryPowerOverrider](w.meter); ok {
			err = o.OverrideBatteryPower(*power)
		} else if bpc, ok := api.Cap[api.BatteryPowerController](w.meter); ok {
			err = bpc.SetBatteryPower(*power)
		}

		if errors.Is(err, api.ErrBatteryPowerExpired) {
			// expired meanwhile: the device controls itself, nothing to lower
			w.written, w.mode = nil, api.BatteryNormal
			return iv, false, nil
		}
	} else if bc, ok := api.Cap[api.BatteryController](w.meter); ok {
		err = bc.SetBatteryMode(api.BatteryNormal)
	}

	// recorded also when the write failed: the device state is unknown, the bound is the safe side
	iv.Power = power
	w.iv, w.fresh = &iv, true

	if err == nil {
		if power != nil {
			w.written = new(*power)
		} else {
			w.written, w.mode = nil, api.BatteryNormal
		}
	}

	return iv, true, err
}

// release releases the battery to normal for the guard. A battery that holds no setpoint and is normal, or was
// never set, controls itself already: it is not written, the intervention only keeps the cycle from forcing it.
func (w *Writer) release(iv Intervention) (Intervention, bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	iv.Power = nil

	if w.written == nil && (w.mode == api.BatteryNormal || w.mode == api.BatteryUnknown) {
		if cur := w.active(); cur != nil && cur.Normal() {
			cur.Until = maxTime(cur.Until, iv.Until)
			return *cur, false, nil
		}
		w.iv, w.fresh = &iv, true
		return iv, false, nil
	}

	bc, ok := api.Cap[api.BatteryController](w.meter)
	if !ok {
		return iv, false, nil
	}

	// recorded also when the write failed: the device state is unknown, normal is the safe side
	err := bc.SetBatteryMode(api.BatteryNormal)
	w.iv, w.fresh = &iv, true
	if err == nil {
		w.written, w.mode = nil, api.BatteryNormal
	}

	return iv, true, err
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// SetIntervention records an intervention without writing, as if the guard had just lowered the battery
func (w *Writer) SetIntervention(iv Intervention) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.iv, w.fresh = &iv, true
	if iv.Power != nil {
		w.written = new(*iv.Power)
	} else {
		w.written, w.mode = nil, api.BatteryNormal
	}
}
