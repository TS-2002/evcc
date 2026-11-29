package meter

import (
	"context"
	"sync"
	"time"

	"github.com/evcc-io/evcc/util"
)

// batteryPowerRefresher writes a battery power setpoint again and again until the battery mode is set, for devices
// that fall back to their own control when a setpoint is not renewed. The template declares how often, the core
// writes a setpoint only when it changes.
type batteryPowerRefresher struct {
	mu     sync.Mutex
	ctx    context.Context
	log    *util.Logger
	set    func(float64) error
	every  time.Duration
	cancel func()
}

func newBatteryPowerRefresher(ctx context.Context, set func(float64) error, every time.Duration) *batteryPowerRefresher {
	return &batteryPowerRefresher{
		ctx:   ctx,
		log:   util.ContextLoggerWithDefault(ctx, util.NewLogger("battery")),
		set:   set,
		every: every,
	}
}

// SetBatteryPower writes the setpoint and keeps writing it
func (r *batteryPowerRefresher) SetBatteryPower(power float64) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.stop()

	if err := r.set(power); err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(r.ctx)
	r.cancel = cancel

	go func() {
		tick := time.NewTicker(r.every)
		defer tick.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				// the write runs under the lock on purpose: after Stop no refresh in flight may write the old
				// setpoint behind the mode. Stop waits for at most one write (Modbus timeout).
				r.mu.Lock()
				// a new setpoint or a mode may have stopped us while we waited for the lock
				if ctx.Err() == nil {
					if err := r.set(power); err != nil {
						r.log.ERROR.Printf("battery power refresh: %v", err)
					}
				}
				r.mu.Unlock()
			}
		}
	}()

	return nil
}

// Stop ends the refresh, a battery mode takes over
func (r *batteryPowerRefresher) Stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stop()
}

func (r *batteryPowerRefresher) stop() {
	if r.cancel != nil {
		r.cancel()
		r.cancel = nil
	}
}
