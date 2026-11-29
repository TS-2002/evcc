// Package guard protects a circuit's fuse independently of the control cycle. Each guarded circuit runs its own loop
// that reads only the circuit meter, with a short timeout and no retries, and lowers the load of the batteries in the
// circuit when the measurement exceeds a limit by more than the margin. The guard only ever lowers a load: it moves
// battery setpoints towards less load, releases forced modes to normal, and never raises anything. Raising is the
// control cycle's job, which respects an intervention for the hold time.
package guard

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/benbjohnson/clock"
	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/core/circuit"
	"github.com/evcc-io/evcc/util"
	"github.com/evcc-io/evcc/util/grid"
)

// deadband below which a setpoint change is not written
const deadband = 1

// Limits returns the limits the guard protects, 0 = none: max power, max phase current, max export power
type Limits func() (maxPower, maxCurrent, maxExport float64)

// Battery is a controllable battery inside the guarded circuit
type Battery struct {
	Name, Title string
	Meter       api.Meter
}

// Status is the visible state of a guard
type Status struct {
	Margin float64 `json:"margin"`
	Blind  bool    `json:"blind,omitempty"`
	Last   *Event  `json:"lastIntervention,omitempty"`
}

// Event is an intervention of the guard
type Event struct {
	At        time.Time `json:"at"`
	Direction string    `json:"direction"`
	Excess    float64   `json:"excess"`
	Devices   []string  `json:"devices"`
}

// Guard is the fast guard of one circuit
type Guard struct {
	log       *util.Logger
	clock     clock.Clock
	title     string
	cfg       circuit.GuardConfig
	meter     api.Meter
	limits    Limits
	batteries []Battery
	phases    int
	coord     *Coordinator

	busy      sync.Map // device key → *atomic.Bool, a hanging call blocks only its own device
	lastValid time.Time
	blind     bool
	released  map[string]bool // released while blind
	idle      bool            // over the limit with nothing left to lower, warned

	mu     sync.Mutex
	status Status

	onTick func() // test only, called after each tick
}

// New creates the guard of a circuit. phases converts a phase current excess into battery power.
func New(log *util.Logger, title string, cfg circuit.GuardConfig, meter api.Meter, limits Limits, batteries []Battery, phases int, coord *Coordinator) *Guard {
	return &Guard{
		log:       log,
		clock:     clock.New(),
		title:     title,
		cfg:       cfg,
		meter:     meter,
		limits:    limits,
		batteries: batteries,
		phases:    max(phases, 1),
		coord:     coord,
		released:  make(map[string]bool),
		status:    Status{Margin: cfg.Margin},
	}
}

// Status returns the visible state of the guard
func (g *Guard) Status() Status {
	g.mu.Lock()
	defer g.mu.Unlock()
	res := g.status
	if res.Last != nil {
		last := *res.Last
		last.Devices = slices.Clone(last.Devices)
		res.Last = &last
	}
	return res
}

// Run runs the guard until the context ends. It never waits for the control cycle.
func (g *Guard) Run(ctx context.Context) {
	g.lastValid = g.clock.Now()

	tick := g.clock.Ticker(g.cfg.Interval)
	defer tick.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}

		g.tick()

		if g.onTick != nil {
			g.onTick()
		}
	}
}

// measurement is one reading of the guard
type measurement struct {
	power                  float64
	current, exportCurrent float64 // largest phase current drawn and fed, positive
	hasCurrent             bool
	maxPower, maxCurrent   float64
	maxExport              float64
	battery                map[string]float64 // measured battery power, positive discharges; missing = unreadable
}

func (g *Guard) tick() {
	now := g.clock.Now()

	m, ok := g.measure()
	if !ok {
		if g.clock.Since(g.lastValid) > g.cfg.Timeout {
			g.release(now)
		}
		return
	}

	if g.blind {
		g.log.INFO.Printf("guard %s: measuring again", g.title)
		g.blind = false
		clear(g.released)
		g.setBlind(false)
	}
	g.lastValid = now

	imp, exp := excess(m, g.cfg.Margin, g.phases)
	switch {
	case imp > 0:
		g.lower(now, m, Import, imp)
	case exp > 0:
		g.lower(now, m, Export, exp)
	default:
		g.idle = false
	}
}

// excess returns the import and export over the limits in W, 0 below limit × (1 + margin). The excess counts to the
// limit, not to the margin: the guard lowers the load to where the control cycle would hold it.
func excess(m measurement, margin float64, phases int) (imp, exp float64) {
	over := func(v, limit float64) float64 {
		if limit > 0 && v > limit*(1+margin) {
			return v - limit
		}
		return 0
	}

	imp = over(m.power, m.maxPower)
	exp = over(-m.power, m.maxExport)

	if m.hasCurrent {
		imp = max(imp, over(m.current, m.maxCurrent)*grid.Voltage*float64(phases))
		exp = max(exp, over(m.exportCurrent, m.maxCurrent)*grid.Voltage*float64(phases))
	}

	return imp, exp
}

// call runs fn for a device in its own goroutine. A device whose last call still hangs is skipped. The returned
// channel closes when fn returned, it is never closed for a skipped device.
func (g *Guard) call(key string, fn func()) <-chan struct{} {
	v, _ := g.busy.LoadOrStore(key, new(atomic.Bool))
	busy := v.(*atomic.Bool)

	done := make(chan struct{})
	if !busy.CompareAndSwap(false, true) {
		return done
	}

	go func() {
		defer busy.Store(false)
		fn()
		close(done)
	}()

	return done
}

// wait waits for the calls until the device timeout, it reports which returned in time
func (g *Guard) wait(calls map[string]<-chan struct{}) map[string]bool {
	res := make(map[string]bool, len(calls))
	deadline := g.clock.After(g.cfg.DeviceTimeout)

	for key, done := range calls {
		select {
		case <-done:
			res[key] = true
		case <-deadline:
			// the deadline fired, the remaining calls only count if they are done already
			for key, done := range calls {
				select {
				case <-done:
					res[key] = true
				default:
				}
			}
			return res
		}
	}

	return res
}

const meterKey = "\x00meter"

// measure reads the circuit meter, its limits and the batteries, each with the device timeout and without retries
func (g *Guard) measure() (measurement, bool) {
	var (
		m       measurement
		meterOK bool
		mu      sync.Mutex
	)
	m.battery = make(map[string]float64)

	calls := map[string]<-chan struct{}{
		meterKey: g.call(meterKey, func() {
			power, err := g.meter.CurrentPower()
			if err != nil {
				g.log.DEBUG.Printf("guard %s: power: %v", g.title, err)
				return
			}

			var cur, exp float64
			hasCurrent := false
			if pm, ok := api.Cap[api.PhaseCurrents](g.meter); ok {
				if i1, i2, i3, err := pm.Currents(); err == nil {
					var p1, p2, p3 float64
					if pp, ok := api.Cap[api.PhasePowers](g.meter); ok {
						if p1, p2, p3, err = pp.Powers(); err != nil {
							// unsigned currents overestimate the load, which is safe for import
							p1, p2, p3 = 0, 0, 0
						}
					}
					s1, s2, s3 := util.SignFromPower(i1, p1), util.SignFromPower(i2, p2), util.SignFromPower(i3, p3)
					cur, exp, hasCurrent = max(s1, s2, s3), max(0, -min(s1, s2, s3)), true
				} else {
					g.log.DEBUG.Printf("guard %s: currents: %v", g.title, err)
				}
			}

			maxPower, maxCurrent, maxExport := g.limits()

			mu.Lock()
			defer mu.Unlock()
			m.power, m.current, m.exportCurrent, m.hasCurrent = power, cur, exp, hasCurrent
			m.maxPower, m.maxCurrent, m.maxExport = maxPower, maxCurrent, maxExport
			meterOK = true
		}),
	}

	for _, b := range g.batteries {
		calls[b.Name] = g.call(b.Name, func() {
			power, err := b.Meter.CurrentPower()
			if err != nil {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			m.battery[b.Name] = power
		})
	}

	done := g.wait(calls)

	mu.Lock()
	defer mu.Unlock()

	if !done[meterKey] || !meterOK {
		return measurement{}, false
	}

	// a battery read that did not return in time does not count, even if it lands later
	for name := range m.battery {
		if !done[name] {
			delete(m.battery, name)
		}
	}

	return m, true
}

// action is a write to one battery
type action struct {
	b     Battery
	power *float64 // setpoint, nil = normal
	text  string
}

// lower lowers the load in the direction until the excess is covered: power setpoints first, then forced modes to
// normal. A power controlled battery that could not be measured is released to normal, it is never forced blind.
func (g *Guard) lower(now time.Time, m measurement, dir Direction, excess float64) {
	type candidate struct {
		b                 Battery
		written, measured float64
		charge, discharge float64 // limits, 0 = unknown
	}

	var (
		setpoints []candidate
		actions   []action
	)

	for _, b := range g.batteries {
		written, _ := g.coord.state(b.Name)
		measured, hasMeasured := m.battery[b.Name]

		if written != nil && api.HasCap[api.BatteryPowerController](b.Meter) {
			if !hasMeasured {
				actions = append(actions, action{b: b, text: "normal (unmeasured)"})
				continue
			}

			c := candidate{b: b, written: *written, measured: measured}
			if bpl, ok := api.Cap[api.BatteryPowerLimiter](b.Meter); ok {
				if charge, discharge, err := bpl.GetPowerLimits(); err == nil {
					c.charge, c.discharge = charge, discharge
				}
			}
			setpoints = append(setpoints, c)
		}
	}

	// share the excess by what each battery can still give in the direction
	room := func(c candidate) float64 {
		if dir == Export {
			return max(0, c.measured)
		}
		if c.discharge > 0 {
			return max(0, c.discharge-c.measured)
		}
		return math.Inf(1)
	}

	var total float64
	unlimited := 0
	for _, c := range setpoints {
		if r := room(c); math.IsInf(r, 1) {
			unlimited++
		} else {
			total += r
		}
	}

	remaining := excess
	for _, c := range setpoints {
		r := room(c)

		var share float64
		switch {
		case unlimited > 0 && math.IsInf(r, 1):
			share = excess / float64(unlimited)
		case unlimited > 0:
			share = r
		case total > 0:
			share = excess * r / total
		}
		share = min(share, r)

		var target float64
		if dir == Export {
			// less discharge, never charging, never more than written
			target = min(c.written, max(0, c.measured-share))
		} else {
			// less charging or more discharge, never less than written
			target = max(c.written, c.measured+share)
			if c.discharge > 0 {
				target = max(c.written, min(target, c.discharge))
			}
		}

		if dir == Export {
			remaining -= max(0, c.measured-target)
		} else {
			remaining -= max(0, target-c.measured)
		}

		if math.Abs(target-c.written) < deadband {
			continue
		}

		actions = append(actions, action{b: c.b, power: new(target), text: fmt.Sprintf("%.0fW", target)})
	}

	// what the setpoints do not cover: forced modes against the direction to normal
	if remaining > deadband {
		for _, b := range g.batteries {
			written, mode := g.coord.state(b.Name)
			if written != nil || !api.HasCap[api.BatteryController](b.Meter) {
				continue
			}
			// a battery evcc never set controls itself, one in a mode that lowers the load in the direction stays
			if mode == api.BatteryUnknown || (Intervention{Direction: dir}).Allows(mode) {
				continue
			}
			actions = append(actions, action{b: b, text: "normal"})
		}
	}

	g.apply(now, dir, excess, m, actions)
}

// release puts all batteries of the circuit to normal while the guard is blind, renewing the hold every tick
func (g *Guard) release(now time.Time) {
	if !g.blind {
		g.log.WARN.Printf("guard %s: no measurement for %v, releasing the batteries to normal", g.title, g.clock.Since(g.lastValid).Truncate(time.Second))
		g.blind = true
		g.setBlind(true)
	}

	var actions []action
	for _, b := range g.batteries {
		if !api.HasCap[api.BatteryController](b.Meter) {
			continue
		}
		if g.released[b.Name] {
			// renew the hold, the device is normal already
			g.coord.Intervene(b.Name, Intervention{Direction: Release, Until: now.Add(g.cfg.Hold + g.cfg.Timeout)})
			continue
		}
		actions = append(actions, action{b: b, text: "normal"})
	}

	ok := g.write(now, Release, actions)
	for name := range ok {
		g.released[name] = true
	}
}

// apply writes the actions and logs the intervention
func (g *Guard) apply(now time.Time, dir Direction, excess float64, m measurement, actions []action) {
	// nothing left to lower: warn once per overload, the control cycle reports it too
	if len(actions) == 0 {
		log := g.log.DEBUG
		if !g.idle {
			log = g.log.WARN
		}
		g.idle = true
		log.Printf("guard %s: %s %.0fW over the limit (%s), no battery left to lower", g.title, dir, excess, m.describe())
		return
	}
	g.idle = false

	g.write(now, dir, actions)

	devices := make([]string, 0, len(actions))
	for _, a := range actions {
		devices = append(devices, a.b.Title+" "+a.text)
	}

	g.log.WARN.Printf("guard %s: %s %.0fW over the limit (%s), lowering %s", g.title, dir, excess, m.describe(), strings.Join(devices, ", "))

	g.mu.Lock()
	defer g.mu.Unlock()
	g.status.Last = &Event{At: now, Direction: dir.String(), Excess: math.Round(excess), Devices: devices}
}

// write runs the actions in parallel, each with the device timeout. The intervention is recorded for every action,
// a write that hangs or fails leaves the device in an unknown state and the bound is the safe side. It returns the
// devices written in time.
func (g *Guard) write(now time.Time, dir Direction, actions []action) map[string]bool {
	calls := make(map[string]<-chan struct{}, len(actions))
	errs := make(map[string]error, len(actions))
	var mu sync.Mutex

	for _, a := range actions {
		g.coord.Intervene(a.b.Name, Intervention{Direction: dir, Power: a.power, Until: now.Add(g.cfg.Hold)})

		calls[a.b.Name] = g.call(a.b.Name, func() {
			var err error
			if a.power != nil {
				if bpc, ok := api.Cap[api.BatteryPowerController](a.b.Meter); ok {
					err = bpc.SetBatteryPower(*a.power)
				}
			} else if bc, ok := api.Cap[api.BatteryController](a.b.Meter); ok {
				err = bc.SetBatteryMode(api.BatteryNormal)
			}
			mu.Lock()
			defer mu.Unlock()
			errs[a.b.Name] = err
		})
	}

	done := g.wait(calls)

	mu.Lock()
	defer mu.Unlock()

	res := make(map[string]bool, len(done))
	for _, a := range actions {
		switch err := errs[a.b.Name]; {
		case !done[a.b.Name]:
			g.log.ERROR.Printf("guard %s: %s: no response within %v", g.title, a.b.Title, g.cfg.DeviceTimeout)
		case err != nil:
			g.log.ERROR.Printf("guard %s: %s: %v", g.title, a.b.Title, err)
		default:
			res[a.b.Name] = true
		}
	}

	return res
}

func (g *Guard) setBlind(blind bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.status.Blind = blind
}

func (m measurement) describe() string {
	res := fmt.Sprintf("%.0fW", m.power)
	if m.maxPower > 0 {
		res += fmt.Sprintf(" of %.0fW", m.maxPower)
	}
	if m.hasCurrent && m.maxCurrent > 0 {
		res += fmt.Sprintf(", %.1fA/-%.1fA of %.1fA", m.current, m.exportCurrent, m.maxCurrent)
	}
	if m.maxExport > 0 {
		res += fmt.Sprintf(", export limit %.0fW", m.maxExport)
	}
	return res
}
