package core

import (
	"time"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/core/types"
	"github.com/evcc-io/evcc/util/config"
)

// batteryPowerExternalTimeout ends an external power setpoint that is not set again, like the external battery mode
const batteryPowerExternalTimeout = time.Minute

// batteryPowerControl reports whether the site sets the battery's power
func (site *Site) batteryPowerControl(dev config.Device[api.Meter]) bool {
	meter := dev.Instance()
	return api.HasCap[api.BatteryPowerController](meter) && api.HasCap[api.BatteryController](meter) &&
		!site.batteryPowerExcluded[dev.Config().Name]
}

// hasBatteryPowerControl reports whether any battery takes a power setpoint
func (site *Site) hasBatteryPowerControl() bool {
	for _, dev := range site.batteryMeters {
		if site.batteryPowerControl(dev) {
			return true
		}
	}
	return false
}

// checkBatteryTimeouts excludes a battery from power control whose device falls back sooner than two control
// cycles: refreshed only in the cycle, it would fall back while evcc runs. Sites with power control hand the
// batteries back to normal in the first cycle.
func (site *Site) checkBatteryTimeouts(interval time.Duration) {
	site.Lock()
	defer site.Unlock()

	site.batteryPowerExcluded = make(map[string]bool)

	for _, dev := range site.batteryMeters {
		r, ok := api.Cap[api.BatteryRefresher](dev.Instance())
		if !ok {
			continue
		}

		if timeout := r.BatteryTimeout(); timeout < 2*interval {
			site.log.ERROR.Printf("battery %s: device timeout %v is shorter than two cycles (interval %v), power setpoint disabled", deviceTitleOrName(dev), timeout, interval)
			site.batteryPowerExcluded[dev.Config().Name] = true
		}
	}

	site.batteryPowerReleased = !site.hasBatteryPowerControl()
}

// updateBatteryPower applies the external power setpoint and reports whether it holds. Without one, after expiry,
// release or at startup, the power controlled batteries are handed back to normal once.
func (site *Site) updateBatteryPower() bool {
	site.Lock()
	power := site.batteryPowerExternal
	if power != nil && time.Since(site.batteryPowerExternalTimer) > batteryPowerExternalTimeout {
		site.log.DEBUG.Println("external battery power expired")
		site.setBatteryPowerExternal(nil)
		power = nil
	}
	site.Unlock()

	if power == nil {
		if !site.batteryPowerReleased {
			site.releaseBatteryPower()
		}
		return false
	}

	site.batteryPowerReleased = false
	site.applyBatteryPower(*power)

	return true
}

// releaseBatteryPower hands every controllable battery back to normal, retried each cycle until it succeeds
func (site *Site) releaseBatteryPower() {
	if err := site.applyBatteryMode(api.BatteryNormal); err != nil {
		site.log.ERROR.Println("battery power: release:", err)
		return
	}

	site.SetBatteryMode(api.BatteryNormal)
	site.batteryPowerReleased = true
}

// batteryPowerShare is a power controlled battery with its limits of this cycle, nil = unknown
type batteryPowerShare struct {
	dev               config.Device[api.Meter]
	charge, discharge *float64
}

// batteryPowerShares splits the setpoint (positive discharges) over the batteries by their limit in its direction,
// evenly when a limit is unknown
func batteryPowerShares(bb []batteryPowerShare, total float64) []float64 {
	res := make([]float64, len(bb))

	limit := func(b batteryPowerShare) *float64 {
		if total > 0 {
			return b.discharge
		}
		return b.charge
	}

	var sum float64
	for _, b := range bb {
		l := limit(b)
		if l == nil {
			sum = 0
			break
		}
		sum += *l
	}

	for i, b := range bb {
		if sum > 0 {
			res[i] = total * *limit(b) / sum
		} else {
			res[i] = total / float64(len(bb))
		}
	}

	return res
}

// applyBatteryPower sets the power controlled batteries, each within its limits of this cycle. A battery without
// known limits gets no setpoint. Batteries with modes only are left as they are, no mode is written while the
// setpoint holds.
func (site *Site) applyBatteryPower(total float64) {
	devices := site.state().battery.Devices

	var bb []batteryPowerShare
	for i, dev := range site.batteryMeters {
		if !site.batteryPowerControl(dev) {
			continue
		}

		var m types.Measurement
		if i < len(devices) {
			m = devices[i]
		}
		bb = append(bb, batteryPowerShare{dev: dev, charge: m.MaxChargePower, discharge: m.MaxDischargePower})
	}

	if site.batteryModeApplied == nil {
		site.batteryModeApplied = make(map[string]api.BatteryMode)
	}

	for i, share := range batteryPowerShares(bb, total) {
		b := bb[i]
		title := deviceTitleOrName(b.dev)

		if b.charge == nil || b.discharge == nil {
			site.log.ERROR.Printf("battery %s: power limits unknown, no setpoint", title)
			continue
		}

		power := min(max(share, -*b.charge), *b.discharge)
		if power != share {
			site.log.DEBUG.Printf("battery %s: setpoint %.0fW capped at %.0fW", title, share, power)
		}

		bpc, _ := api.Cap[api.BatteryPowerController](b.dev.Instance())
		if err := site.batteryPowerSetter(b.dev.Config().Name, bpc).SetBatteryPower(power); err != nil {
			site.log.ERROR.Printf("battery %s: set power: %v", title, err)
			continue
		}

		// a setpoint ends the mode, normal is written again on release
		delete(site.batteryModeApplied, b.dev.Config().Name)
		site.log.DEBUG.Printf("battery %s: setpoint %.0fW", title, power)
	}
}

// refreshBatteries rewrites the held mode or setpoint of the batteries before their device falls back. This is the
// only refresh: when the cycle stops, the devices return to their own control.
func (site *Site) refreshBatteries() {
	for _, dev := range site.batteryMeters {
		if r, ok := api.Cap[api.BatteryRefresher](dev.Instance()); ok {
			if err := site.batteryRefresher(dev.Config().Name, r).RefreshBattery(); err != nil {
				site.log.ERROR.Printf("battery %s: refresh: %v", deviceTitleOrName(dev), err)
			}
		}
	}
}
