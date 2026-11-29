package core

import (
	"github.com/evcc-io/evcc/api"
)

// batteryOverrideExitCycles is how many cycles the discharge lock holds after its trigger ended and how many cycles
// without discharge end the peak cover, so neither flaps with mode and setpoint lease
const batteryOverrideExitCycles = 3

// updateBatteryPowerOverride decides whether the power controlled batteries run in power control outside grid
// charging this cycle and sets their target. It returns the battery mode to apply to the site and the batteries
// without power setpoint. Prev is the upper bound computed in the previous cycle.
//
// Discharge lock (N14): where upstream holds the battery so it does not discharge into vehicles, power controlled
// batteries cover the house load the grid would supply otherwise instead. Batteries with modes only cannot limit
// their discharge to it and hold as upstream. Blind, all hold.
//
// Peak cover: with a grid import limit, power controlled batteries in normal operation discharge the import over the
// limit and return to normal after three cycles without discharge.
func (site *Site) updateBatteryPowerOverride(batteryMode api.BatteryMode, ext, prev *float64, chargePower float64) api.BatteryMode {
	site.batteryPowerOverride = false

	lockPrev := site.batteryLockPrev
	site.batteryLockPrev = nil

	lock := site.dischargeLock()
	if !lock {
		site.batteryLockCycles = 0
	}

	power := site.powerBatteries()
	if len(power) == 0 {
		site.batteryPeakCover = false
		return batteryMode
	}

	if lock {
		site.batteryPeakCover = false

		// the lock continues after its trigger ended, the site mode stays hold
		hold := batteryMode
		if !site.batteryLockRequested {
			hold = api.BatteryHoldDischarge
			if site.batteryMode == api.BatteryHoldDischarge {
				hold = api.BatteryUnknown
			}
		}

		if target, ok := site.dischargeLockTarget(power, chargePower, lockPrev); ok {
			site.batteryPowerTarget = &target
			site.batteryPowerOverride = true
		} else {
			// blind under the lock: hold, normal would discharge into the vehicle (H4)
			site.log.DEBUG.Println("battery mode: no valid measurement under discharge lock, holding")
		}

		return hold
	}

	// after a restart the site mode is unknown until something else is required, that is normal operation as well
	normal := batteryMode == api.BatteryNormal || batteryMode == api.BatteryUnknown && !batteryModeModified(site.batteryMode)
	if !normal || ext != nil || !site.peakCoverEntered() {
		site.batteryPeakCover = false
		return batteryMode
	}

	target, ok := site.peakCoverTarget(power, prev)
	if !ok {
		site.log.DEBUG.Println("battery mode: no valid measurement for peak cover, releasing to normal")
		site.batteryPeakCover = false
		return batteryMode
	}

	if target < -batteryPowerDeadband {
		site.batteryPeakIdle = 0
	} else if site.batteryPeakIdle++; site.batteryPeakIdle >= batteryOverrideExitCycles {
		site.log.DEBUG.Println("battery mode: import back under the grid import limit, releasing to normal")
		site.batteryPeakCover = false
		return batteryMode
	}

	site.batteryPowerTarget = &target
	site.batteryPowerOverride = true

	return batteryMode
}

// dischargeLock reports whether the discharge lock holds this cycle: required, or within three cycles after its
// trigger ended while nothing else is required (H5)
func (site *Site) dischargeLock() bool {
	if site.batteryLockRequested {
		site.batteryLockCycles = batteryOverrideExitCycles
		return true
	}

	if site.batteryLockCycles > 0 && site.batteryModeReleased {
		site.batteryLockCycles--
		return true
	}

	return false
}

// dischargeLockTarget returns the signed charge power (positive charges) under the discharge lock: discharging the
// house load the grid would supply otherwise, max(0, grid + battery - loadpoints), within the discharge limit and the
// export and current bounds. It equals homePower - pv, but needs no pv value and uses this cycle's measurement.
// Rise only when two cycles agree, fall at once. False when blind.
func (site *Site) dischargeLockTarget(power []batteryLimits, chargePower float64, prev *float64) (float64, bool) {
	state := site.state()
	if !site.metersValid || state.batteryFailed {
		return 0, false
	}

	charge, discharge := sumLimits(power)
	lo, _, ok := site.batteryChargeBounds(charge, discharge, site.batteriesPower(power))
	if !ok {
		return 0, false
	}

	// a negative rest is a measurement offset, it is not hidden before the comparison with the last cycle
	house := state.gridPower + state.battery.Power - chargePower
	site.batteryLockPrev = new(house)
	if prev != nil {
		house = min(house, *prev)
	}

	house = max(house, 0)
	if discharge > 0 {
		house = min(house, discharge)
	}

	return max(-house, lo), true
}

// peakCoverEntered reports whether the peak cover runs: entered when the root circuit imports over the grid import
// limit, ended without grid import limit
func (site *Site) peakCoverEntered() bool {
	if _, ok := site.activeGridImportLimit(); !ok || site.circuit == nil {
		if site.batteryPeakCover {
			site.log.DEBUG.Println("battery mode: no grid import limit, peak cover ends")
		}
		return false
	}

	if !site.batteryPeakCover {
		if limit := site.circuit.ImportLimit(); limit <= 0 || site.circuit.GetChargePower() <= limit {
			return false
		}

		site.log.DEBUG.Printf("battery mode: import %.0fW over the grid import limit %.0fW, covering the peak", site.circuit.GetChargePower(), site.circuit.ImportLimit())
		site.batteryPeakCover, site.batteryPeakIdle = true, 0
	}

	return true
}

// peakCoverTarget returns the signed charge power (positive charges) covering the import over the grid import limit:
// the upper bound of load management, never charging from the grid, at least the lower bound. Rise only when two
// cycles agree, fall at once. False when blind.
func (site *Site) peakCoverTarget(power []batteryLimits, prev *float64) (float64, bool) {
	if !site.metersValid {
		return 0, false
	}

	charge, discharge := sumLimits(power)
	lo, hi, ok := site.batteryChargeBounds(charge, discharge, site.batteriesPower(power))
	if !ok {
		return 0, false
	}

	site.batteryPowerPrev = new(hi)
	if prev != nil {
		hi = min(hi, *prev)
	}

	return max(min(hi, 0), lo), true
}
