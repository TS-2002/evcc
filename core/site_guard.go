package core

import (
	"context"
	"fmt"
	"strings"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/core/circuit"
	"github.com/evcc-io/evcc/core/guard"
	"github.com/evcc-io/evcc/util/config"
	"github.com/evcc-io/evcc/util/grid"
)

// guardCircuit is what the site needs from a circuit to guard it
type guardCircuit interface {
	api.Circuit
	Guard() (circuit.GuardConfig, bool)
	GuardMeter() api.Meter
	GetMaxExportPower() float64
}

// circuitContains reports whether c is the circuit or one of its children, at any depth
func circuitContains(parent, c api.Circuit) bool {
	for ; c != nil; c = c.GetParent() {
		if c == parent {
			return true
		}
	}
	return false
}

// guardedBatteries returns the controllable batteries inside the circuit
func (site *Site) guardedBatteries(c api.Circuit) []guard.Battery {
	if !circuitContains(c, site.batteryCircuit()) {
		return nil
	}

	var res []guard.Battery
	for _, dev := range site.batteryMeters {
		if meter := dev.Instance(); api.HasCap[api.BatteryController](meter) {
			res = append(res, guard.Battery{Name: dev.Config().Name, Title: deviceTitleOrName(dev), Meter: meter})
		}
	}
	return res
}

// configureGuards creates the fast guard of every circuit with a meter that does not switch it off. A circuit whose
// guard is off while evcc controls a battery or loadpoint in it is reported once.
func (site *Site) configureGuards() {
	site.guards = make(map[string]*guard.Guard)

	for _, dev := range config.Circuits().Devices() {
		c, ok := dev.Instance().(guardCircuit)
		if !ok || c.GuardMeter() == nil {
			continue
		}

		batteries := site.guardedBatteries(c)

		cfg, on := c.Guard()
		if !on {
			if msg := site.guardOffWarning(c, batteries); msg != "" {
				site.log.WARN.Println(msg)
			}
			continue
		}

		if site.guardCoord == nil {
			site.guardCoord = guard.NewCoordinator()
		}

		site.guards[dev.Config().Name] = guard.New(site.log, c.GetTitle(), cfg, c.GuardMeter(), func() (float64, float64, float64) {
			return c.GetMaxPower(), c.GetMaxCurrent(), c.GetMaxExportPower()
		}, batteries, site.batteryPhaseCount(), site.guardCoord)
	}
}

// guardOffWarning describes a circuit whose guard is off while evcc controls devices in it: their max power against
// the circuit limit. Empty without controlled devices.
func (site *Site) guardOffWarning(c api.Circuit, batteries []guard.Battery) string {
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

	for _, lp := range site.loadpoints {
		if !circuitContains(c, lp.GetCircuit()) {
			continue
		}
		phases := lp.GetPhases()
		if phases == 0 {
			phases = 3
		}
		devices = append(devices, fmt.Sprintf("%s (%.0fW)", lp.GetTitle(), lp.GetMaxCurrent()*float64(phases)*grid.Voltage))
	}

	if len(devices) == 0 {
		return ""
	}

	limit := fmt.Sprintf("%.0fW", c.GetMaxPower())
	if i := c.GetMaxCurrent(); i > 0 {
		limit += fmt.Sprintf(", %.0fA", i)
	}

	return fmt.Sprintf("guard disabled for circuit %s (limit %s) with controlled devices: %s", c.GetTitle(), limit, strings.Join(devices, ", "))
}

// runGuards runs the guards beside the control cycle until stopped
func (site *Site) runGuards(stopC chan struct{}) {
	if len(site.guards) == 0 {
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-stopC
		cancel()
	}()

	for _, g := range site.guards {
		go g.Run(ctx)
	}
}

// guardInterventions returns the running interventions of the guard per battery and the batteries whose
// intervention ended since the last cycle. A new one is taken over: what the guard wrote counts as written, so the
// cycle neither reserves against nor confirms a stale setpoint. An ended one gets the site mode applied anew, the
// guard changed the device behind an unchanged site mode.
func (site *Site) guardInterventions() (map[string]*guard.Intervention, map[string]bool) {
	if site.guardCoord == nil {
		return nil, nil
	}

	if site.guardActive == nil {
		site.guardActive = make(map[string]bool)
	}

	res := make(map[string]*guard.Intervention)
	ended := make(map[string]bool)

	for _, dev := range site.batteryMeters {
		name := dev.Config().Name

		iv, fresh := site.guardCoord.Take(name)
		if iv == nil {
			if site.guardActive[name] {
				delete(site.guardActive, name)
				ended[name] = true
			}
			continue
		}
		res[name] = iv
		site.guardActive[name] = true

		if !fresh {
			continue
		}

		if iv.Normal() {
			delete(site.batteryPowerWritten, name)
			site.batteryModeApplied[name] = api.BatteryNormal
			continue
		}

		if last, ok := site.batteryPowerWritten[name]; ok {
			last.power = *iv.Power
			site.batteryPowerWritten[name] = last
		}
	}

	return res, ended
}

// reportGuard tells the guard what the cycle wrote to each battery
func (site *Site) reportGuard() {
	if site.guardCoord == nil {
		return
	}

	for _, dev := range site.batteryMeters {
		name := dev.Config().Name

		var written *float64
		if last, ok := site.batteryPowerWritten[name]; ok {
			written = new(last.power)
		}

		site.guardCoord.Report(name, written, site.batteryModeApplied[name])
	}
}

// guardStatus returns the visible state of a circuit's guard, nil without guard
func (site *Site) guardStatus(name string) *guard.Status {
	if g, ok := site.guards[name]; ok {
		return new(g.Status())
	}
	return nil
}
