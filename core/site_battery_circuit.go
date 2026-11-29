package core

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/util/config"
)

// batteryDeviceConfig returns the circuit and phases a battery meter declares, phases 3 by default
func batteryDeviceConfig(dev config.Device[api.Meter]) (circuit string, phases int, err error) {
	phases = 3

	for k, v := range dev.Config().Other {
		switch strings.ToLower(k) {
		case "circuit":
			if v != nil {
				circuit = strings.TrimSpace(fmt.Sprint(v))
			}

		case "phases":
			if v == nil || fmt.Sprint(v) == "" {
				continue
			}
			p, err := strconv.Atoi(strings.TrimSpace(fmt.Sprint(v)))
			if err != nil || p != 1 && p != 3 {
				return "", 0, fmt.Errorf("battery %s: phases must be 1 or 3, got %v", dev.Config().Name, v)
			}
			phases = p
		}
	}

	return circuit, phases, nil
}

// configureBatteryCircuit resolves the circuit and phases of the controllable batteries. A battery sits in the root
// circuit unless it names one. Shortcut: all controllable batteries sit in the same circuit.
func (site *Site) configureBatteryCircuit(byName func(string) (api.Circuit, error)) error {
	site.batteryPhases = make(map[string]int)

	var (
		ref    string
		refSet bool
	)

	for _, dev := range site.batteryMeters {
		if !api.HasCap[api.BatteryController](dev.Instance()) {
			continue
		}

		name, phases, err := batteryDeviceConfig(dev)
		if err != nil {
			return err
		}
		site.batteryPhases[dev.Config().Name] = phases

		if refSet && name != ref {
			return fmt.Errorf("battery %s: all controllable batteries must sit in the same circuit (%q, %q)", dev.Config().Name, ref, name)
		}
		ref, refSet = name, true
	}

	if ref == "" {
		return nil
	}

	c, err := byName(ref)
	if err != nil {
		return fmt.Errorf("battery circuit: %w", err)
	}

	// the battery's own power must be measured to be lowered or to discharge, a meterless circuit sums loadpoints only
	if !c.HasMeter() {
		return errors.New("battery circuit " + ref + ": requires a meter")
	}

	site.batteryCircuitRef = c
	return nil
}

// batteryCircuit returns the circuit the controllable batteries sit in, the root circuit unless configured
func (site *Site) batteryCircuit() api.Circuit {
	if site.batteryCircuitRef != nil {
		return site.batteryCircuitRef
	}
	return site.circuit
}

// batteryPhaseCount returns the phases the battery power is converted to phase current with: three when all
// controllable batteries are three-phase. Shortcut: a single-phase battery among them counts the whole power on one
// phase, which overestimates the current of the three-phase ones and stays on the safe side.
func (site *Site) batteryPhaseCount() int {
	for _, phases := range site.batteryPhases {
		if phases == 1 {
			return 1
		}
	}
	return 3
}

// circuitBlind reports whether the circuit or any of its parents cannot measure. A blind circuit only allows no
// increase, which is safe for import but not for feeding: the whole chain must see.
func circuitBlind(c api.Circuit) bool {
	for ; c != nil; c = c.GetParent() {
		if c.Blind() {
			return true
		}
	}
	return false
}

// circuitOverLimit returns the first metered circuit of the chain that is over its import limit (incl. HEMS, grid
// import limit and slot budget) or current limit by more than the yield, the charging that power controlled
// batteries give up
func circuitOverLimit(c api.Circuit, yieldPower, yieldCurrent float64) (api.Circuit, bool) {
	for ; c != nil; c = c.GetParent() {
		if !c.HasMeter() {
			continue
		}

		maxPower, power := c.ImportLimit(), c.GetChargePower()-yieldPower
		maxCurrent, current := c.GetMaxCurrent(), c.GetMaxPhaseCurrent()-yieldCurrent
		if maxPower > 0 && power > maxPower || maxCurrent > 0 && current > maxCurrent {
			return c, true
		}
	}
	return nil, false
}
