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
	GuardLimits() (maxPower, maxCurrent, maxExport float64)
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
			name := dev.Config().Name
			res = append(res, guard.Battery{Name: name, Title: deviceTitleOrName(dev), Meter: meter, Phases: site.batteryPhases[name]})
		}
	}
	return res
}

// configureGuards creates the fast guard over every circuit with a meter that does not switch it off. A circuit whose
// guard is off while evcc controls a battery or loadpoint in it is reported once. With a guard every write to a
// controllable battery goes through its writer, the cycle's and the guard's.
func (site *Site) configureGuards() {
	var (
		circuits   []guard.Circuit
		batteries  = make(map[string]guard.Battery)
		loadpoints = make(map[int]bool)
	)

	for _, dev := range config.Circuits().Devices() {
		c, ok := dev.Instance().(guardCircuit)
		if !ok || c.GuardMeter() == nil {
			continue
		}

		bb := site.guardedBatteries(c)

		cfg, on := c.Guard()
		if !on {
			if msg := site.guardOffWarning(c, bb); msg != "" {
				site.log.WARN.Println(msg)
			}
			continue
		}

		gc := guard.Circuit{Name: dev.Config().Name, Title: c.GetTitle(), Config: cfg, Meter: c.GuardMeter(), Limits: c.GuardLimits}
		for _, b := range bb {
			gc.Batteries = append(gc.Batteries, b.Name)
			batteries[b.Name] = b
		}
		for i, lp := range site.loadpoints {
			if circuitContains(c, lp.GetCircuit()) {
				gc.Loadpoints = append(gc.Loadpoints, guardLoadpointName(i))
				loadpoints[i] = true
			}
		}
		circuits = append(circuits, gc)
	}

	if len(circuits) == 0 {
		return
	}

	site.batteryWriters = make(map[string]*guard.Writer)
	var bb []guard.Battery
	for _, dev := range site.batteryMeters {
		name := dev.Config().Name
		if b, ok := batteries[name]; ok {
			b.Writer = guard.NewWriter(b.Meter)
			site.batteryWriters[name] = b.Writer
			bb = append(bb, b)
		}
	}

	// every charger in a guarded circuit is written through its writer, the loadpoint's writes and the guard's
	var lps []guard.Loadpoint
	for i, lp := range site.loadpoints {
		if !loadpoints[i] {
			continue
		}
		w := guard.NewChargerWriter(lp.charger)
		lp.charger, lp.guardWriter = w, w
		lps = append(lps, guard.Loadpoint{Name: guardLoadpointName(i), Title: lp.GetTitle(), Writer: w})
	}

	site.guard = guard.New(site.log, circuits, bb, lps)
}

// guardLoadpointName names a loadpoint for the guard by its position, the order the guard switches off in
func guardLoadpointName(i int) string {
	return fmt.Sprintf("lp%d", i+1)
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

// batteryModeConfirmer is the battery's mode confirmation path: its guard writer, else the meter
func (site *Site) batteryModeConfirmer(name string, conf api.BatteryModeConfirmer) api.BatteryModeConfirmer {
	if w, ok := site.batteryWriters[name]; ok {
		return w
	}
	return conf
}

// batteryPowerSetter is the battery's setpoint write path: its guard writer, else the meter
func (site *Site) batteryPowerSetter(name string, bpc api.BatteryPowerController) api.BatteryPowerController {
	if w, ok := site.batteryWriters[name]; ok {
		return w
	}
	return bpc
}

// guardInterventions returns the running interventions of the guard per battery and the batteries whose
// intervention ended since the last cycle. A new one is taken over: what the guard wrote counts as written, so the
// cycle neither reserves against nor confirms a stale setpoint. An ended one gets the site mode applied anew, the
// guard changed the device behind an unchanged site mode.
func (site *Site) guardInterventions() (map[string]*guard.Intervention, map[string]bool) {
	if len(site.batteryWriters) == 0 {
		return nil, nil
	}

	if site.guardActive == nil {
		site.guardActive = make(map[string]bool)
	}

	res := make(map[string]*guard.Intervention)
	ended := make(map[string]bool)

	for name, w := range site.batteryWriters {
		iv, fresh := w.Take()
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
			last.power = iv.Bound(last.power)
			site.batteryPowerWritten[name] = last
		}
	}

	return res, ended
}

// guardStatus returns the visible state of a circuit's guard, nil without guard
func (site *Site) guardStatus(name string) *guard.Status {
	if site.guard == nil {
		return nil
	}
	if st, ok := site.guard.Status(name); ok {
		return &st
	}
	return nil
}
