package meter

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/api/implement"
	"github.com/evcc-io/evcc/meter/measurement"
	"github.com/evcc-io/evcc/plugin"
	"github.com/evcc-io/evcc/util"
)

func init() {
	registry.AddCtx(api.Custom, NewConfigurableFromConfig)
}

// NewConfigurableFromConfig creates a new meter from config
func NewConfigurableFromConfig(ctx context.Context, other map[string]any) (api.Meter, error) {
	var cc struct {
		measurement.Energy    `mapstructure:",squash"` // energy optional
		measurement.Phases    `mapstructure:",squash"` // optional
		measurement.Dimmer    `mapstructure:",squash"` // optional
		measurement.Curtailer `mapstructure:",squash"` // optional

		// pv
		pvMaxACPowerCtx `mapstructure:",squash"`

		// battery
		batteryCapacityCtx    `mapstructure:",squash"`
		batterySocLimitsCtx   `mapstructure:",squash"`
		batteryPowerLimitsCtx `mapstructure:",squash"`
		Soc                   *plugin.Config // optional
		LimitSoc              *plugin.Config // optional
		BatteryMode           *plugin.Config // optional
		BatteryModes          []string       // optional, modes supported by batteryMode if it cannot report them itself
		BatteryPower          *plugin.Config // optional, requires batteryMode to hand control back
		BatteryPowerRefresh   time.Duration  // optional, rewrites the power setpoint this often while it holds
		BatteryPowerFallback  time.Duration  // optional, the device ends a setpoint by itself after this long, declared by the template
		BatteryPowerTimeout   time.Duration  // optional, a setpoint not confirmed by the control cycle for this long hands control back (normal), default 3 cycles, at most the fallback

		// battery load management, read by the site
		BatteryCircuit string `mapstructure:"circuit"` // optional, circuit the battery sits in
		BatteryPhases  int    `mapstructure:"phases"`  // optional, 1 or 3
	}

	if err := util.DecodeOther(other, &cc); err != nil {
		return nil, err
	}

	// default soc limits (nil-preset avoids mapstructure coercing plugin config into the default's type)
	if cc.batterySocLimitsCtx.MinSoc == nil {
		cc.batterySocLimitsCtx.MinSoc = 0
	}
	if cc.batterySocLimitsCtx.MaxSoc == nil {
		cc.batterySocLimitsCtx.MaxSoc = 100
	}

	if cc.Soc == nil && (cc.BatteryCircuit != "" || cc.BatteryPhases != 0) {
		return nil, errors.New("circuit and phases: require soc (battery)")
	}

	powerG, energyG, returnG, err := cc.Energy.Configure(ctx)
	if err != nil {
		return nil, err
	}

	m, _ := NewConfigurable(powerG)
	implement.May(m, implement.MeterEnergy(energyG))
	implement.May(m, implement.MeterReturnEnergy(returnG))

	// dim/curtail
	if err := cc.Dimmer.Implement(ctx, m); err != nil {
		return nil, err
	}
	if err := cc.Curtailer.Implement(ctx, m); err != nil {
		return nil, err
	}

	// decorate soc
	socG, err := cc.Soc.FloatGetter(ctx)
	if err != nil {
		return nil, fmt.Errorf("battery soc: %w", err)
	}

	if socG != nil {
		capacity, err := cc.batteryCapacityCtx.Decorator(ctx)
		if err != nil {
			return nil, err
		}

		socLimiter, err := cc.batterySocLimitsCtx.Decorator(ctx)
		if err != nil {
			return nil, err
		}

		powerLimiter, err := cc.batteryPowerLimitsCtx.Decorator(ctx)
		if err != nil {
			return nil, err
		}

		implement.Has(m, implement.Battery(socG))
		implement.May(m, implement.BatteryCapacity(capacity))
		implement.May(m, implement.BatterySocLimiter(socLimiter))
		implement.May(m, implement.BatteryPowerLimiter(powerLimiter))

		// limitSoc expresses normal/holddischarge/charge through the reserve soc (holddischarge uses the live soc),
		// batteryMode switches the device's operating mode. Configured together the limit is written first.
		// a mode ends a power setpoint
		// one write lock per meter: a mode and a setpoint, each a sequence of registers on some devices, never
		// interleave, also not with the refresh and the hand back of the leases running in their own goroutines
		var (
			refresher *batteryPowerRefresher
			modeLease *batteryLease[api.BatteryMode]
			writeMu   sync.Mutex
		)

		var limitController func(api.BatteryMode) error
		if cc.LimitSoc != nil {
			limitSocS, err := cc.LimitSoc.FloatSetter(ctx, "limitSoc")
			if err != nil {
				return nil, fmt.Errorf("battery limit soc: %w", err)
			}

			if limitController, err = cc.batterySocLimitsCtx.LimitController(ctx, socG, limitSocS); err != nil {
				return nil, err
			}
		}

		// the device's setpoint, written under the write lock only
		var setPower func(float64) error
		if cc.BatteryPower != nil {
			if powerLimiter == nil {
				return nil, errors.New("battery power: requires maxchargepower and maxdischargepower")
			}

			if setPower, err = cc.BatteryPower.FloatSetter(ctx, "batteryPower"); err != nil {
				return nil, fmt.Errorf("battery power: %w", err)
			}
		} else if cc.BatteryPowerRefresh > 0 || cc.BatteryPowerTimeout > 0 || cc.BatteryPowerFallback > 0 {
			return nil, errors.New("battery power refresh/timeout/fallback: requires batterypower")
		}

		// writeMode writes a mode, called under the write lock. Without a mode register a battery with a setpoint has
		// no normal of its own: every mode it offers is a 0 W setpoint, a soc limit comes on top.
		var (
			writeMode func(api.BatteryMode) error
			modes     func() []api.BatteryMode
		)

		switch {
		case cc.BatteryMode != nil:
			modeS, keys, err := cc.BatteryMode.IntSetterKeys(ctx, "batteryMode")
			if err != nil {
				return nil, fmt.Errorf("battery mode: %w", err)
			}

			// the keys the setter switches on are the modes the battery supports,
			// a setter that cannot report them must declare its modes
			var mm []api.BatteryMode
			if keys != nil {
				mm = batteryModes(keys)
			} else if mm, err = declaredBatteryModes(cc.BatteryModes); err != nil {
				return nil, fmt.Errorf("battery modes: %w", err)
			}

			if len(mm) == 0 {
				return nil, errors.New("battery mode: no supported modes, add batteryModes")
			}
			modes = implement.BatteryModes(mm...)

			writeMode = func(mode api.BatteryMode) error {
				if limitController != nil && slices.Contains(batteryModesSocLimit(), mode) {
					if err := limitController(mode); err != nil {
						return err
					}
				}
				return modeS(int64(mode))
			}

		case setPower != nil:
			modes = batteryModesSetpointOnly
			writeMode = func(mode api.BatteryMode) error {
				if err := setPower(0); err != nil {
					return err
				}
				if limitController != nil && slices.Contains(batteryModesSocLimit(), mode) {
					return limitController(mode)
				}
				return nil
			}

		case limitController != nil:
			implement.Has(m, implement.BatteryController(batteryModesSocLimit, limitController))
		}

		if writeMode != nil {
			// a battery with a setpoint is handed back to normal with 0 W first: a normal that ends no setpoint
			// leaves none behind. 0 W failing does not keep normal from being tried, both are retried.
			setMode := func(mode api.BatteryMode) error {
				writeMu.Lock()
				defer writeMu.Unlock()

				if mode == api.BatteryNormal && setPower != nil && cc.BatteryMode != nil {
					return errors.Join(setPower(0), writeMode(mode))
				}
				return writeMode(mode)
			}

			// a mode other than normal holds only while the control cycle confirms it, with the timeout of the power
			// setpoint
			timeout := cc.BatteryPowerTimeout
			if setPower == nil || timeout <= 0 {
				timeout = batteryPowerTimeoutCycles * getControlInterval()
				if cc.BatteryPowerFallback > 0 {
					timeout = min(timeout, cc.BatteryPowerFallback)
				}
			}

			modeLease = newBatteryModeLease(ctx, setMode, func() error {
				return setMode(api.BatteryNormal)
			}, timeout)

			implement.Has(m, implement.BatteryController(modes, func(mode api.BatteryMode) error {
				if refresher != nil {
					refresher.Stop()
				}
				if batteryModeLeased(mode) {
					return modeLease.Set(mode)
				}
				modeLease.Stop()
				return setMode(mode)
			}))
			implement.Has(m, implement.BatteryModeConfirmer(modeLease.Confirm))

			if setPower != nil {
				powerS := func(power float64) error {
					writeMu.Lock()
					defer writeMu.Unlock()
					return setPower(power)
				}

				// the setpoint holds only while the control cycle confirms it, then normal hands control back
				timeout, err := batteryPowerTimeout(cc.BatteryPowerTimeout, cc.BatteryPowerRefresh, cc.BatteryPowerFallback, getControlInterval())
				if err != nil {
					return nil, err
				}

				refresher = newBatteryPowerRefresher(ctx, powerS, func() error {
					return setMode(api.BatteryNormal)
				}, cc.BatteryPowerRefresh, timeout)

				// a setpoint ends a leased mode
				implement.Has(m, implement.BatteryPowerController(func(power float64) error {
					modeLease.Stop()
					return refresher.Set(power)
				}))
				implement.Has(m, implement.BatteryPowerOverrider(refresher.Override))

				// after a crash and restart the device may still hold the last setpoint: the site hands it back before
				// the first control cycle. Building the meter writes nothing, a test or command line instance must not
				// touch a device a running evcc controls.
				implement.Has(m, implement.BatteryHandBacker(refresher.HandBack))
			}
		}

		return m, nil
	}

	currentsG, voltagesG, powersG, err := cc.Phases.Configure(ctx)
	if err != nil {
		return nil, err
	}

	implement.May(m, implement.PhaseCurrents(currentsG))
	implement.May(m, implement.PhaseVoltages(voltagesG))
	implement.May(m, implement.PhasePowers(powersG))
	implement.May(m, implement.MaxACPowerGetter(cc.pvMaxACPowerCtx.Decorator(ctx)))

	return m, nil
}

// NewConfigurable creates a new meter
func NewConfigurable(currentPowerG func() (float64, error)) (*Meter, error) {
	m := &Meter{
		Caps:          implement.New(),
		currentPowerG: currentPowerG,
	}
	return m, nil
}

// Meter is an api.Meter implementation with configurable getters and setters.
type Meter struct {
	implement.Caps
	currentPowerG func() (float64, error)
}

// CurrentPower implements the api.Meter interface
func (m *Meter) CurrentPower() (float64, error) {
	return m.currentPowerG()
}
