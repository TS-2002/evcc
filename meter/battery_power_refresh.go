package meter

import (
	"context"
	"sync"
	"time"

	"github.com/benbjohnson/clock"
	"github.com/evcc-io/evcc/util"
)

// batteryPowerTimeoutDefault is how long a power setpoint holds without the control cycle confirming it
const batteryPowerTimeoutDefault = 2 * time.Minute

// batteryPowerRefresher keeps a battery power setpoint alive only while the control cycle confirms it. The core
// confirms each cycle by setting the setpoint again; an unchanged setpoint is not written again. Without confirmation
// for the timeout the setpoint expires: the refresh stops and the battery is set to normal, so a hanging cycle never
// keeps a battery charging or discharging. For devices that fall back to their own control when a setpoint is not
// renewed, the template declares how often to rewrite it (refresh).
type batteryPowerRefresher struct {
	mu      sync.Mutex
	ctx     context.Context
	log     *util.Logger
	clock   clock.Clock
	set     func(float64) error
	expire  func() error // hands control back to the device (normal)
	refresh time.Duration
	timeout time.Duration

	cancel    func()
	active    bool // a setpoint is held
	power     float64
	confirmed time.Time // last set by the control cycle
	written   time.Time // last written to the device

	onCheck func() // test only, called after each check
}

func newBatteryPowerRefresher(ctx context.Context, set func(float64) error, expire func() error, refresh, timeout time.Duration) *batteryPowerRefresher {
	if timeout <= 0 {
		timeout = batteryPowerTimeoutDefault
	}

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

// SetBatteryPower writes a changed setpoint, an unchanged one only confirms it
func (r *batteryPowerRefresher) SetBatteryPower(power float64) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.active && power == r.power {
		r.confirmed = r.clock.Now()
		return nil
	}

	r.stop()

	// a failed write leaves the device in an unknown state: not held, the check hands control back unless the next
	// cycle writes a setpoint first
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

		// the write runs under the lock on purpose: after Stop no refresh in flight may write the old setpoint
		// behind the mode. Stop waits for at most one write (Modbus timeout).
		r.mu.Lock()

		// a new setpoint or a mode may have stopped us while we waited for the lock
		if ctx.Err() != nil {
			r.mu.Unlock()
			return
		}

		if since := r.clock.Since(r.confirmed); r.active && since > r.timeout {
			r.log.WARN.Printf("battery power: setpoint %.0fW not confirmed for %v, handing control back", power, since.Truncate(time.Second))
			r.active = false
		}

		if !r.active {
			// retried each interval until the device is back on normal
			err := r.expire()
			if err == nil {
				r.stop()
			} else {
				r.log.ERROR.Printf("battery power: hand control back: %v", err)
			}
			r.mu.Unlock()
			r.checked()
			continue
		}

		// rewrite early rather than late: the next check may come after the device fell back
		if r.refresh > 0 && r.clock.Since(r.written)+r.checkInterval() > r.refresh {
			if err := r.set(power); err != nil {
				r.log.ERROR.Printf("battery power refresh: %v", err)
			}
			r.written = r.clock.Now()
		}

		r.mu.Unlock()
		r.checked()
	}
}

func (r *batteryPowerRefresher) checked() {
	if r.onCheck != nil {
		r.onCheck()
	}
}

// Stop ends the setpoint, a battery mode takes over
func (r *batteryPowerRefresher) Stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.active = false
	r.stop()
}

func (r *batteryPowerRefresher) stop() {
	if r.cancel != nil {
		r.cancel()
		r.cancel = nil
	}
}
