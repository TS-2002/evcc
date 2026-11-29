package core

import (
	"testing"
	"time"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/core/types"
	"github.com/evcc-io/evcc/util"
	"github.com/evcc-io/evcc/util/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// TestGridImportLimitValidity guards G4: the limit needs an end in the future at most 24 h ahead, is rejected
// otherwise, not capped, and requires the root circuit on the grid meter (D5)
func TestGridImportLimitValidity(t *testing.T) {
	now := time.Now()

	for _, tc := range []struct {
		name       string
		onGrid     bool
		power      float64
		validUntil time.Time
		ok         bool
	}{
		{"valid", true, 5000, now.Add(time.Hour), true},
		{"24 h ahead", true, 5000, now.Add(gridImportLimitMaxValidity - time.Minute), true},
		{"more than 24 h ahead", true, 5000, now.Add(gridImportLimitMaxValidity + time.Minute), false},
		{"in the past", true, 5000, now.Add(-time.Minute), false},
		{"no end", true, 5000, time.Time{}, false},
		{"negative", true, -1, now.Add(time.Hour), false},
		{"root circuit not on the grid meter", false, 5000, now.Add(time.Hour), false},
		{"0 clears without end", false, 0, time.Time{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			site := &Site{log: util.NewLogger("foo"), circuitOnGridMeter: tc.onGrid}

			err := site.SetGridImportLimit(tc.power, tc.validUntil)
			if !tc.ok {
				require.Error(t, err)
				power, _ := site.GetGridImportLimit()
				assert.Zero(t, power)
				return
			}

			require.NoError(t, err)
			power, validUntil := site.GetGridImportLimit()
			assert.Equal(t, tc.power, power)
			if tc.power > 0 {
				assert.Equal(t, tc.validUntil, validUntil)
			}
		})
	}
}

// TestGridImportLimitExpiry guards G4 and T5: an ended limit no longer lowers the circuit, load management falls
// back to the fuse at once
func TestGridImportLimitExpiry(t *testing.T) {
	ctrl := gomock.NewController(t)

	site := &Site{log: util.NewLogger("foo")}
	c := meteredCircuit(t, ctrl, 2000) // 10 kW fuse
	withGridImportLimit(t, site, c, 5000)

	assert.Equal(t, 5000.0, c.EffectiveMaxPower())
	assert.Equal(t, 3000.0, c.ValidatePower(0, 9000))

	// the end has passed
	site.gridImportLimit.validUntil = time.Now().Add(-time.Second)

	assert.Equal(t, 10000.0, c.EffectiveMaxPower())
	assert.Equal(t, 8000.0, c.ValidatePower(0, 9000))

	power, _ := site.GetGridImportLimit()
	assert.Zero(t, power, "an ended limit is cleared")
}

// TestGridImportLimitAllModes guards G8: the limit caps loadpoints in every mode through the circuit, there is no
// second path that a mode could bypass
func TestGridImportLimitAllModes(t *testing.T) {
	ctrl := gomock.NewController(t)

	site := &Site{log: util.NewLogger("foo")}
	c := meteredCircuit(t, ctrl, 3000) // 10 kW fuse, 3 kW house
	withGridImportLimit(t, site, c, 7000)

	// loadpoints validate against the circuit regardless of their mode: at most 7 - 3 = 4 kW
	assert.Equal(t, 4000.0, c.ValidatePower(0, 11000))
	assert.Equal(t, 4000.0, c.ImportLimit()-c.GetChargePower())
}

// TestGridImportLimitRestart guards that the limit is not persisted: a new site starts without it
func TestGridImportLimitRestart(t *testing.T) {
	site := &Site{log: util.NewLogger("foo"), circuitOnGridMeter: true}
	require.NoError(t, site.SetGridImportLimit(5000, time.Now().Add(time.Hour)))

	restarted := &Site{log: util.NewLogger("foo"), circuitOnGridMeter: true}
	power, _ := restarted.GetGridImportLimit()
	assert.Zero(t, power)
}

// TestGridImportSlotBudget guards N8 and the 0 trap: an exhausted slot allows 1 W, never no limit
func TestGridImportSlotBudget(t *testing.T) {
	site := &Site{log: util.NewLogger("foo"), circuitOnGridMeter: true}

	b := gridImportSlotBudget{site}
	assert.Nil(t, b.MaxConsumptionPower(), "no statement without limit")

	require.NoError(t, site.SetGridImportLimit(5000, time.Now().Add(time.Hour)))
	assert.Equal(t, 5000.0, *b.MaxConsumptionPower(), "without slot energy the limit applies")

	assert.Equal(t, 0.0, importBudget(5000, 1.25, 10*time.Minute), "exhausted slot")
	assert.Equal(t, 1.0, *budgetLimit(0), "an exhausted budget is 1 W, never no limit")
	assert.Equal(t, 2500.0, *budgetLimit(2500))
}

// TestBatteryDischargeRecorded guards T4 end to end: a discharging battery with a power setpoint relieves no fuse
// headroom for loadpoints. 10 kW fuse, 6 kW measured, the battery discharges 3 kW: 1 kW left, not 4 kW.
func TestBatteryDischargeRecorded(t *testing.T) {
	ctrl := gomock.NewController(t)

	bat, _, _ := powerBattery(ctrl)
	c := meteredCircuit(t, ctrl, 6000)

	site := &Site{
		log:           util.NewLogger("foo"),
		batteryMeters: []config.Device[api.Meter]{config.NewStaticDevice(config.Named{Name: "bat"}, bat)},
		batteryMode:   api.BatteryNormal,
		circuit:       c,
		metersValid:   true,
		siteState:     siteState{gridPower: 6000, battery: types.BatteryState{Power: 3000}},
	}

	site.updateBatteryMode(false, false, api.Rate{}, 0)
	assert.Equal(t, 1000.0, c.ValidatePower(0, 9000))
}
