package meter

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/benbjohnson/clock"
	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/util"
)

// batteryPowerTimeoutCycles is how many control cycles a power setpoint holds without confirmation by default
const batteryPowerTimeoutCycles = 3

var (
	controlIntervalMu sync.RWMutex
	controlInterval   = 30 * time.Second
)

// SetControlInterval sets the site's control interval, the default timeout of a battery power setpoint is
// batteryPowerTimeoutCycles of it. Set before the meters are created.
func SetControlInterval(d time.Duration) {
	if d <= 0 {
		return
	}
	controlIntervalMu.Lock()
	defer controlIntervalMu.Unlock()
	controlInterval = d
}

func getControlInterval() time.Duration {
	controlIntervalMu.RLock()
	defer controlIntervalMu.RUnlock()
	return controlInterval
}

// batteryPowerTimeout returns how long a setpoint holds without confirmation: configured, else three control cycles.
// It never exceeds the device's own fallback, the time after which the device ends a setpoint by itself (0 = never):
// a configured timeout above it is an error, the default is cut to it. Large batteries behind small fuses rely on
// a short timeout; two cycles at least keep a working cycle from expiring.
func batteryPowerTimeout(configured, refresh, fallback, interval time.Duration) (time.Duration, error) {
	if fallback > 0 && refresh >= fallback {
		return 0, fmt.Errorf("battery power refresh %v: must be shorter than the device fallback %v", refresh, fallback)
	}

	timeout := configured
	if timeout <= 0 {
		timeout = batteryPowerTimeoutCycles * interval
		if fallback > 0 {
			timeout = min(timeout, fallback)
		}
	} else if fallback > 0 && timeout > fallback {
		return 0, fmt.Errorf("battery power timeout %v: must not exceed the device fallback %v", timeout, fallback)
	}

	if timeout < 2*interval {
		return 0, fmt.Errorf("battery power timeout %v: must be at least two control cycles (interval %v)", timeout, interval)
	}

	return timeout, nil
}

// batteryLease holds a battery setpoint or forced mode only while the control cycle confirms it. The core confirms
// each cycle by setting the value again or by Confirm; an unchanged value is not written again. Without confirmation
// for the timeout it expires: the refresh stops and normal is written at once, retried each check until it succeeds.
// The device's own fallback is only the net below. A failed refresh does not extend the lease, it hands control back
// the same way. For devices that end a setpoint by themselves, the template declares how often to rewrite it
// (refresh).
type batteryLease[T comparable] struct {
	mu         sync.Mutex
	ctx        context.Context
	log        *util.Logger
	clock      clock.Clock // monotonic, a clock jump neither extends nor ends a lease
	name       string      // log prefix
	format     func(T) string
	errExpired error
	set        func(T) error
	expire     func() error // hands control back to the device (normal)
	refresh    time.Duration
	timeout    time.Duration

	cancel    func()
	active    bool // a value is held
	expired   bool // control was handed back, the next set or confirmation reports it once
	value     T
	confirmed time.Time // last set or confirmed by the control cycle
	written   time.Time // last written to the device

	onCheck func() // test only, called after each check
}

// batteryPowerRefresher keeps a battery power setpoint alive only while the control cycle confirms it
type batteryPowerRefresher = batteryLease[float64]

func newBatteryPowerRefresher(ctx context.Context, set func(float64) error, expire func() error, refresh, timeout time.Duration) *batteryPowerRefresher {
	return newBatteryLease(ctx, "battery power", func(power float64) string {
		return fmt.Sprintf("setpoint %.0fW", power)
	}, api.ErrBatteryPowerExpired, set, expire, refresh, timeout)
}

// newBatteryModeLease keeps a battery mode other than normal only while the control cycle confirms it. A device
// watchdog rewriting a forced mode would otherwise keep it while the cycle hangs, a held mode would outlive it.
func newBatteryModeLease(ctx context.Context, set func(api.BatteryMode) error, expire func() error, timeout time.Duration) *batteryLease[api.BatteryMode] {
	return newBatteryLease(ctx, "battery mode", func(mode api.BatteryMode) string {
		return "mode " + mode.String()
	}, api.ErrBatteryModeExpired, set, expire, 0, timeout)
}

func newBatteryLease[T comparable](ctx context.Context, name string, format func(T) string, errExpired error, set func(T) error, expire func() error, refresh, timeout time.Duration) *batteryLease[T] {
	return &batteryLease[T]{
		ctx:        ctx,
		log:        util.ContextLoggerWithDefault(ctx, util.NewLogger("battery")),
		clock:      clock.New(),
		name:       name,
		format:     format,
		errExpired: errExpired,
		set:        set,
		expire:     expire,
		refresh:    refresh,
		timeout:    timeout,
	}
}

// Set writes a changed value, an unchanged one only confirms it. After an expiry it writes nothing and returns the
// expiry error once, so the core enters control anew.
func (r *batteryLease[T]) Set(value T) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.expired {
		r.expired = false
		return r.errExpired
	}

	if r.active && value == r.value {
		r.confirmed = r.clock.Now()
		return nil
	}

	r.stop()

	// a failed write leaves the device in an unknown state: not held, the next check hands control back unless the
	// next cycle writes a value first
	err := r.set(value)
	now := r.clock.Now()
	r.active, r.value, r.confirmed, r.written = err == nil, value, now, now

	ctx, cancel := context.WithCancel(r.ctx)
	r.cancel = cancel

	go r.run(ctx, value, r.clock.Ticker(r.checkInterval()))

	return err
}

// Override writes a held value without confirming it: a write by someone else than the control cycle, the fast guard,
// never extends the lease. Without a held value it writes nothing and returns the expiry error, the device controls
// itself.
func (r *batteryLease[T]) Override(value T) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if !r.active {
		return r.errExpired
	}

	if value == r.value {
		return nil
	}

	if err := r.set(value); err != nil {
		// unknown device state: hand control back like a failed refresh
		r.log.ERROR.Printf("%s override: %v, handing control back", r.name, err)
		r.handBack()
		return err
	}

	r.value, r.written = value, r.clock.Now()

	// the check loop rewrites the held value
	r.stop()
	ctx, cancel := context.WithCancel(r.ctx)
	r.cancel = cancel
	go r.run(ctx, value, r.clock.Ticker(r.checkInterval()))

	return nil
}

// Confirm confirms the held value without writing it. After an expiry it returns the expiry error once, the core
// sets the value anew.
func (r *batteryLease[T]) Confirm() error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.expired {
		r.expired = false
		return r.errExpired
	}

	if r.active {
		r.confirmed = r.clock.Now()
	}

	return nil
}

// checkInterval is how often the confirmation is checked: four times per timeout, more often if the refresh is
// shorter, so an expired lease is caught at most a quarter of the timeout late
func (r *batteryLease[T]) checkInterval() time.Duration {
	if r.refresh > 0 && r.refresh < r.timeout/4 {
		return r.refresh
	}
	return r.timeout / 4
}

// run checks the confirmation and rewrites the value when the device needs it
func (r *batteryLease[T]) run(ctx context.Context, value T, tick *clock.Ticker) {
	defer tick.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}

		r.check(ctx, value)

		if r.onCheck != nil {
			r.onCheck()
		}
	}
}

// check runs under the lock on purpose: after Stop no write in flight may land behind the mode, and normal never
// races a new value. Stop waits for at most one write, bounded by the device's own timeout, without backoff.
func (r *batteryLease[T]) check(ctx context.Context, value T) {
	r.mu.Lock()
	defer r.mu.Unlock()

	// a new value or a mode may have stopped us while we waited for the lock
	if ctx.Err() != nil {
		return
	}

	if since := r.clock.Since(r.confirmed); r.active && since > r.timeout {
		r.log.WARN.Printf("%s: %s not confirmed for %v, handing control back", r.name, r.format(value), since.Truncate(time.Second))
		r.handBack()
	}

	// rewrite early rather than late: the next check may come after the device fell back
	if r.active && r.refresh > 0 && r.clock.Since(r.written)+r.checkInterval() > r.refresh {
		if err := r.set(value); err != nil {
			// a failed refresh never extends the lease
			r.log.ERROR.Printf("%s refresh: %v, handing control back", r.name, err)
			r.handBack()
		} else {
			r.written = r.clock.Now()
		}
	}

	if r.active {
		return
	}

	// retried each check until the device is back on normal, the device's own fallback is the net below
	if err := r.expire(); err != nil {
		r.log.ERROR.Printf("%s: hand control back: %v", r.name, err)
		return
	}

	r.stop()
}

// HandBack hands control back to the device now, without a held value: at start the device may still hold the
// last setpoint of a previous run. A failure is retried each check until it succeeds or a new value is set.
func (r *batteryLease[T]) HandBack() {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.stop()
	r.active, r.expired = false, false

	err := r.expire()
	if err == nil {
		return
	}
	r.log.ERROR.Printf("%s: hand control back: %v", r.name, err)

	ctx, cancel := context.WithCancel(r.ctx)
	r.cancel = cancel
	go r.run(ctx, r.value, r.clock.Ticker(r.checkInterval()))
}

// handBack ends the held value, the next set or confirmation of the core reports the expiry
func (r *batteryLease[T]) handBack() {
	r.active = false
	r.expired = true
}

// Stop ends the lease, another mode or setpoint takes over
func (r *batteryLease[T]) Stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.active, r.expired = false, false
	r.stop()
}

func (r *batteryLease[T]) stop() {
	if r.cancel != nil {
		r.cancel()
		r.cancel = nil
	}
}

// batteryModeLeased reports whether a mode holds only while the control cycle confirms it: every mode but normal,
// in which the device controls itself
func batteryModeLeased(mode api.BatteryMode) bool {
	return mode != api.BatteryNormal && mode != api.BatteryUnknown
}
