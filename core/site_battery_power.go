package core

import (
	"math"
	"slices"
	"time"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/util/grid"
)

// a setpoint is written again when it changes by this much. Refreshing it before the device falls back is
// the meter's job, its template declares how often (batteryPowerRefresh).
const batteryPowerDeadband = 50.0 // W

// batteryPowerSetpoint is the last setpoint written to a battery
type batteryPowerSetpoint struct {
	power float64 // W, positive discharges
	at    time.Time
}

// batteryLimits are a controllable battery's power limits
type batteryLimits struct {
	name              string
	charge, discharge float64 // W, 0 = unknown
}

// controllableBatteries returns the controllable batteries with a power setpoint (power) and those with modes only
func (site *Site) controllableBatteries() (power, modeOnly []batteryLimits) {
	for _, dev := range site.batteryMeters {
		meter := dev.Instance()
		if !api.HasCap[api.BatteryController](meter) {
			continue
		}

		b := batteryLimits{name: dev.Config().Name}
		if bpl, ok := api.Cap[api.BatteryPowerLimiter](meter); ok {
			if c, d, err := bpl.GetPowerLimits(); err == nil {
				b.charge, b.discharge = c, d
			}
		}

		if api.HasCap[api.BatteryPowerController](meter) {
			power = append(power, b)
		} else {
			modeOnly = append(modeOnly, b)
		}
	}

	return power, modeOnly
}

// powerBatteries returns the controllable batteries with a power setpoint
func (site *Site) powerBatteries() []batteryLimits {
	power, _ := site.controllableBatteries()
	return power
}

// sumLimits returns the summed charge and discharge limits
func sumLimits(bb []batteryLimits) (charge, discharge float64) {
	for _, b := range bb {
		charge += b.charge
		discharge += b.discharge
	}
	return charge, discharge
}

// batteriesPower returns the measured power of the named batteries (positive discharges), the total battery power
// when the cycle has no measurement per device
func (site *Site) batteriesPower(bb []batteryLimits) float64 {
	state := site.state()
	if len(state.battery.Devices) != len(site.batteryMeters) {
		return state.battery.Power
	}

	var res float64
	for i, dev := range site.batteryMeters {
		if slices.ContainsFunc(bb, func(b batteryLimits) bool { return b.name == dev.Config().Name }) {
			res += state.battery.Devices[i].Power
		}
	}
	return res
}

// batteryChargeBounds returns the signed grid charge power range (positive charges) of the power controlled
// batteries, whose measured power is own (positive discharges). The upper bound is the charge limit, lowered to the
// import headroom of the battery circuit and its parents, down to discharging as far as it is exceeded. The root
// circuit's import limit includes the grid import limit and its slot budget, there is no budget path of its own. The
// lower bound is the discharge limit, raised to the export headroom of the circuit and its parents. False when a
// limit cannot be measured.
func (site *Site) batteryChargeBounds(chargeLimit, dischargeLimit, own float64) (lo, hi float64, ok bool) {
	state := site.state()

	// a failed battery power read reports 0 W, which would count as headroom
	if state.batteryFailed {
		return 0, 0, false
	}

	lo, hi = -dischargeLimit, chargeLimit

	if c := site.batteryCircuit(); c != nil {
		// a blind circuit allows no increase, which caps charging but not feeding: every circuit of the chain must see
		if circuitBlind(c) {
			return 0, 0, false
		}

		// the batteries' present power as the circuit measures it, positive charges. A configured battery circuit has
		// a meter, its parents measure the battery through it.
		old := -own
		if !c.HasMeter() {
			old = 0
		}

		hi = c.ValidateSignedPower(old, hi)
		lo = c.ValidateSignedPower(old, lo)

		// a fuse knows no direction, the discharge bound is checked against the phase current as well
		phases := site.batteryPhaseCount()
		oldCurrent := grid.PowerToCurrent(old, phases)
		if current := c.ValidateSignedCurrent(oldCurrent, grid.PowerToCurrent(hi, phases)); current < grid.PowerToCurrent(hi, phases) {
			hi = grid.CurrentToPower(current, phases)
		}
		if current := c.ValidateSignedCurrent(oldCurrent, grid.PowerToCurrent(lo, phases)); current > grid.PowerToCurrent(lo, phases) {
			lo = grid.CurrentToPower(current, phases)
		}
	}

	hi = max(hi, -dischargeLimit)
	lo = min(max(lo, -dischargeLimit), hi)

	return lo, hi, true
}

// externalChargeTarget returns the signed charge power (positive charges) for an external setpoint (positive
// discharges): the setpoint within the battery's power limits and within the load managed bounds, so it never
// charges more than the import side allows, discharges further when that is exceeded and never discharges more
// than the export side allows
func externalChargeTarget(setpoint, lo, hi, chargeLimit, dischargeLimit float64) float64 {
	requested := min(max(-setpoint, -dischargeLimit), chargeLimit)
	return min(max(requested, lo), hi)
}

// batteryPowerShares splits the signed setpoint (positive charges) over the power controlled batteries by their
// limits: charging by the charge limits, discharging by the discharge limits. A share never exceeds its battery's
// limit, so the total is reached unless it exceeds the summed limits. Evenly when no limit is known.
func batteryPowerShares(bb []batteryLimits, total float64) map[string]float64 {
	res := make(map[string]float64, len(bb))
	if len(bb) == 0 {
		return res
	}

	limit := func(b batteryLimits) float64 {
		if total < 0 {
			return b.discharge
		}
		return b.charge
	}

	var sum float64
	for _, b := range bb {
		sum += limit(b)
	}

	for _, b := range bb {
		if sum > 0 {
			res[b.name] = total * limit(b) / sum
		} else {
			res[b.name] = total / float64(len(bb))
		}
	}

	return res
}

// writeBatteryPower writes a battery's setpoint (positive discharges) when it changed
func (site *Site) writeBatteryPower(name string, bpc api.BatteryPowerController, power float64, now time.Time) (bool, error) {
	if site.batteryPowerWritten == nil {
		site.batteryPowerWritten = make(map[string]batteryPowerSetpoint)
	}

	// within the deadband the cycle confirms the held setpoint, the meter does not write it again. Without
	// confirmation the setpoint expires in the meter (batterypowertimeout) and the battery falls back to normal.
	if last, ok := site.batteryPowerWritten[name]; ok && math.Abs(last.power-power) < batteryPowerDeadband {
		return false, bpc.SetBatteryPower(last.power)
	}

	if err := bpc.SetBatteryPower(power); err != nil {
		return false, err
	}

	site.batteryPowerWritten[name] = batteryPowerSetpoint{power: power, at: now}
	return true, nil
}
