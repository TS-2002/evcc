package guard

import (
	"sync"
	"time"

	"github.com/benbjohnson/clock"
	"github.com/evcc-io/evcc/api"
)

// Direction says which load the guard lowered
type Direction int

const (
	Release Direction = iota // blind or unmeasured: forced modes and setpoints are released to normal
	Import                   // import over the limit: less charging, more discharging
	Export                   // export over the limit: less discharging
)

func (d Direction) String() string {
	switch d {
	case Import:
		return "import"
	case Export:
		return "export"
	default:
		return "release"
	}
}

// Intervention is what the guard did to a battery. The control cycle respects it until it ends: a setpoint is not
// moved back against the direction, a released battery stays normal.
type Intervention struct {
	Direction Direction
	Power     *float64 // setpoint written, positive discharges; nil = released to normal
	Until     time.Time
}

// Normal reports whether the guard released the battery to normal
func (iv Intervention) Normal() bool {
	return iv.Power == nil
}

// Bound returns the setpoint the control cycle may write during the intervention: never more charging after an
// import intervention, never more discharging after an export intervention
func (iv Intervention) Bound(power float64) float64 {
	if iv.Power == nil {
		return power
	}
	if iv.Direction == Export {
		return min(power, *iv.Power)
	}
	return max(power, *iv.Power)
}

// Allows reports whether the control cycle may apply a battery mode during the intervention of a released battery.
// Normal always, otherwise only a mode that lowers the load in the direction the guard lowered it.
func (iv Intervention) Allows(mode api.BatteryMode) bool {
	switch {
	case iv.Power != nil || mode == api.BatteryNormal:
		return true
	case iv.Direction == Import:
		return mode == api.BatteryDischarge || mode == api.BatteryHoldCharge
	case iv.Direction == Export:
		return mode == api.BatteryCharge || mode == api.BatteryHoldDischarge || mode == api.BatteryHoldCharge
	default:
		return false
	}
}

type device struct {
	written *float64        // last setpoint of the control cycle, nil = not under power control
	mode    api.BatteryMode // last mode the control cycle applied
	iv      *Intervention
	fresh   bool // not taken over by the control cycle yet
}

// Coordinator is the only state the guard and the control cycle share. Its lock is held for map access only, the
// guard never waits for the control cycle.
type Coordinator struct {
	mu      sync.Mutex
	clock   clock.Clock
	devices map[string]*device
}

// NewCoordinator creates the shared guard state
func NewCoordinator() *Coordinator {
	return &Coordinator{
		clock:   clock.New(),
		devices: make(map[string]*device),
	}
}

func (c *Coordinator) device(name string) *device {
	d, ok := c.devices[name]
	if !ok {
		d = new(device)
		c.devices[name] = d
	}
	return d
}

// Report records what the control cycle wrote to a battery: its setpoint (nil = none) and its mode
func (c *Coordinator) Report(name string, written *float64, mode api.BatteryMode) {
	c.mu.Lock()
	defer c.mu.Unlock()
	d := c.device(name)
	d.written, d.mode = written, mode
}

// Take returns the running intervention of a battery and whether the control cycle sees it for the first time
func (c *Coordinator) Take(name string) (*Intervention, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	d, ok := c.devices[name]
	if !ok || d.iv == nil {
		return nil, false
	}

	if !c.clock.Now().Before(d.iv.Until) {
		d.iv, d.fresh = nil, false
		return nil, false
	}

	iv, fresh := *d.iv, d.fresh
	d.fresh = false
	return &iv, fresh
}

// state returns what the control cycle last wrote to a battery
func (c *Coordinator) state(name string) (*float64, api.BatteryMode) {
	c.mu.Lock()
	defer c.mu.Unlock()
	d := c.device(name)
	return d.written, d.mode
}

// Intervene records an intervention of the guard. It counts as the last write: the guard sees its own setpoint until
// the control cycle reports anew.
func (c *Coordinator) Intervene(name string, iv Intervention) {
	c.mu.Lock()
	defer c.mu.Unlock()
	d := c.device(name)
	d.iv, d.fresh = &iv, true
	if iv.Power != nil {
		d.written = new(*iv.Power)
	} else {
		d.written, d.mode = nil, api.BatteryNormal
	}
}
