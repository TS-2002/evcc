package core

import (
	"math"
	"strings"
	"time"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/core/types"
	"github.com/evcc-io/evcc/util/config"
	"github.com/samber/lo"
	"github.com/spf13/cast"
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

// checkGridMeterPowerControl warns about the batteries under power control that share their template with the grid
// meter while the grid meter is configured without batterypowercontrol: its not available marker then reads as 0 W
// and counts as read in the cap
func (site *Site) checkGridMeterPowerControl() []string {
	if site.gridMeter == nil {
		return nil
	}

	grid := site.gridMeter.Config()
	if grid.Type != "template" || cast.ToBool(grid.Property("batterypowercontrol")) {
		return nil
	}

	var res []string
	for _, dev := range site.batteryMeters {
		bat := dev.Config()
		if site.batteryPowerControl(dev) && bat.Type == "template" &&
			strings.EqualFold(cast.ToString(bat.Property("template")), cast.ToString(grid.Property("template"))) {
			site.log.WARN.Printf("battery %s: power setpoint without batterypowercontrol on the grid meter of the same template, set it there too", deviceTitleOrName(dev))
			res = append(res, bat.Name)
		}
	}

	return res
}

// expireBatteryPowerExternal ends the external power setpoint on the first update more than a minute after the
// last call
func (site *Site) expireBatteryPowerExternal() {
	site.Lock()
	defer site.Unlock()

	if site.batteryPowerExternal != nil && time.Since(site.batteryPowerExternalTimer) > batteryPowerExternalTimeout {
		site.log.DEBUG.Println("external battery power expired")
		site.setBatteryPowerExternal(nil)
	}
}

// updateBatteryPower applies the external power setpoint and reports whether it holds. Without one, after expiry,
// release or at startup, the power controlled batteries are handed back to normal once.
func (site *Site) updateBatteryPower() bool {
	site.expireBatteryPowerExternal()
	power := site.GetBatteryPowerExternal()

	// the device's grid charging follows the switch only while the setpoint holds: enabled before the setpoint is
	// written, disabled after the handback, whose mode write makes it unknown
	if power == nil {
		site.setBatteryPowerApplied(batteryPowerCap{})
		if !site.batteryPowerReleased && !site.handBatteryPowerToMode() {
			site.releaseBatteryPower()
		}
		site.updateBatteryGridCharge(false)
		return false
	}

	site.updateBatteryGridCharge(site.GetBatteryGridCharge())

	site.batteryPowerReleased = false
	site.applyBatteryPower(*power)

	return true
}

// forgetBatteryGridCharge marks the device grid charging unknown after a battery mode was written: a mode may set it
// on some devices, the next cycle writes it again
func (site *Site) forgetBatteryGridCharge(name string) {
	site.Lock()
	delete(site.batteryGridChargeApplied, name)
	site.Unlock()
}

// updateBatteryGridCharge sets the grid charging of the batteries that have one, written on change only. Unknown at
// startup and after a failed write, it is written in the next cycle.
func (site *Site) updateBatteryGridCharge(enable bool) {
	for _, dev := range site.batteryMeters {
		gc, ok := api.Cap[api.BatteryGridChargeController](dev.Instance())
		if !ok {
			continue
		}

		name := dev.Config().Name
		val := enable && site.batteryPowerControl(dev)

		site.Lock()
		applied, known := site.batteryGridChargeApplied[name]
		site.Unlock()

		if known && applied == val {
			continue
		}

		err := gc.SetBatteryGridCharge(val)

		site.Lock()
		if site.batteryGridChargeApplied == nil {
			site.batteryGridChargeApplied = make(map[string]bool)
		}
		if err == nil {
			site.batteryGridChargeApplied[name] = val
		} else {
			delete(site.batteryGridChargeApplied, name)
		}
		site.Unlock()

		// a lasting write error is logged once, its end too
		site.Lock()
		failed := site.batteryGridChargeFailed[name]
		if site.batteryGridChargeFailed == nil {
			site.batteryGridChargeFailed = make(map[string]bool)
		}
		site.batteryGridChargeFailed[name] = err != nil
		site.Unlock()

		if err != nil {
			if !failed {
				site.log.ERROR.Printf("battery %s: grid charge: %v", deviceTitleOrName(dev), err)
			}
			continue
		}

		if failed {
			site.log.INFO.Printf("battery %s: grid charge written again", deviceTitleOrName(dev))
		}
		site.log.DEBUG.Printf("battery %s: grid charge %t", deviceTitleOrName(dev), val)
	}
}

// handBatteryPowerToMode leaves the batteries to a pending external mode, which replaces the setpoint: the mode is
// written in the same cycle instead of normal first. The site mode becomes unknown, so the external mode is written
// even if it equals the mode before the setpoint, and retried until it succeeds.
func (site *Site) handBatteryPowerToMode() bool {
	site.Lock()
	defer site.Unlock()

	if site.batteryModeExternal == api.BatteryUnknown {
		return false
	}

	site.setBatteryMode(api.BatteryUnknown)
	site.batteryPowerReleased = true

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

// reasons a setpoint is capped
const (
	batteryCapMax           = "max"           // max charge or discharge power
	batteryCapGridCharge    = "gridCharge"    // grid charging off: at most the surplus
	batteryCapGridDischarge = "gridDischarge" // grid discharging off: at most the load
	batteryCapNoMeasurement = "noMeasurement" // a switch is off and grid or battery power was not read in this cycle
)

// batteryPowerCap is the setpoint of a cycle as requested and as applied after capping, nil without one
type batteryPowerCap struct {
	requested, effective *float64
	reason               string // empty when not capped
}

// capBatteryPower caps the setpoint (positive discharges) to the max power and the grid switches. net is grid power
// plus the power of the batteries under the setpoint as measured in this cycle, the setpoint that keeps the grid at
// 0, nil when not read. Without it a direction switched off is capped at 0. Both bounds contain 0, the narrower one
// wins, max on a tie. A limit nil is unknown and does not cap.
func capBatteryPower(power float64, maxCharge, maxDischarge, net *float64, gridCharge, gridDischarge bool) (float64, string) {
	low, lowReason := math.Inf(-1), ""
	if maxCharge != nil {
		low, lowReason = -*maxCharge, batteryCapMax
	}
	if !gridCharge {
		bound, reason := 0.0, batteryCapNoMeasurement
		if net != nil {
			bound, reason = min(0, *net), batteryCapGridCharge
		}
		if bound > low {
			low, lowReason = bound, reason
		}
	}

	high, highReason := math.Inf(1), ""
	if maxDischarge != nil {
		high, highReason = *maxDischarge, batteryCapMax
	}
	if !gridDischarge {
		bound, reason := 0.0, batteryCapNoMeasurement
		if net != nil {
			bound, reason = max(0, *net), batteryCapGridDischarge
		}
		if bound < high {
			high, highReason = bound, reason
		}
	}

	switch {
	case power < low:
		return low, lowReason
	case power > high:
		return high, highReason
	default:
		return power, ""
	}
}

// setBatteryPowerApplied keeps the setpoint of this cycle for the cycle message and logs a changed cap
func (site *Site) setBatteryPowerApplied(c batteryPowerCap) {
	site.Lock()
	prev := site.batteryPowerApplied.reason
	site.batteryPowerApplied = c
	site.Unlock()

	if c.reason == prev {
		return
	}

	// without measurement there is no cycle message, the log is the only report
	switch {
	case c.reason == batteryCapNoMeasurement:
		site.log.WARN.Printf("battery power: grid or battery power not read, setpoint %.0fW capped at %.0fW", *c.requested, *c.effective)
	case prev == batteryCapNoMeasurement:
		site.log.WARN.Println("battery power: grid and battery power read again")
	}

	if c.reason != "" && c.reason != batteryCapNoMeasurement {
		site.log.DEBUG.Printf("battery power: setpoint %.0fW capped at %.0fW (%s)", *c.requested, *c.effective, c.reason)
	} else if c.reason == "" {
		site.log.DEBUG.Println("battery power: setpoint no longer capped")
	}
}

// applyBatteryPower sets the power controlled batteries, each within its limits of this cycle. Before the split the
// total is capped to their summed max power and the grid switches with this cycle's measurement. A battery without
// known limits gets no setpoint. Batteries with modes only are left as they are, no mode is written while the
// setpoint holds.
func (site *Site) applyBatteryPower(total float64) {
	state := site.state()
	devices := state.battery.Devices

	var (
		bb                []batteryPowerShare
		charge, discharge *float64
		battery           float64
		fresh             = state.gridFresh
	)
	for i, dev := range site.batteryMeters {
		if !site.batteryPowerControl(dev) {
			continue
		}

		var m types.Measurement
		if i < len(devices) {
			m = devices[i]
		}
		bb = append(bb, batteryPowerShare{dev: dev, charge: m.MaxChargePower, discharge: m.MaxDischargePower})

		if i >= len(state.batteriesFresh) || !state.batteriesFresh[i] {
			fresh = false
		}
		battery += m.Power

		// a battery without known limits gets no setpoint and adds none
		if m.MaxChargePower != nil && m.MaxDischargePower != nil {
			charge = new(*m.MaxChargePower + lo.FromPtr(charge))
			discharge = new(*m.MaxDischargePower + lo.FromPtr(discharge))
		}
	}

	var net *float64
	if fresh {
		net = new(state.gridPower + battery)
	}

	requested := total
	total, reason := capBatteryPower(total, charge, discharge, net, site.GetBatteryGridCharge(), site.GetBatteryGridDischarge())
	site.setBatteryPowerApplied(batteryPowerCap{requested: &requested, effective: new(total), reason: reason})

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
