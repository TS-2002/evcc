package meter

import (
	"context"
	"errors"
	"fmt"
	"slices"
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
		BatteryPower          *plugin.Config // optional, power setpoint in W, positive discharges
		BatteryGridCharge     *plugin.Config // optional, the device's own grid charging permission, with batteryPower
		BatteryTimeout        time.Duration  // optional, the device ends a held mode or setpoint by itself after this long
		BatteryRefresh        *plugin.Config // optional, rewrites a held mode on refresh instead of batteryMode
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

		switch {
		case cc.BatteryMode != nil:
			modeS, keys, err := cc.BatteryMode.IntSetterKeys(ctx, "batteryMode")
			if err != nil {
				return nil, fmt.Errorf("battery mode: %w", err)
			}

			// the keys the setter switches on are the modes the battery supports,
			// a setter that cannot report them must declare its modes
			var modes []api.BatteryMode
			if keys != nil {
				modes = batteryModes(keys)
			} else if modes, err = declaredBatteryModes(cc.BatteryModes); err != nil {
				return nil, fmt.Errorf("battery modes: %w", err)
			}

			if len(modes) == 0 {
				return nil, errors.New("battery mode: no supported modes, add batteryModes")
			}

			setMode := func(mode api.BatteryMode) error {
				if limitController != nil && slices.Contains(batteryModesSocLimit(), mode) {
					if err := limitController(mode); err != nil {
						return err
					}
				}
				return modeS(int64(mode))
			}

			// a power setpoint needs normal to hand control back, and a device fallback for when evcc stops
			var (
				setPower      func(float64) error
				setGridCharge func(bool) error
			)
			if cc.BatteryPower != nil {
				if cc.BatteryTimeout <= 0 {
					return nil, errors.New("battery power: requires batterytimeout")
				}
				if powerLimiter == nil {
					return nil, errors.New("battery power: requires maxchargepower and maxdischargepower")
				}
				if setPower, err = cc.BatteryPower.FloatSetter(ctx, "batteryPower"); err != nil {
					return nil, fmt.Errorf("battery power: %w", err)
				}
				if setGridCharge, err = cc.BatteryGridCharge.BoolSetter(ctx, "batteryGridCharge"); err != nil {
					return nil, fmt.Errorf("battery grid charge: %w", err)
				}
			} else if cc.BatteryGridCharge != nil {
				return nil, errors.New("battery grid charge: requires batterypower")
			}

			ctrl := newBatteryControl(setMode, setPower, cc.BatteryTimeout)
			ctrl.setGridCharge = setGridCharge

			if cc.BatteryRefresh != nil {
				if cc.BatteryTimeout <= 0 {
					return nil, errors.New("battery refresh: requires batterytimeout")
				}
				refreshS, err := cc.BatteryRefresh.IntSetter(ctx, "batteryMode")
				if err != nil {
					return nil, fmt.Errorf("battery refresh: %w", err)
				}
				ctrl.refreshMode = func(mode api.BatteryMode) error { return refreshS(int64(mode)) }
			}
			implement.Has(m, implement.BatteryController(implement.BatteryModes(modes...), ctrl.SetBatteryMode))
			if setPower != nil {
				implement.Has[api.BatteryPowerController](m, ctrl)
			}
			if setGridCharge != nil {
				implement.Has[api.BatteryGridChargeController](m, ctrl)
			}
			if cc.BatteryTimeout > 0 {
				implement.Has[api.BatteryRefresher](m, ctrl)
			}

		case limitController != nil:
			implement.Has(m, implement.BatteryController(batteryModesSocLimit, limitController))
		}

		if cc.BatteryMode == nil && (cc.BatteryPower != nil || cc.BatteryGridCharge != nil || cc.BatteryTimeout > 0 || cc.BatteryRefresh != nil) {
			return nil, errors.New("battery power, grid charge, timeout and refresh: require batterymode")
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
