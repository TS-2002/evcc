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

// batteryPowerRefresher keeps a battery power setpoint alive only while the control cycle confirms it. The core
// confirms each cycle by setting the setpoint again; an unchanged setpoint is not written again. Without confirmation
// for the timeout the setpoint expires: the refresh stops and normal is written at once, retried each check until it
// succeeds. The device's own fallback is only the net below. A failed refresh does not extend the setpoint, it hands
// control back the same way. For devices that end a setpoint by themselves, the template declares how often to
// rewrite it (refresh).
type batteryPowerRefresher struct {
	mu      sync.Mutex
	ctx     context.Context
	log     *util.Logger
	clock   clock.Clock // monotonic, a clock jump neither extends nor ends a setpoint
	set     func(float64) error
	expire  func() error // hands control back to the device (normal)
	refresh time.Duration
	timeout time.Duration

	cancel    func()
	active    bool // a setpoint is held
	expired   bool // control was handed back, the next setpoint reports it once
	power     float64
	confirmed time.Time // last set by the control cycle
	written   time.Time // last written to the device

	onCheck func() // test only, called after each check
}

func newBatteryPowerRefresher(ctx context.Context, set func(float64) error, expire func() error, refresh, timeout time.Duration) *batteryPowerRefresher {
	return &batteryPowerRefresher{
		ctx:     ctx,
		log:     util.ContextLoggerWithDefault(ctx, util.NewLogger("battery")),
		clock:   clock.New(),
		set:     set,
		expire:  expire,
		refresh: refresh,
		timeout: timeout,
	}
}

// SetBatteryPower writes a changed setpoint, an unchanged one only confirms it. After an expiry it writes nothing and
// returns ErrBatteryPowerExpired once, so the core enters power control anew.
func (r *batteryPowerRefresher) SetBatteryPower(power float64) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.expired {
		r.expired = false
		return api.ErrBatteryPowerExpired
	}

	if r.active && power == r.power {
		r.confirmed = r.clock.Now()
		return nil
	}

	r.stop()

	// a failed write leaves the device in an unknown state: not held, the next check hands control back unless the
	// next cycle writes a setpoint first
	err := r.set(power)
	now := r.clock.Now()
	r.active, r.power, r.confirmed, r.written = err == nil, power, now, now

	ctx, cancel := context.WithCancel(r.ctx)
	r.cancel = cancel

	go r.run(ctx, power, r.clock.Ticker(r.checkInterval()))

	return err
}

// checkInterval is how often the confirmation is checked: four times per timeout, more often if the refresh is
// shorter, so an expired setpoint is caught at most a quarter of the timeout late
func (r *batteryPowerRefresher) checkInterval() time.Duration {
	if r.refresh > 0 && r.refresh < r.timeout/4 {
		return r.refresh
	}
	return r.timeout / 4
}

// run checks the confirmation and rewrites the setpoint when the device needs it
func (r *batteryPowerRefresher) run(ctx context.Context, power float64, tick *clock.Ticker) {
	defer tick.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}

		r.check(ctx, power)

		if r.onCheck != nil {
			r.onCheck()
		}
	}
}

// check runs under the lock on purpose: after Stop no write in flight may land behind the mode, and normal never
// races a new setpoint. Stop waits for at most one write, bounded by the device's own timeout, without backoff.
func (r *batteryPowerRefresher) check(ctx context.Context, power float64) {
	r.mu.Lock()
	defer r.mu.Unlock()

	// a new setpoint or a mode may have stopped us while we waited for the lock
	if ctx.Err() != nil {
		return
	}

	if since := r.clock.Since(r.confirmed); r.active && since > r.timeout {
		r.log.WARN.Printf("battery power: setpoint %.0fW not confirmed for %v, handing control back", power, since.Truncate(time.Second))
		r.handBack()
	}

	// rewrite early rather than late: the next check may come after the device fell back
	if r.active && r.refresh > 0 && r.clock.Since(r.written)+r.checkInterval() > r.refresh {
		if err := r.set(power); err != nil {
			// a failed refresh never extends the setpoint
			r.log.ERROR.Printf("battery power refresh: %v, handing control back", err)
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
		r.log.ERROR.Printf("battery power: hand control back: %v", err)
		return
	}

	r.stop()
}

// handBack ends the held setpoint, the next setpoint of the core reports the expiry
func (r *batteryPowerRefresher) handBack() {
	r.active = false
	r.expired = true
}

// Stop ends the setpoint, a battery mode takes over
func (r *batteryPowerRefresher) Stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.active, r.expired = false, false
	r.stop()
}

func (r *batteryPowerRefresher) stop() {
	if r.cancel != nil {
		r.cancel()
		r.cancel = nil
	}
}
