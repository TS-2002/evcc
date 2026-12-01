package core

import (
	"encoding/json"
	"slices"
	"time"

	"github.com/evcc-io/evcc/core/keys"
	"github.com/evcc-io/evcc/core/types"
)

// cycleState is the measurement of one control cycle, published as one message at its end. Values published one
// by one arrive in any order and may mix two cycles, these belong together. Signs as everywhere in evcc: grid power
// positive imports, battery power positive discharges. A value not read in this cycle is left out, never replaced
// by an old one or 0; a NaN marker of the device counts as not read where the template says so. The counter counts
// sent messages only, the time tells how fresh one is. A site without grid meter never sends. The battery power
// setpoint of this cycle is left out without one, its cap reason when not capped; the grid switches are always sent.
// noMeasurement never reaches the message: without grid and battery power read there is none, the reason is logged.
type cycleState struct {
	Cycle             uint64    `json:"cycle"`
	Time              time.Time `json:"time"`
	GridPower         float64   `json:"gridPower"`
	BatteryPower      float64   `json:"batteryPower"`
	BatterySoc        *float64  `json:"batterySoc,omitempty"`        // all batteries' soc read in this cycle
	MaxChargePower    *float64  `json:"maxChargePower,omitempty"`    // sum over the power controlled batteries, as capped
	MaxDischargePower *float64  `json:"maxDischargePower,omitempty"` // in this cycle, positive

	BatteryPowerRequested *float64 `json:"batteryPowerRequested,omitempty"` // external setpoint, positive discharges
	BatteryPowerEffective *float64 `json:"batteryPowerEffective,omitempty"` // as capped before the split
	BatteryPowerCapReason string   `json:"batteryPowerCapReason,omitempty"` // max, gridCharge, gridDischarge, noMeasurement
	BatteryGridCharge     bool     `json:"batteryGridCharge"`
	BatteryGridDischarge  bool     `json:"batteryGridDischarge"`
}

// MarshalBytes publishes the cycle as one MQTT message
func (c cycleState) MarshalBytes() ([]byte, error) {
	return json.Marshal(c)
}

// cycleMessage returns the cycle message from this cycle's measurement, false when grid power or a battery's power was not
// read in this cycle: then there is no message and an external controller renews nothing
func (site *Site) cycleMessage(now time.Time) (cycleState, bool) {
	state := site.state()

	if !state.gridFresh || site.batteryConfigured() && !state.batteryPowerFresh {
		return cycleState{}, false
	}

	site.RLock()
	applied := site.batteryPowerApplied
	res := cycleState{
		Time:                  now,
		GridPower:             state.gridPower,
		BatteryPower:          state.battery.Power,
		BatteryPowerRequested: applied.requested,
		BatteryPowerEffective: applied.effective,
		BatteryPowerCapReason: applied.reason,
		BatteryGridCharge:     site.batteryGridCharge,
		BatteryGridDischarge:  site.batteryGridDischarge,
	}
	site.RUnlock()

	// the summed soc counts a battery without soc as 0
	if site.batteryConfigured() && state.batterySocFresh && len(state.battery.Devices) == len(site.batteryMeters) &&
		!slices.ContainsFunc(state.battery.Devices, func(m types.Measurement) bool { return m.Soc == nil }) {
		res.BatterySoc = new(state.battery.Soc)
	}

	var (
		charge, discharge    float64
		complete, controlled = true, false
	)
	for i, dev := range site.batteryMeters {
		if !site.batteryPowerControl(dev) {
			continue
		}
		controlled = true

		if i >= len(state.battery.Devices) {
			complete = false
			break
		}
		m := state.battery.Devices[i]
		if m.MaxChargePower == nil || m.MaxDischargePower == nil {
			complete = false
			break
		}
		charge += *m.MaxChargePower
		discharge += *m.MaxDischargePower
	}
	if controlled && complete {
		res.MaxChargePower, res.MaxDischargePower = new(charge), new(discharge)
	}

	return res, true
}

// publishCycle publishes the end of a control cycle with its measurement
func (site *Site) publishCycle(now time.Time) {
	res, ok := site.cycleMessage(now)
	if !ok {
		site.log.DEBUG.Println("cycle: measurement incomplete, no cycle message")
		return
	}

	site.cycle++
	res.Cycle = site.cycle

	site.publish(keys.Cycle, res)
}
