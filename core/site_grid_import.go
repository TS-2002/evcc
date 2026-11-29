package core

import (
	"errors"
	"fmt"
	"time"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/core/keys"
	"github.com/evcc-io/evcc/tariff"
	"github.com/evcc-io/evcc/util/config"
)

const (
	// shortcut: fixed time the battery needs to follow the slot budget, as for the grid peak in evcc-io/evcc#35251
	gridImportLag = time.Minute

	// a grid import limit ends at most this far ahead, a plan sets it anew
	gridImportLimitMaxValidity = 24 * time.Hour
)

// ErrGridImportLimitUnavailable is returned when the root circuit does not measure the grid
var ErrGridImportLimitUnavailable = errors.New("grid import limit requires a root circuit metered by the grid meter")

// gridImportLimit is the grid import limit with its end. It is not persisted, after a restart it does not apply.
type gridImportLimit struct {
	power      float64 // W, 15-min average
	validUntil time.Time
}

// rootCircuitOnGridMeter reports whether the root circuit is metered by the grid meter: the slot budget comes from
// the grid meter's slot energy but acts on the root circuit's measurement
func rootCircuitOnGridMeter(root api.Circuit, gridMeterRef string) bool {
	if root == nil || gridMeterRef == "" || !root.HasMeter() {
		return false
	}

	for _, dev := range config.Circuits().Devices() {
		if dev.Instance() == root {
			ref, _ := dev.Config().Property("meter").(string)
			return ref == gridMeterRef
		}
	}

	return false
}

// configureGridImportLimit attaches the grid import limit to the root circuit
func (site *Site) configureGridImportLimit() {
	if site.circuit == nil {
		return
	}

	site.circuit.SetImportLimiter(gridImportTarget{site}, gridImportSlotBudget{site})

	site.circuitOnGridMeter = rootCircuitOnGridMeter(site.circuit, site.Meters.GridMeterRef)
	if !site.circuitOnGridMeter {
		site.log.WARN.Printf("grid import limit: unavailable, root circuit %s is not metered by the grid meter", site.circuit.GetTitle())
	}
}

// GetGridImportLimit returns the active grid import limit in W as 15-min average and its end, 0 without one
func (site *Site) GetGridImportLimit() (float64, time.Time) {
	limit, ok := site.activeGridImportLimit()
	if !ok {
		return 0, time.Time{}
	}
	return limit.power, limit.validUntil
}

// activeGridImportLimit returns the grid import limit unless it has ended, an ended limit is cleared
func (site *Site) activeGridImportLimit() (gridImportLimit, bool) {
	site.Lock()
	limit := site.gridImportLimit
	expired := limit.power > 0 && !time.Now().Before(limit.validUntil)
	if expired {
		site.gridImportLimit = gridImportLimit{}
	}
	site.Unlock()

	if expired {
		site.log.INFO.Printf("grid import limit: %.0fW ended at %s", limit.power, limit.validUntil.Format(time.RFC3339))
		site.publishGridImportLimit()
	}

	return limit, limit.power > 0 && !expired
}

// SetGridImportLimit sets the grid import limit in W as 15-min average until validUntil, at most 24 h ahead.
// 0 clears it. It is not persisted.
func (site *Site) SetGridImportLimit(power float64, validUntil time.Time) error {
	switch {
	case power < 0:
		return fmt.Errorf("invalid grid import limit: %g", power)

	case power == 0:
		site.Lock()
		changed := site.gridImportLimit.power > 0
		site.gridImportLimit = gridImportLimit{}
		site.Unlock()

		if changed {
			site.log.DEBUG.Println("grid import limit: cleared")
			site.publishGridImportLimit()
		}
		return nil

	case validUntil.IsZero():
		return errors.New("grid import limit: validUntil required")

	case !validUntil.After(time.Now()):
		return fmt.Errorf("grid import limit: validUntil %s is in the past", validUntil.Format(time.RFC3339))

	case validUntil.After(time.Now().Add(gridImportLimitMaxValidity)):
		return fmt.Errorf("grid import limit: validUntil %s is more than %v ahead", validUntil.Format(time.RFC3339), gridImportLimitMaxValidity)

	case !site.circuitOnGridMeter:
		return ErrGridImportLimitUnavailable
	}

	site.Lock()
	site.gridImportLimit = gridImportLimit{power: power, validUntil: validUntil}
	site.Unlock()

	site.log.DEBUG.Printf("grid import limit: %.0fW until %s", power, validUntil.Format(time.RFC3339))
	site.publishGridImportLimit()

	return nil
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
	limit, ok := site.activeGridImportLimit()
	if !ok {
		return 0, false
	}

	if c, ok := site.collectors[site.Meters.GridMeterRef]; ok {
		if energy, elapsed, ok := c.SlotEnergy(); ok {
			return importBudget(limit.power, energy, elapsed), true
		}
	}

	return limit.power, true
}

// publishGridImportLimit publishes the grid import limit, its end and the slot budget
func (site *Site) publishGridImportLimit() {
	site.RLock()
	limit := site.gridImportLimit
	site.RUnlock()

	var (
		validUntil *time.Time
		budget     *float64
	)
	if limit.power > 0 {
		validUntil = &limit.validUntil
		if b, ok := site.gridImportBudget(); ok {
			budget = &b
		}
	}

	site.publish(keys.GridImportLimit, limit.power)
	site.publish(keys.GridImportLimitValidUntil, validUntil)
	site.publish(keys.GridImportBudget, budget)
}

// gridImportTarget is the grid import limit as consumption limiter of the root circuit
type gridImportTarget struct{ site *Site }

func (g gridImportTarget) MaxConsumptionPower() *float64 {
	if limit, ok := g.site.activeGridImportLimit(); ok {
		return &limit.power
	}
	return nil
}

// gridImportSlotBudget is the slot budget of the grid import limit as consumption limiter of the root circuit
type gridImportSlotBudget struct{ site *Site }

func (g gridImportSlotBudget) MaxConsumptionPower() *float64 {
	budget, ok := g.site.gridImportBudget()
	if !ok {
		return nil
	}
	return budgetLimit(budget)
}

// budgetLimit returns the slot budget as limit: 0 means no limit, an exhausted slot allows 1 W
func budgetLimit(budget float64) *float64 {
	return new(max(budget, 1))
}
