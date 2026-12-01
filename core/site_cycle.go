package core

import (
	"encoding/json"
	"time"

	"github.com/evcc-io/evcc/core/keys"
)

// cycleState is the measurement of one control cycle, published as one message at its end. Values published one
// by one arrive in any order and may mix two cycles, these belong together.
type cycleState struct {
	Cycle        uint64    `json:"cycle"`
	Time         time.Time `json:"time"`
	GridPower    float64   `json:"gridPower"`
	BatteryPower float64   `json:"batteryPower"`         // positive discharges
	BatterySoc   *float64  `json:"batterySoc,omitempty"` // without battery none
}

// MarshalBytes publishes the cycle as one MQTT message
func (c cycleState) MarshalBytes() ([]byte, error) {
	return json.Marshal(c)
}

// publishCycle publishes the end of a control cycle with its measurement
func (site *Site) publishCycle(state siteState) {
	site.cycle++

	res := cycleState{
		Cycle:        site.cycle,
		Time:         time.Now(),
		GridPower:    state.gridPower,
		BatteryPower: state.battery.Power,
	}

	if site.batteryConfigured() {
		res.BatterySoc = new(state.battery.Soc)
	}

	site.publish(keys.Cycle, res)
}
