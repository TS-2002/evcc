package core

import (
	"math"
	"slices"
	"time"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/tariff"
	"github.com/evcc-io/evcc/util/grid"
)

const (
	// shortcut: fixed time the battery needs to follow the slot budget, as for the grid peak in evcc-io/evcc#35251
	gridImportLag = time.Minute

	// a setpoint is written again when it changes by this much. Refreshing it before the device falls back is
	// the meter's job, its template declares how often (batteryPowerRefresh).
	batteryPowerDeadband = 50.0 // W
)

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

// importBudget returns the grid import power allowed for the rest of the slot so that the slot average
// stays at the limit, never above the limit and never below zero (evcc-io/evcc#35251). Energy is the slot's
// import in kWh. The slot energy counts import only, an exhausted slot asks for zero import, not for export.
func importBudget(limit, energy float64, elapsed time.Duration) float64 {
	// floor the time left, the battery needs it to follow
	remaining := max(tariff.SlotDuration-elapsed, gridImportLag)
	budget := (limit*tariff.SlotDuration.Hours() - energy*1e3) / remaining.Hours()

	// the budget only lowers the limit, export does not pay back import
	return min(limit, max(budget, 0))
}

// gridImportBudget returns the grid import allowed now by the grid import limit, false without limit
func (site *Site) gridImportBudget() (float64, bool) {
	limit := site.GetGridImportLimit()
	if limit <= 0 {
		return 0, false
	}

	if c, ok := site.collectors[site.Meters.GridMeterRef]; ok {
		if energy, elapsed, ok := c.SlotEnergy(); ok {
			return importBudget(limit, energy, elapsed), true
		}
	}

	return limit, true
}

// batteryChargeBounds returns the signed grid charge power range (positive charges) of the power controlled
// batteries, whose measured power is own (positive discharges). The upper bound is the charge limit, lowered to the
// import headroom of the battery circuit and its parents and to the slot's import budget, down to discharging as far
// as they are exceeded. The lower bound is the discharge limit, raised to the export headroom of the circuit and its
// parents. False when a limit cannot be measured.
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

	if budget, ok := site.gridImportBudget(); ok {
		// the batteries' own draw is part of the measured grid power
		hi = min(hi, budget-state.gridPower-own)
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
