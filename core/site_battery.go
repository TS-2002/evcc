package core

import (
	"errors"
	"slices"
	"time"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/core/keys"
	"github.com/evcc-io/evcc/core/loadpoint"
	"github.com/evcc-io/evcc/core/types"
	"github.com/evcc-io/evcc/hems/hems"
	"github.com/evcc-io/evcc/util/config"
	"github.com/evcc-io/evcc/util/grid"
)

func batteryModeModified(mode api.BatteryMode) bool {
	return mode != api.BatteryUnknown && mode != api.BatteryNormal
}

func (site *Site) batteryConfigured() bool {
	return len(site.batteryMeters) > 0
}

func (site *Site) hasBatteryControl() bool {
	for _, dev := range site.batteryMeters {
		meter := dev.Instance()

		if api.HasCap[api.BatteryController](meter) {
			return true
		}
	}

	return false
}

// setBatteryMode sets the battery mode
func (site *Site) setBatteryMode(batMode api.BatteryMode) {
	site.batteryMode = batMode
	site.publish(keys.BatteryMode, batMode)
}

// SetBatteryMode sets the battery mode
func (site *Site) SetBatteryMode(batMode api.BatteryMode) {
	site.Lock()
	defer site.Unlock()

	site.log.DEBUG.Println("set battery mode:", batMode)

	if site.batteryMode != batMode {
		site.setBatteryMode(batMode)
	}

	if site.batteryModeExternal == api.BatteryUnknown {
		site.batteryModeExternalTimer = time.Time{}
	}
}

// fromTo reports whether the battery is entering, holding or leaving mode m:
// either m is requested, or nothing is requested and the battery is already in m.
func (site *Site) fromTo(requested, m api.BatteryMode) bool {
	return requested == m || requested == api.BatteryUnknown && site.batteryMode == m
}

// recordBatteryDischarge records the measured discharge of the controllable batteries in their circuit, in any mode:
// it relieves the import limit for loadpoints, never the fuse, any battery can stop the next moment (T4). An
// unreadable battery counts with its discharge limit, without known limit with the discharge measured last.
func (site *Site) recordBatteryDischarge() {
	c := site.batteryCircuit()
	if c == nil {
		return
	}

	power, modeOnly := site.controllableBatteries()
	bb := slices.Concat(power, modeOnly)
	if len(bb) == 0 {
		return
	}

	var discharge float64
	if state := site.state(); state.batteryFailed {
		// a failed read reports 0 W
		var unknown bool
		for _, b := range bb {
			discharge += b.discharge
			unknown = unknown || b.discharge <= 0
		}

		if unknown {
			if site.batteryDischargeLast == 0 {
				site.log.WARN.Println("battery: discharge unknown, no discharge limit and no measurement, counted as 0 W against the fuse")
			}
			discharge = max(discharge, site.batteryDischargeLast)
		}
	} else {
		discharge = max(0, site.batteriesPower(bb))
		site.batteryDischargeLast = discharge
	}

	if discharge > 0 {
		c.SetBatteryDischarge(discharge, grid.PowerToCurrent(discharge, site.batteryPhaseCount()))
	}
}

// updateBatteryMode applies the required battery mode. Charge power is the loadpoints' power of this cycle.
func (site *Site) updateBatteryMode(batteryGridChargeActive, batteryGridDischargeActive bool, rate api.Rate, chargePower float64) {
	site.recordBatteryDischarge()

	batteryMode := site.requiredBatteryMode(batteryGridChargeActive, batteryGridDischargeActive, rate)

	// grid charging no longer requested, forget the last load management stop
	if !site.fromTo(batteryMode, api.BatteryCharge) {
		site.batteryChargeStopPower = 0
		site.batteryModeOnlyStopped = false
	}

	// an external power setpoint runs in charge mode, discharging when positive
	ext := site.GetBatteryPowerExternal()
	extDischarge := site.fromTo(batteryMode, api.BatteryCharge) && ext != nil && *ext > 0

	// put battery into holddischarge mode when charging is active and HEMS dimmed; a discharge setpoint lowers
	// consumption and stays
	if dimmed := hems.Dimmed(site.hems); site.fromTo(batteryMode, api.BatteryCharge) && !extDischarge && dimmed != nil && *dimmed {
		site.log.DEBUG.Println("battery mode: HEMS dimmed")
		batteryMode = api.BatteryHoldDischarge
	}

	// stop discharging to grid when HEMS curtailed production, but keep self-consumption
	if curtailed := hems.Curtailed(site.hems); (site.fromTo(batteryMode, api.BatteryDischarge) || extDischarge) && curtailed != nil && *curtailed {
		site.log.DEBUG.Println("battery mode: HEMS curtailed")
		batteryMode = api.BatteryNormal
	}

	// load management: power controlled batteries charge with exactly the headroom of the circuit, whose import
	// limit includes the grid import limit and its slot budget, down to 0 W and to discharging when it is exceeded. An
	// external power setpoint is followed as far as that limit allows. Without a valid measurement they are
	// released to normal, the device controls itself again. Batteries without a setpoint keep the start/stop
	// gate, released to normal instead of holddischarge. Mixed with power controlled batteries they pass the gate
	// first and the power controlled ones take the rest; an external setpoint holds them, they cannot follow it.
	site.batteryPowerTarget = nil
	site.batteryModeOnlyMode = api.BatteryUnknown
	prev := site.batteryPowerPrev
	site.batteryPowerPrev = nil

	// outside grid charging power controlled batteries cover the house load under the discharge lock and the import
	// over the grid import limit (N14). Leaving that re-applies the site mode to them.
	override := site.batteryPowerOverride
	batteryMode = site.updateBatteryPowerOverride(batteryMode, ext, prev, chargePower)
	if override && !site.batteryPowerOverride && batteryMode == api.BatteryUnknown {
		batteryMode = site.batteryMode
	}

	if site.fromTo(batteryMode, api.BatteryCharge) {
		power, modeOnly := site.controllableBatteries()

		switch {
		case len(power) == 0:
			if site.batteryChargeExceedsCircuit(modeOnly, site.batteryMode == api.BatteryCharge, 0) {
				batteryMode = api.BatteryNormal
			}

		case len(modeOnly) > 0 && ext != nil:
			site.batteryModeOnlyMode = api.BatteryHoldDischarge

		case len(modeOnly) > 0:
			// the power controlled batteries give up their charging for them, they take the rest afterwards
			charging := site.batteryMode == api.BatteryCharge && !site.batteryModeOnlyStopped
			yield := site.batteryChargeMeasured(site.batteriesPower(power))
			site.batteryModeOnlyStopped = site.batteryChargeExceedsCircuit(modeOnly, charging, yield)

			// per device, a stop or a hold of them alone leaves the site mode in charge. Stopped they hold: in
			// self-consumption they would discharge into the grid charging of the power controlled batteries.
			site.batteryModeOnlyMode = api.BatteryCharge
			if site.batteryModeOnlyStopped {
				site.batteryModeOnlyMode = api.BatteryHoldDischarge
			}
		}

		// while a battery with modes charges, the power controlled ones charge less but never discharge into it.
		// Overload beyond what they give up stops the battery with modes instead.
		modeCharging := site.batteryModeOnlyMode == api.BatteryCharge
		for _, b := range modeOnly {
			modeCharging = modeCharging || site.batteryModeApplied[b.name] == api.BatteryCharge
		}

		if len(power) > 0 {
			charge, discharge := sumLimits(power)

			if lo, hi, ok := site.batteryChargeBounds(charge, discharge, site.batteriesPower(power)); ok && site.metersValid {
				site.batteryPowerPrev = new(hi)

				// grid and battery are not read at the same instant. Rise only when two cycles agree, fall at
				// once: noise never adds headroom, and what caution leaves unused the slot budget catches up.
				if prev != nil {
					hi = min(hi, *prev)
				}
				if modeCharging && len(modeOnly) > 0 {
					lo, hi = max(lo, 0), max(hi, 0)
				}
				lo = min(lo, hi)

				// applyBatteryMode reserves what is written
				target := hi
				if ext != nil {
					target = externalChargeTarget(*ext, lo, hi, charge, discharge)
				}

				site.batteryPowerTarget = &target
			} else {
				site.log.DEBUG.Println("battery mode: no valid measurement for grid charging, releasing to normal")
				batteryMode = api.BatteryNormal
			}
		}
	}

	// NOTE: applyBatteryMode is always called when charge or discharge mode is active to
	// validate max soc / min soc reserve, and while a mode other than normal is held to confirm it
	if modeChanged := batteryMode != api.BatteryUnknown; modeChanged || site.batteryMode == api.BatteryCharge || site.batteryMode == api.BatteryDischarge || site.batteryPowerOverride || site.batteryModeHeld() {
		if err := site.applyBatteryMode(batteryMode); err == nil {
			if modeChanged {
				site.SetBatteryMode(batteryMode)
			}
		} else {
			site.log.ERROR.Println("battery mode:", err)
		}
	}
}

// batteryChargeMeasured returns the charge power of a battery that the circuit measures already: a metered circuit
// measures the present charging, a meterless one sums loadpoints only
func (site *Site) batteryChargeMeasured(power float64) float64 {
	if c := site.batteryCircuit(); c == nil || !c.HasMeter() {
		return 0
	}
	return max(0, -power)
}

// reserveBatteryCharge reserves the charge increase of a battery whose charge setpoint was raised, so loadpoints
// regulated later in the cycle are offered only the rest. Reserved is what the battery is set to over what it is
// measured to take, not what was requested: a battery held at its soc bound reserves nothing, and a battery that
// does not follow its setpoint reserves only in the cycle the setpoint rises.
func (site *Site) reserveBatteryCharge(share, step float64, m types.Measurement) {
	c := site.batteryCircuit()
	if c == nil {
		return
	}

	if increase := min(share-site.batteryChargeMeasured(m.Power), step); increase > 0 {
		c.Reserve(increase, grid.PowerToCurrent(increase, site.batteryPhaseCount()))
	}
}

// requiredBatteryMode determines required battery mode based on grid charge/discharge and rate
func (site *Site) requiredBatteryMode(batteryGridChargeActive, batteryGridDischargeActive bool, rate api.Rate) api.BatteryMode {
	var res api.BatteryMode
	site.batteryLockRequested, site.batteryModeReleased = false, false
	batMode := site.GetBatteryMode()
	extMode := site.GetBatteryModeExternal()

	var extModeReset bool
	if extMode == api.BatteryUnknown {
		site.Lock()
		extModeReset = !site.batteryModeExternalTimer.IsZero()
		site.Unlock()
	}

	keepUnlessModified := func(s api.BatteryMode) api.BatteryMode {
		return map[bool]api.BatteryMode{false: s, true: api.BatteryUnknown}[batMode == s]
	}

	switch {
	case !site.batteryConfigured():
		res = api.BatteryUnknown
	case extModeReset:
		// require normal mode to leave external control
		res = api.BatteryNormal
	case extMode != api.BatteryUnknown:
		// require external mode only once
		if extMode != batMode {
			res = extMode
		}
	case site.Automatic() && site.unmodelledCharging(rate):
		// the suggestion ignores loads the optimizer cannot model as storage;
		// grid charging cannot drain the battery into them, so only charge passes
		if mode, ok := site.batterySuggestionMode(); ok && mode == api.BatteryCharge {
			res = keepUnlessModified(mode)
		} else {
			res = keepUnlessModified(api.BatteryHoldDischarge)
		}
	case site.Automatic():
		// optimizer decides, replacing grid charge limit and discharge control
		if mode, ok := site.batterySuggestionMode(); ok {
			res = keepUnlessModified(mode)
		} else if batteryModeModified(batMode) {
			// no suggestion: release the battery
			res = api.BatteryNormal
		}
	case batteryGridChargeActive:
		// independent limits (buy vs feed-in rate) can both be active at once;
		// charge wins to avoid buying and immediately selling
		if batteryGridDischargeActive && batMode != api.BatteryCharge {
			site.log.WARN.Println("battery mode: grid charge and grid discharge both active, charge takes priority")
		}
		res = keepUnlessModified(api.BatteryCharge)
	case site.dischargeControlActive(rate) || (batteryGridDischargeActive && site.evFastChargingActive()):
		// holddischarge wins over feed-in discharge; fast charging holds even without
		// batteryDischargeControl, selling while an EV fast-charges is worse. Power controlled batteries cover the
		// house load instead (N14).
		res = keepUnlessModified(api.BatteryHoldDischarge)
		site.batteryLockRequested = true
	case batteryGridDischargeActive:
		res = keepUnlessModified(api.BatteryDischarge)
	case batteryModeModified(batMode):
		res = api.BatteryNormal
		site.batteryModeReleased = true
	default:
		site.batteryModeReleased = true
	}

	return res
}

// unmodelledCharging reports a loadpoint charging at full power that the battery
// suggestion does not account for: a heater, a vehicle without capacity or session
// energy limit (see optimizerRequest), or min soc charging while only the
// battery is automatic. Like dischargeControlActive this includes charging on the
// smart cost limit, which is what keeps such a loadpoint running at cheap prices.
func (site *Site) unmodelledCharging(rate api.Rate) bool {
	for _, lp := range site.activeLoadpoints() {
		if lp.optimizerControlled() || lp.fixedDemandModelled() {
			continue
		}

		if lp.GetStatus() == api.StatusC && (site.smartCostActive(lp, rate) || lp.IsFastChargingActive()) {
			return true
		}
	}

	return false
}

// batterySuggestionMode returns the optimizer's mode for the first controllable battery.
// TODO apply per battery once the site tracks more than a single battery mode
func (site *Site) batterySuggestionMode() (api.BatteryMode, bool) {
	for _, dev := range site.batteryMeters {
		if dev == nil {
			continue
		}

		s := site.suggestion(batteryKey(dev.Config().Name), site.GetBatteryMode().String())
		if s == nil {
			continue
		}

		mode, err := api.BatteryModeString(s.Action)
		if err != nil {
			// unknown action, release the battery
			site.log.DEBUG.Printf("battery %s: cannot apply suggestion %s", deviceTitleOrName(dev), s.Action)
			return api.BatteryNormal, true
		}

		return mode, true
	}

	return api.BatteryUnknown, false
}

// batteryChargeExceedsCircuit reports whether grid charging of the batteries without power setpoint exceeds the
// limits of the battery circuit and its parents: starting needs headroom for their charge limits (or the charge power
// at the last stop), charging stops when over limit. Charging tells whether they are charging already, yield is the
// measured charging (W) that power controlled batteries give up for them.
func (site *Site) batteryChargeExceedsCircuit(bb []batteryLimits, charging bool, yield float64) bool {
	c := site.batteryCircuit()

	phases := site.batteryPhaseCount()
	yieldCurrent := grid.PowerToCurrent(yield, phases)

	// a meterless circuit sums loadpoints only, stopping the battery would not reduce its load
	if over, ok := circuitOverLimit(c, yield, yieldCurrent); ok {
		// restarting needs headroom for at least this power (charging is negative), keep the last one when idle
		if charge := -site.batteriesPower(bb); charging && charge > 0 {
			site.batteryChargeStopPower = charge
		}
		site.log.DEBUG.Printf("battery mode: circuit %s over limit (%.0fW/%.0fW, %.3gA/%.3gA), no charging, stopped at %.0fW",
			over.GetTitle(), over.GetChargePower(), over.ImportLimit(), over.GetMaxPhaseCurrent(), over.GetMaxCurrent(), site.batteryChargeStopPower)
		return true
	}

	if charging {
		return false
	}

	power := batteryMaxChargePower(bb)
	if power == 0 {
		power = site.batteryChargeStopPower
	}
	if power == 0 {
		return false
	}

	if c == nil {
		return false
	}

	if need := max(0, power-yield); c.ValidatePower(0, need) < need {
		site.log.DEBUG.Printf("battery mode: circuit headroom < %.0fW, don't start charging", need)
		return true
	}

	current := grid.PowerToCurrent(power, phases)
	if need := max(0, current-yieldCurrent); c.ValidateCurrent(0, need) < need {
		site.log.DEBUG.Printf("battery mode: circuit headroom < %.3gA, don't start charging", need)
		return true
	}

	// the start is granted: loadpoints regulated later in this cycle must not be offered the same headroom
	c.Reserve(power, current)

	return false
}

// batteryMaxChargePower returns the summed charge power limit of the batteries, 0 if any is unknown
func batteryMaxChargePower(bb []batteryLimits) float64 {
	var res float64
	for _, b := range bb {
		if b.charge <= 0 {
			return 0
		}
		res += b.charge
	}
	return res
}

// batterySocLimitReached reports whether the battery has reached the soc bound
// that should stop the requested mode: the max soc when charging, or the min
// soc reserve when discharging to grid. A configured limit of 0 disables the
// respective check (max is also disabled at 100). Soc and limits come from the
// cycle's measurement so the device is not read again.
func (site *Site) batterySocLimitReached(dev config.Device[api.Meter], m types.Measurement, discharge bool) (bool, error) {
	if _, ok := api.Cap[api.BatterySocLimiter](dev.Instance()); !ok {
		return false, nil
	}

	if m.Soc == nil || m.MinSoc == nil || m.MaxSoc == nil {
		return false, errors.New("battery soc or soc limits not available")
	}

	soc, minSoc, maxSoc := *m.Soc, *m.MinSoc, *m.MaxSoc

	if discharge {
		if minSoc > 0 && soc <= minSoc {
			site.log.DEBUG.Printf("battery %s: reserve soc reached (%.0f <= %.0f)", deviceTitleOrName(dev), soc, minSoc)
			return true, nil
		}
		return false, nil
	}

	if maxSoc > 0 && maxSoc < 100 && soc >= maxSoc {
		site.log.DEBUG.Printf("battery %s: limit soc reached (%.0f >= %.0f)", deviceTitleOrName(dev), soc, maxSoc)
		return true, nil
	}

	return false, nil
}

// batteryModeFallbacks lists the modes applied instead of an unsupported mode, most to least aligned with its intent
var batteryModeFallbacks = map[api.BatteryMode][]api.BatteryMode{
	api.BatteryCharge:        {api.BatteryHoldDischarge, api.BatteryNormal}, // keep the energy while grid power is cheap
	api.BatteryDischarge:     {api.BatteryHoldCharge, api.BatteryNormal},    // don't store pv, feed the house instead
	api.BatteryHoldDischarge: {api.BatteryNormal},
	api.BatteryHoldCharge:    {api.BatteryNormal},
}

// supportedBatteryMode returns the requested mode if supported, otherwise the first supported fallback or unknown
func supportedBatteryMode(supported []api.BatteryMode, mode api.BatteryMode) api.BatteryMode {
	for _, m := range append([]api.BatteryMode{mode}, batteryModeFallbacks[mode]...) {
		if slices.Contains(supported, m) {
			return m
		}
	}
	return api.BatteryUnknown
}

// applyBatteryMode applies the mode to each battery.
//
// A battery that reached the soc bound of the requested mode is held instead:
// the max soc when charging, the min soc reserve when discharging to grid. This
// is decided per device, so one battery reaching its bound does not force the
// others into holddischarge. The power target is split over the power controlled
// batteries not held, so the others take over the share of a held one.
func (site *Site) applyBatteryMode(mode api.BatteryMode) error {
	fromToCharge := site.fromTo(mode, api.BatteryCharge)
	fromToDischarge := site.fromTo(mode, api.BatteryDischarge)

	if site.batteryModeApplied == nil {
		site.batteryModeApplied = make(map[string]api.BatteryMode)
	}

	// the guard's interventions bound what the cycle writes for their hold, the guard learns what was written
	interventions, guardEnded := site.guardInterventions()

	// the shutdown hands back a setpoint held under a normal site mode, it must not read the map of the cycle
	defer func() { site.batteryPowerHeld.Store(len(site.batteryPowerWritten) > 0) }()

	devices := site.state().battery.Devices
	measurement := func(i int) types.Measurement {
		if i < len(devices) {
			return devices[i]
		}
		return types.Measurement{}
	}

	// the target's direction decides the soc bound of each power controlled battery. Setpoints around 0 W count as
	// charging, noise must not flip the bound every cycle.
	target := site.batteryPowerTarget
	override := target != nil && site.batteryPowerOverride
	powerControl := target != nil && (fromToCharge || override)
	targetDischarge := powerControl && *target < -batteryPowerDeadband

	limits := make(map[string]batteryLimits)
	if powerControl {
		for _, b := range site.powerBatteries() {
			limits[b.name] = b
		}
	}

	// per-device mode so one battery reaching its soc bound does not affect the others
	modes := make([]api.BatteryMode, len(site.batteryMeters))
	var active []batteryLimits

	for i, dev := range site.batteryMeters {
		if !api.HasCap[api.BatteryController](dev.Instance()) {
			continue
		}

		b, isPower := limits[dev.Config().Name]

		// released by the guard: no power control for its hold
		iv := interventions[dev.Config().Name]
		if iv != nil && iv.Normal() {
			isPower = false
		}

		deviceMode := mode

		// the guard's intervention ended: the site mode applies anew, the guard changed the device behind it
		if deviceMode == api.BatteryUnknown && guardEnded[dev.Config().Name] {
			deviceMode = site.batteryMode
		}

		// power control outside grid charging, the site mode applies to the batteries without power setpoint
		if isPower && override {
			deviceMode = api.BatteryCharge
		}

		// batteries without power setpoint mixed with power controlled ones, see updateBatteryMode
		if !isPower && fromToCharge && site.batteryModeOnlyMode != api.BatteryUnknown {
			deviceMode = site.batteryModeOnlyMode
		}

		// released by the guard: only a mode that lowers the load in its direction, else normal
		if iv != nil && !iv.Allows(deviceMode) {
			deviceMode = api.BatteryNormal
		}

		// hold at the soc bound of the requested mode (max soc for charge, min soc reserve for grid discharge)
		if (fromToCharge || fromToDischarge || isPower && override) && deviceMode != api.BatteryHoldDischarge && deviceMode != api.BatteryNormal {
			discharge := fromToDischarge
			if isPower {
				discharge = targetDischarge
			}

			hold, err := site.batterySocLimitReached(dev, measurement(i), discharge)
			if err != nil && !errors.Is(err, api.ErrNotAvailable) {
				return err
			}
			if hold {
				deviceMode = api.BatteryHoldDischarge
			}
		}

		modes[i] = deviceMode
		if isPower && deviceMode != api.BatteryHoldDischarge {
			active = append(active, b)
		}
	}

	var shares map[string]float64
	if powerControl {
		total := *target
		if charge, discharge := sumLimits(active); total > 0 && charge > 0 {
			total = min(total, charge)
		} else if total < 0 && discharge > 0 {
			total = max(total, -discharge)
		}
		shares = batteryPowerShares(active, total)
	}

	for i, dev := range site.batteryMeters {
		meter := dev.Instance()

		batCtrl, ok := api.Cap[api.BatteryController](meter)
		if !ok {
			continue
		}

		name := dev.Config().Name
		deviceMode := modes[i]

		// grid charging with a power setpoint, also while the mode is unchanged: written on change, the meter
		// refreshes it before the device falls back
		if share, ok := shares[name]; ok {
			if bpc, ok := api.Cap[api.BatteryPowerController](meter); ok {
				// entering power control: normal ends a running mode watchdog and restores the device's power caps
				if site.batteryModeApplied[name] != api.BatteryCharge {
					if err := site.batteryModeSetter(name, batCtrl).SetBatteryMode(api.BatteryNormal); err != nil && !errors.Is(err, api.ErrNotAvailable) {
						return err
					}
					delete(site.batteryPowerWritten, name)
				}

				// the guard's setpoint is a bound for its hold: no more charging after an import, no more discharging
				// after an export intervention. The writer bounds the write itself again, an intervention may land
				// in between.
				if w, ok := site.batteryWriters[name]; ok {
					share = -w.Bound(-share)
				}

				// charge setpoint before this cycle, none when entering power control
				previous, hasPrevious := site.batteryPowerWritten[name]

				written, err := site.writeBatteryPower(name, site.batteryPowerSetter(name, bpc), -share, time.Now())
				if err != nil {
					// the device's state is unknown: the next cycle enters power control anew, normal first,
					// then the setpoint with its whole charge reserved
					delete(site.batteryPowerWritten, name)
					delete(site.batteryModeApplied, name)

					switch {
					case errors.Is(err, api.ErrBatteryPowerExpired):
						site.log.WARN.Printf("battery %s: power setpoint expired, entering power control anew", deviceTitleOrName(dev))
					case !errors.Is(err, api.ErrNotAvailable):
						return err
					}
					continue
				}

				site.batteryModeApplied[name] = api.BatteryCharge

				// like a loadpoint, the battery counts with what is measured; only the cycle that raises the
				// charge setpoint reserves the step the meter cannot show yet
				if written && (!hasPrevious || share > -previous.power) {
					// a raise reserves its step only, entering power control the whole charge not measured yet
					step := share
					if hasPrevious {
						step = share + previous.power
					}

					site.reserveBatteryCharge(share, step, measurement(i))
				}

				if written {
					site.log.DEBUG.Printf("set battery %s power: %.0fW", deviceTitleOrName(dev), -share)
				}
				continue
			}
		}

		// the mode applied before stays, a leased one is confirmed below
		if deviceMode == api.BatteryUnknown {
			if deviceMode = site.batteryModeApplied[name]; !batteryModeLeased(deviceMode) {
				continue
			}
		}

		// an unsupported mode falls back to the closest supported one instead of leaving the battery in the mode applied before
		applyMode := supportedBatteryMode(batCtrl.BatteryModes(), deviceMode)
		if applyMode == api.BatteryUnknown {
			continue
		}

		// don't re-apply the mode the battery is already in. A leased mode is confirmed instead, it holds only while
		// the cycle confirms it; expired, it is applied anew.
		if applyMode == site.batteryModeApplied[name] {
			conf, ok := api.Cap[api.BatteryModeConfirmer](meter)
			if !ok || !batteryModeLeased(applyMode) {
				continue
			}

			err := site.batteryModeConfirmer(name, conf).ConfirmBatteryMode()
			if err == nil {
				continue
			}
			if !errors.Is(err, api.ErrBatteryModeExpired) {
				return err
			}

			site.log.WARN.Printf("battery %s: mode %s expired, applying anew", deviceTitleOrName(dev), applyMode)
		}

		if applyMode != deviceMode {
			site.log.WARN.Printf("battery %s does not support mode %s, using %s", deviceTitleOrName(dev), deviceMode, applyMode)
		}
		deviceMode = applyMode

		if err := site.batteryModeSetter(name, batCtrl).SetBatteryMode(deviceMode); err != nil {
			if !errors.Is(err, api.ErrNotAvailable) {
				return err
			}
			continue
		}

		site.batteryModeApplied[name] = deviceMode
		site.log.DEBUG.Printf("set battery %s mode: %s", deviceTitleOrName(dev), deviceMode)
	}

	return nil
}

func (site *Site) tariffRates(usage api.TariffUsage) (api.Rates, error) {
	tariff := site.GetTariff(usage)
	if tariff == nil || tariff.Type() == api.TariffTypePriceStatic {
		return nil, nil
	}

	return tariff.Rates()
}

// smartCostActive reports whether the loadpoint charges on its smart cost limit.
// The limit only acts in smart mode (see Loadpoint.Update), other modes ignore it.
func (site *Site) smartCostActive(lp loadpoint.API, rate api.Rate) bool {
	if lp.GetMode() != api.ModeSmart {
		return false
	}
	limit := lp.GetSmartCostLimit()
	return limit != nil && !rate.IsZero() && rate.Value <= *limit
}

func (site *Site) batteryGridChargeActive(rate api.Rate) bool {
	limit := site.GetBatteryGridChargeLimit()
	return limit != nil && !rate.IsZero() && rate.Value <= *limit
}

// batteryGridDischargeActive reports whether the feed-in rate has reached the
// grid discharge limit; the opt-in gates both this and the optimizer's planning
func (site *Site) batteryGridDischargeActive(rate api.Rate) bool {
	if !site.GetBatteryGridDischarge() {
		return false
	}

	limit := site.GetBatteryGridDischargeLimit()
	return limit != nil && !rate.IsZero() && rate.Value >= *limit
}

func (site *Site) dischargeControlActive(rate api.Rate) bool {
	if !site.GetBatteryDischargeControl() {
		return false
	}

	for _, lp := range site.activeLoadpoints() {
		smartCostActive := site.smartCostActive(lp, rate)
		if lp.GetStatus() == api.StatusC && (smartCostActive || lp.IsFastChargingActive()) {
			return true
		}
	}

	return false
}

// evFastChargingActive reports whether any loadpoint is fast charging,
// regardless of the batteryDischargeControl opt-in
func (site *Site) evFastChargingActive() bool {
	for _, lp := range site.activeLoadpoints() {
		if lp.GetStatus() == api.StatusC && lp.IsFastChargingActive() {
			return true
		}
	}

	return false
}

// batteryModeLeased reports whether a mode holds only while the cycle confirms it: every mode but normal
func batteryModeLeased(mode api.BatteryMode) bool {
	return mode != api.BatteryNormal && mode != api.BatteryUnknown
}

// batteryModeHeld reports whether the site or a battery is in a leased mode, which the cycle confirms each cycle
func (site *Site) batteryModeHeld() bool {
	if batteryModeLeased(site.batteryMode) {
		return true
	}
	for _, mode := range site.batteryModeApplied {
		if batteryModeLeased(mode) {
			return true
		}
	}
	return false
}

// shutdownHandBack reports whether the batteries are handed back at shutdown: a modified site mode, or a power
// setpoint held under a normal one. Called from the shutdown goroutine, the setpoint state comes from a flag the
// cycle sets.
func (site *Site) shutdownHandBack() bool {
	return batteryModeModified(site.GetBatteryMode()) || site.batteryPowerHeld.Load()
}

// handBackBatteries hands every battery with a power setpoint back to its device once, before the first control
// cycle: after a crash and restart a device may still hold the last setpoint. A failure is retried by the meter.
func (site *Site) handBackBatteries() {
	for _, dev := range site.batteryMeters {
		hb, ok := api.Cap[api.BatteryHandBacker](dev.Instance())
		if !ok {
			continue
		}
		if err := hb.HandBack(); err != nil {
			site.log.WARN.Printf("battery %s: hand back at start: %v, retrying", deviceTitleOrName(dev), err)
		}
	}
}
