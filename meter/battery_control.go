package meter

import (
	"math"
	"sync"
	"time"

	"github.com/benbjohnson/clock"
	"github.com/evcc-io/evcc/api"
)

// batteryControl is the write path of a battery meter's mode and power setpoint. It serializes both, a mode and a
// setpoint are register sequences on some devices, and keeps what was written last so the control cycle can rewrite
// it before the device's own fallback (timeout) ends it. It runs no timer of its own.
type batteryControl struct {
	mu       sync.Mutex
	clock    clock.Clock
	setMode  func(api.BatteryMode) error
	setPower func(float64) error // nil without power setpoint
	// the device's grid charging permission, nil without; the control cycle writes it on change only
	setGridCharge func(bool) error
	// rewrites a held mode on refresh, nil = the mode is written again in full
	refreshMode func(api.BatteryMode) error
	timeout       time.Duration // the device ends a held mode or setpoint by itself after this long, 0 = never

	mode    api.BatteryMode // last mode written, unknown = none or unknown device state
	power   *float64        // last setpoint written, nil = none
	written time.Time
}

var (
	_ api.BatteryPowerController      = (*batteryControl)(nil)
	_ api.BatteryGridChargeController = (*batteryControl)(nil)
)

func newBatteryControl(setMode func(api.BatteryMode) error, setPower func(float64) error, timeout time.Duration) *batteryControl {
	return &batteryControl{
		clock:    clock.New(),
		setMode:  setMode,
		setPower: setPower,
		timeout:  timeout,
	}
}

// SetBatteryMode writes the mode, it ends a setpoint
func (b *batteryControl) SetBatteryMode(mode api.BatteryMode) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.power = nil
	if err := b.setMode(mode); err != nil {
		b.mode = api.BatteryUnknown
		return err
	}

	b.mode, b.written = mode, b.clock.Now()
	return nil
}

// SetBatteryPower writes a changed setpoint, an unchanged one is left to the refresh. Setpoints are compared in whole
// watts, as devices take them.
func (b *batteryControl) SetBatteryPower(power float64) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.power != nil && math.Round(*b.power) == math.Round(power) {
		return nil
	}

	b.mode = api.BatteryUnknown
	if err := b.setPower(power); err != nil {
		// unknown device state: the next setpoint is written again
		b.power = nil
		return err
	}

	b.power, b.written = &power, b.clock.Now()
	return nil
}

// SetBatteryGridCharge writes the device's grid charging permission
func (b *batteryControl) SetBatteryGridCharge(enable bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.setGridCharge(enable)
}

// BatteryTimeout returns the device's own fallback
func (b *batteryControl) BatteryTimeout() time.Duration {
	return b.timeout
}

// RefreshBattery rewrites a held setpoint or mode other than normal once a quarter of the device timeout has passed
// since the last write. Called once per control cycle of at most half the timeout, the device never falls back
// while the cycle runs.
func (b *batteryControl) RefreshBattery() error {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.timeout <= 0 || b.clock.Since(b.written) < b.timeout/4 {
		return nil
	}

	var err error
	switch {
	case b.power != nil:
		err = b.setPower(*b.power)
	case b.mode != api.BatteryUnknown && b.mode != api.BatteryNormal && b.refreshMode != nil:
		err = b.refreshMode(b.mode)
	case b.mode != api.BatteryUnknown && b.mode != api.BatteryNormal:
		err = b.setMode(b.mode)
	default:
		return nil
	}

	// a failed refresh keeps the held value, the next cycle retries before the device falls back
	if err == nil {
		b.written = b.clock.Now()
	}

	return err
}
