package circuit

import (
	"errors"
	"strconv"
	"time"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/util"
)

// GuardConfig configures the fast guard of a circuit. It runs beside the control cycle, reads only the circuit meter
// and lowers the load of the circuit's devices when the measurement exceeds a limit by more than the margin. It never
// raises a load, raising is the control cycle's job.
type GuardConfig struct {
	Margin        float64       // acts only above limit × (1 + margin)
	Interval      time.Duration // how often the circuit meter is read
	DeviceTimeout time.Duration // per read or write of a device, no retries
	Timeout       time.Duration // without a measurement for this long the guard is blind and releases the batteries
	Hold          time.Duration // after an intervention the control cycle raises the device again only after this
	Band          bool          // also act within the margin when the control cycle hangs or the overload lasts for hold
}

// DefaultGuardConfig returns the guard defaults
func DefaultGuardConfig() GuardConfig {
	return GuardConfig{
		Margin:        0.10,
		Interval:      5 * time.Second,
		DeviceTimeout: 1500 * time.Millisecond,
		Timeout:       10 * time.Second,
		Hold:          time.Minute,
	}
}

// guardConfig decodes the guard setting: unset or true means on with defaults when the circuit has a meter, false
// means off, a map overrides single settings. Without a meter the guard cannot measure and stays off.
func guardConfig(other any, hasMeter bool) (*GuardConfig, error) {
	cfg := DefaultGuardConfig()

	switch v := other.(type) {
	case nil:
	case bool:
		if !v {
			return nil, nil
		}
	case string:
		on, err := strconv.ParseBool(v)
		if err != nil {
			return nil, err
		}
		if !on {
			return nil, nil
		}
	case map[string]any:
		if err := util.DecodeOther(v, &cfg); err != nil {
			return nil, err
		}
	default:
		return nil, errors.New("must be true, false or its settings")
	}

	if !hasMeter {
		return nil, nil
	}

	// a margin of 10 meant as percent would switch the guard off silently
	switch {
	case cfg.Margin < 0 || cfg.Margin > 0.5:
		return nil, errors.New("margin must be between 0 and 0.5 (a share, 0.1 = 10 %)")
	case cfg.Interval <= 0:
		return nil, errors.New("interval must be positive")
	case cfg.DeviceTimeout <= 0 || cfg.DeviceTimeout >= cfg.Interval:
		return nil, errors.New("devicetimeout must be positive and shorter than the interval")
	case cfg.Timeout < 2*cfg.Interval:
		return nil, errors.New("timeout must be at least two intervals")
	case cfg.Hold < cfg.Interval:
		return nil, errors.New("hold must be at least one interval")
	}

	return &cfg, nil
}

// Guard returns the guard settings, false when the guard is off
func (c *Circuit) Guard() (GuardConfig, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.guard == nil {
		return GuardConfig{}, false
	}
	return *c.guard, true
}

// SetGuard sets the guard settings, nil turns it off. A circuit without meter has no guard.
func (c *Circuit) SetGuard(cfg *GuardConfig) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.meter == nil {
		cfg = nil
	}
	c.guard = cfg
}

// GuardMeter returns the meter the guard reads, nil without meter
func (c *Circuit) GuardMeter() api.Meter {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.meter
}

// GuardLimits returns the limits the guard protects without calling a device: the configured ones, a dynamic limit as
// the control cycle read it last
func (c *Circuit) GuardLimits() (maxPower, maxCurrent, maxExport float64) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	maxPower, maxCurrent = c.maxPower, c.maxCurrent
	if c.getMaxPower != nil && c.lastMaxPower != nil {
		maxPower = *c.lastMaxPower
	}
	if c.getMaxCurrent != nil && c.lastMaxCurrent != nil {
		maxCurrent = *c.lastMaxCurrent
	}

	return maxPower, maxCurrent, c.maxExportPower
}
