package core

import (
	"context"
	"fmt"
	"strings"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/core/circuit"
	"github.com/evcc-io/evcc/core/guard"
	"github.com/evcc-io/evcc/util/config"
)

// guardCircuit is what the site needs from a circuit to guard it
type guardCircuit interface {
	api.Circuit
	Guard() (circuit.GuardConfig, bool)
	GuardMeter() api.Meter
	GuardLimits() (maxPower, maxCurrent, maxExport float64)
}

// guardedBatteries returns the controllable batteries. They sit in the root circuit, only its guard lowers them.
func (site *Site) guardedBatteries() []guard.Battery {
	var res []guard.Battery
	for _, dev := range site.batteryMeters {
		if meter := dev.Instance(); api.HasCap[api.BatteryController](meter) {
			res = append(res, guard.Battery{Name: dev.Config().Name, Title: deviceTitleOrName(dev), Meter: meter})
		}
	}
	return res
}

// configureGuards creates the fast guard of the root circuit when it has a meter, does not switch the guard off and
// holds controllable batteries. With a guard every write to such a battery goes through its writer, the cycle's and
// the guard's.
func (site *Site) configureGuards() {
	c, ok := site.circuit.(guardCircuit)
	if !ok || c.GuardMeter() == nil {
		return
	}

	bb := site.guardedBatteries()
	if len(bb) == 0 {
		return
	}

	cfg, on := c.Guard()
	if !on {
		site.log.WARN.Println(guardOffWarning(c, bb))
		return
	}

	name := c.GetTitle()
	for _, dev := range config.Circuits().Devices() {
		if dev.Instance() == site.circuit {
			name = dev.Config().Name
		}
	}

	gc := guard.Circuit{Name: name, Title: c.GetTitle(), Config: cfg, Meter: c.GuardMeter(), Limits: c.GuardLimits}

	site.batteryWriters = make(map[string]*guard.Writer)
	for i, b := range bb {
		bb[i].Writer = guard.NewWriter(b.Meter)
		site.batteryWriters[b.Name] = bb[i].Writer
		gc.Batteries = append(gc.Batteries, b.Name)
	}

	site.guard = guard.New(site.log, []guard.Circuit{gc}, bb)
}

// guardOffWarning describes a circuit whose guard is off while evcc controls batteries in it
func guardOffWarning(c api.Circuit, batteries []guard.Battery) string {
	var devices []string

	for _, b := range batteries {
		desc := b.Title
		if bpl, ok := api.Cap[api.BatteryPowerLimiter](b.Meter); ok {
			if charge, discharge, err := bpl.GetPowerLimits(); err == nil {
				desc += fmt.Sprintf(" (charge %.0fW, discharge %.0fW)", charge, discharge)
			}
		}
		devices = append(devices, desc)
	}

	limit := fmt.Sprintf("%.0fW", c.GetMaxPower())
	if i := c.GetMaxCurrent(); i > 0 {
		limit += fmt.Sprintf(", %.0fA", i)
	}

	return fmt.Sprintf("guard disabled for circuit %s (limit %s) with controlled batteries: %s", c.GetTitle(), limit, strings.Join(devices, ", "))
}

// runGuard runs the guard beside the control cycle until stopped
func (site *Site) runGuard(stopC chan struct{}) {
	if site.guard == nil {
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-stopC
		cancel()
	}()

	go site.guard.Run(ctx)
}

// batteryModeSetter is the battery's mode write path: its guard writer, else the meter
func (site *Site) batteryModeSetter(name string, bc api.BatteryController) interface {
	SetBatteryMode(api.BatteryMode) error
} {
	if w, ok := site.batteryWriters[name]; ok {
		return w
	}
	return bc
}

// batteryPowerSetter is the battery's setpoint write path: its guard writer, else the meter
func (site *Site) batteryPowerSetter(name string, bpc api.BatteryPowerController) api.BatteryPowerController {
	if w, ok := site.batteryWriters[name]; ok {
		return w
	}
	return bpc
}

// batteryRefresher is the battery's refresh path: its guard writer, else the meter
func (site *Site) batteryRefresher(name string, r api.BatteryRefresher) interface{ RefreshBattery() error } {
	if w, ok := site.batteryWriters[name]; ok {
		return w
	}
	return r
}

// updateGuardInterventions takes over what the guard did since the last cycle and reports whether an intervention
// ended. A battery it released is normal, a battery whose intervention ended gets its mode applied anew.
func (site *Site) updateGuardInterventions() bool {
	if len(site.batteryWriters) == 0 {
		return false
	}

	var ended bool

	if site.guardActive == nil {
		site.guardActive = make(map[string]bool)
	}
	if site.batteryModeApplied == nil {
		site.batteryModeApplied = make(map[string]api.BatteryMode)
	}

	for name, w := range site.batteryWriters {
		iv, fresh := w.Take()
		if iv == nil {
			if site.guardActive[name] {
				delete(site.guardActive, name)
				delete(site.batteryModeApplied, name)
				ended = true
			}
			continue
		}

		site.guardActive[name] = true
		if fresh && iv.Normal() {
			site.batteryModeApplied[name] = api.BatteryNormal
			site.forgetBatteryGridCharge(name)
		}
	}

	return ended
}
