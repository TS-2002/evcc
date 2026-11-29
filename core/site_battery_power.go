package core

import (
	"math"
	"time"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/tariff"
	"github.com/evcc-io/evcc/util/grid"
)

const (
	// shortcut: fixed time the battery needs to follow the slot budget, as for the grid peak in evcc-io/evcc#35251
	gridImportLag = time.Minute

	// a setpoint is written again when it changes by this much or when it gets this old.
	// The refresh stays well inside the device fallback (Huawei forced period: 2 minutes).
	batteryPowerDeadband = 50.0 // W
	batteryPowerRefresh  = time.Minute
)

// batteryPowerSetpoint is the last setpoint written to a battery
type batteryPowerSetpoint struct {
	power float64 // W, positive discharges
	at    time.Time
}

// powerBatteries returns the controllable batteries with a power setpoint and their summed power limits
func (site *Site) powerBatteries() (names []string, charge, discharge float64) {
	for _, dev := range site.batteryMeters {
		meter := dev.Instance()
		if !api.HasCap[api.BatteryController](meter) || !api.HasCap[api.BatteryPowerController](meter) {
			continue
		}

		names = append(names, dev.Config().Name)

		if bpl, ok := api.Cap[api.BatteryPowerLimiter](meter); ok {
			if c, d, err := bpl.GetPowerLimits(); err == nil {
				charge += c
				discharge += d
			}
		}
	}

	return names, charge, discharge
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
// batteries. The upper bound is the charge limit, lowered to the import headroom of the circuit and its parents and
// to the slot's import budget, down to discharging as far as they are exceeded. The lower bound is the discharge
// limit, raised to the export headroom of the circuit and its parents. False when a limit cannot be measured.
func (site *Site) batteryChargeBounds(chargeLimit, dischargeLimit float64) (lo, hi float64, ok bool) {
	state := site.state()

	// a failed battery power read reports 0 W, which would count as headroom
	if state.batteryFailed {
		return 0, 0, false
	}

	lo, hi = -dischargeLimit, chargeLimit

	if c := site.circuit; c != nil {
		if c.Blind() {
			return 0, 0, false
		}

		// the battery's present power as the circuit measures it, positive charges
		old := -state.battery.Power
		if !c.HasMeter() {
			old = 0
		}

		hi = c.ValidateSignedPower(old, hi)
		lo = c.ValidateSignedPower(old, lo)

		// shortcut: three-phase battery, as in the start gate of #34401. A fuse knows no direction, the discharge
		// bound is checked against the phase current as well.
		oldCurrent := grid.PowerToCurrent(old, 3)
		if current := c.ValidateSignedCurrent(oldCurrent, grid.PowerToCurrent(hi, 3)); current < grid.PowerToCurrent(hi, 3) {
			hi = grid.CurrentToPower(current, 3)
		}
		if current := c.ValidateSignedCurrent(oldCurrent, grid.PowerToCurrent(lo, 3)); current > grid.PowerToCurrent(lo, 3) {
			lo = grid.CurrentToPower(current, 3)
		}
	}

	if budget, ok := site.gridImportBudget(); ok {
		// the battery's own draw is part of the measured grid power
		hi = min(hi, budget-state.gridPower-state.battery.Power)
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

// batteryPowerShares splits the signed setpoint (positive charges) evenly over the power controlled batteries
func batteryPowerShares(names []string, total float64) map[string]float64 {
	res := make(map[string]float64, len(names))
	for _, name := range names {
		res[name] = total / float64(len(names))
	}
	return res
}

// writeBatteryPower writes a battery's setpoint (positive discharges) when it changed or got old
func (site *Site) writeBatteryPower(name string, bpc api.BatteryPowerController, power float64, now time.Time) (bool, error) {
	if site.batteryPowerWritten == nil {
		site.batteryPowerWritten = make(map[string]batteryPowerSetpoint)
	}

	if last, ok := site.batteryPowerWritten[name]; ok && math.Abs(last.power-power) < batteryPowerDeadband && now.Sub(last.at) < batteryPowerRefresh {
		return false, nil
	}

	if err := bpc.SetBatteryPower(power); err != nil {
		return false, err
	}

	site.batteryPowerWritten[name] = batteryPowerSetpoint{power: power, at: now}
	return true, nil
}
