// Package guard protects the fuses of the circuits independently of the control cycle. One loop beside the cycle
// reads only the circuit meters and the batteries in them, each with a short timeout and no retries, and lowers the
// load of the batteries when a measurement exceeds a limit by more than the margin. The guard only ever lowers: it
// moves battery setpoints towards less load and releases held modes to normal. Raising is the control cycle's job,
// which respects an intervention for the hold time. All writes to a battery, the cycle's and the guard's, go through
// its Writer.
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

// blindWarnInterval limits the warning of a circuit that keeps going blind, a slow meter would flood the log
const blindWarnInterval = 10 * time.Minute

// Limits returns the limits the guard protects, 0 = none: max power, max phase current, max export power. It must
// never call a device: the guard does not wait for anything but the meters.
type Limits func() (maxPower, maxCurrent, maxExport float64)

// Circuit is a guarded circuit
type Circuit struct {
	Name, Title string
	Config      circuit.GuardConfig
	Meter       api.Meter
	Limits      Limits
	Batteries   []string // names of the controllable batteries inside the circuit, at any depth
	Loadpoints  []string // names of the loadpoints inside the circuit, at any depth, in config order
}

// Battery is a controllable battery inside a guarded circuit
type Battery struct {
	Name, Title string
	Meter       api.Meter // read for its power, written through Writer only
	Writer      *Writer
	Phases      int // converts a phase current excess into battery power, 0 = three
}

// Status is the visible state of a circuit's guard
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

type circuitState struct {
	Circuit
	lastValid   time.Time
	blind       bool
	blindWarned time.Time
	idle        bool // over the limit with nothing left to lower, warned

	mu     sync.Mutex
	status Status
}

// Guard is the one guard loop over all guarded circuits
type Guard struct {
	log           *util.Logger
	clock         clock.Clock
	interval      time.Duration
	deviceTimeout time.Duration
	circuits      []*circuitState
	batteries     map[string]*Battery
	loadpoints    map[string]*Loadpoint
	lpStates      map[string]*lpState

	busy sync.Map // device key → *atomic.Bool, a hanging call blocks only its own device

	started time.Time

	onTick func() // test only, called after each tick
}

// New creates the guard of the circuits. The loop runs at the shortest interval and device timeout among them.
func New(log *util.Logger, circuits []Circuit, batteries []Battery, loadpoints []Loadpoint) *Guard {
	g := &Guard{
		log:        log,
		clock:      clock.New(),
		batteries:  make(map[string]*Battery, len(batteries)),
		loadpoints: make(map[string]*Loadpoint, len(loadpoints)),
		lpStates:   make(map[string]*lpState),
	}

	for _, lp := range loadpoints {
		g.loadpoints[lp.Name] = &lp
	}

	for _, c := range circuits {
		if g.interval == 0 || c.Config.Interval < g.interval {
			g.interval = c.Config.Interval
		}
		if g.deviceTimeout == 0 || c.Config.DeviceTimeout < g.deviceTimeout {
			g.deviceTimeout = c.Config.DeviceTimeout
		}
		g.circuits = append(g.circuits, &circuitState{Circuit: c, status: Status{Margin: c.Config.Margin}})
	}

	for _, b := range batteries {
		if b.Phases == 0 {
			b.Phases = 3
		}
		g.batteries[b.Name] = &b
	}

	return g
}

// Status returns the visible state of a circuit's guard, false when the circuit is not guarded
func (g *Guard) Status(name string) (Status, bool) {
	for _, c := range g.circuits {
		if c.Name != name {
			continue
		}

		c.mu.Lock()
		defer c.mu.Unlock()

		res := c.status
		if res.Last != nil {
			last := *res.Last
			last.Devices = slices.Clone(last.Devices)
			res.Last = &last
		}
		return res, true
	}
	return Status{}, false
}

// Run runs the guard until the context ends. It never waits for the control cycle.
func (g *Guard) Run(ctx context.Context) {
	g.start()

	tick := g.clock.Ticker(g.interval)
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

func (g *Guard) start() {
	g.started = g.clock.Now()
	for _, c := range g.circuits {
		c.lastValid = g.started
	}
}

// measurement is one reading of a circuit
type measurement struct {
	power                  float64
	current, exportCurrent float64 // largest phase current drawn and fed, positive
	hasCurrent, signed     bool    // signed: the currents carry their direction
	maxPower, maxCurrent   float64
	maxExport              float64
}

// excess is what a circuit is over its limits: power in W, current in A per phase
type excess struct {
	impPower, expPower     float64
	impCurrent, expCurrent float64
	signed                 bool
}

func (e excess) any() bool {
	return e.impPower > 0 || e.expPower > 0 || e.impCurrent > 0 || e.expCurrent > 0
}

func (e excess) direction() Direction {
	if e.impPower > 0 || e.impCurrent > 0 {
		return Import
	}
	return Export
}

// watts returns the excess in W for display, the current converted with three phases
func (e excess) watts() float64 {
	if e.direction() == Import {
		return max(e.impPower, e.impCurrent*grid.Voltage*3)
	}
	return max(e.expPower, e.expCurrent*grid.Voltage*3)
}

// over returns what is over the limits beyond limit × (1 + margin), counted to the limit: the guard lowers the load
// to where the control cycle would hold it. A limit of 0 is none. Without signed currents an export overcurrent reads
// as import, the direction of a current overload is then unknown.
func over(m measurement, margin float64) excess {
	beyond := func(v, limit float64) float64 {
		if limit > 0 && v > limit*(1+margin) {
			return v - limit
		}
		return 0
	}

	e := excess{
		impPower: beyond(m.power, m.maxPower),
		expPower: beyond(-m.power, m.maxExport),
		signed:   m.signed,
	}

	if m.hasCurrent {
		e.impCurrent = beyond(m.current, m.maxCurrent)
		if m.signed {
			e.expCurrent = beyond(m.exportCurrent, m.maxCurrent)
		}
	}

	return e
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
	deadline := g.clock.After(g.deviceTimeout)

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

// keys of the in-flight calls: a read that hangs does not keep a write to the same device from being tried
const (
	meterPrefix = "\x00circuit:"
	readPrefix  = "\x00read:"
)

// measure reads the circuit meters and the batteries in parallel, each with the device timeout and without retries.
// A missing circuit has no measurement, a missing battery no power.
func (g *Guard) measure() (map[string]measurement, map[string]float64) {
	var mu sync.Mutex
	circuits := make(map[string]measurement)
	batteries := make(map[string]float64)

	calls := make(map[string]<-chan struct{})

	for _, c := range g.circuits {
		calls[meterPrefix+c.Name] = g.call(meterPrefix+c.Name, func() {
			m, ok := readCircuit(c.Meter)
			if !ok {
				return
			}
			m.maxPower, m.maxCurrent, m.maxExport = c.Limits()

			mu.Lock()
			defer mu.Unlock()
			circuits[c.Name] = m
		})
	}

	for name, b := range g.batteries {
		calls[readPrefix+name] = g.call(readPrefix+name, func() {
			power, err := b.Meter.CurrentPower()
			if err != nil {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			batteries[name] = power
		})
	}

	done := g.wait(calls)

	mu.Lock()
	defer mu.Unlock()

	// a read that did not return in time does not count, even if it lands later
	resC := make(map[string]measurement, len(circuits))
	for name, m := range circuits {
		if done[meterPrefix+name] {
			resC[name] = m
		}
	}
	resB := make(map[string]float64, len(batteries))
	for name, p := range batteries {
		if done[readPrefix+name] {
			resB[name] = p
		}
	}

	return resC, resB
}

// readCircuit reads power and phase currents of a circuit meter
func readCircuit(meter api.Meter) (measurement, bool) {
	var m measurement

	power, err := meter.CurrentPower()
	if err != nil {
		return m, false
	}
	m.power = power

	pm, ok := api.Cap[api.PhaseCurrents](meter)
	if !ok {
		return m, true
	}

	i1, i2, i3, err := pm.Currents()
	if err != nil {
		// a meter that measures currents but cannot read them now is not measuring
		return m, false
	}

	var p1, p2, p3 float64
	if pp, ok := api.Cap[api.PhasePowers](meter); ok {
		if p1, p2, p3, err = pp.Powers(); err == nil {
			m.signed = true
		} else {
			p1, p2, p3 = 0, 0, 0
		}
	}

	// unsigned currents count as drawn, which overestimates the import
	s1, s2, s3 := util.SignFromPower(i1, p1), util.SignFromPower(i2, p2), util.SignFromPower(i3, p3)
	m.current, m.exportCurrent, m.hasCurrent = max(s1, s2, s3), max(0, -min(s1, s2, s3)), true

	return m, true
}

// demand is what the circuits require from one battery in this tick
type demand struct {
	dir        Direction
	chargeOnly bool
	target     *float64 // setpoint, the most relief over all circuits
	release    bool     // release a mode against the direction to normal
	unmeasured bool     // a setpoint battery that could not be read: released
	hold       time.Duration
	circuits   []*circuitState
}

// merge adds a circuit's requirement. Blind wins over everything, import over export: the guard never adds import
// to relieve export.
func (d *demand) merge(c *circuitState, dir Direction, chargeOnly bool, target *float64, release bool, hold time.Duration) {
	switch {
	case d.circuits == nil:
		d.dir, d.chargeOnly = dir, chargeOnly
	case d.dir == Release:
		d.hold = max(d.hold, hold)
		d.circuits = append(d.circuits, c)
		return
	case dir == Release || d.dir == Export && dir == Import:
		circuits := d.circuits
		*d = demand{dir: dir, chargeOnly: chargeOnly, circuits: circuits}
	case d.dir == Import && dir == Export:
		return
	default:
		d.chargeOnly = d.chargeOnly || chargeOnly
	}

	if target != nil {
		switch {
		case d.target == nil:
			d.target = new(*target)
		case dir == Export:
			d.target = new(min(*d.target, *target))
		default:
			d.target = new(max(*d.target, *target))
		}
	}

	d.release = d.release || release
	d.hold = max(d.hold, hold)
	d.circuits = append(d.circuits, c)
}

func (g *Guard) tick() {
	now := g.clock.Now()
	circuits, batteries := g.measure()

	demands := make(map[string]*demand)
	need := func(name string) *demand {
		d, ok := demands[name]
		if !ok {
			d = new(demand)
			demands[name] = d
		}
		return d
	}

	lpDemands := make(map[string]*lpDemand)
	needLP := func(name string) *lpDemand {
		d, ok := lpDemands[name]
		if !ok {
			d = new(lpDemand)
			lpDemands[name] = d
		}
		return d
	}

	excesses := make(map[*circuitState]excess)

	for _, c := range g.circuits {
		m, ok := circuits[c.Name]
		if !ok {
			if g.clock.Since(c.lastValid) > c.Config.Timeout {
				g.goBlind(now, c)
				for _, name := range c.Batteries {
					need(name).merge(c, Release, false, nil, true, c.Config.Hold+c.Config.Timeout)
				}
			}
			continue
		}

		if c.blind {
			g.log.INFO.Printf("guard %s: measuring again", c.Title)
			c.blind = false
			c.setBlind(false)
		}
		c.lastValid = now

		// within the margin only the control cycle lowers
		e := over(m, c.Config.Margin)

		if !e.any() {
			c.idle = false
			continue
		}

		excesses[c] = e

		// the loadpoints take what the batteries do not cover of an import, lowering them never helps an export
		if uncoveredW, uncoveredA := g.plan(c, e, batteries, need); e.direction() == Import {
			g.planLoadpoints(now, c, uncoveredW, uncoveredA, needLP)
		}
	}

	if len(demands) == 0 && len(lpDemands) == 0 && len(excesses) == 0 {
		return
	}

	g.apply(now, demands, lpDemands, excesses, circuits)
}

// plan distributes a circuit's excess over its batteries: setpoints first, shared by what each can still give, then
// modes against the direction to normal for what the setpoints do not cover. A setpoint battery that could not be
// read is released, it is never moved blind.
func (g *Guard) plan(c *circuitState, e excess, measured map[string]float64, need func(string) *demand) (uncoveredW, uncoveredA float64) {
	dir := e.direction()
	hold := c.Config.Hold

	type candidate struct {
		name      string
		phases    float64
		measured  float64
		discharge float64 // limit, 0 = unknown
	}

	var setpoints []candidate
	for _, name := range c.Batteries {
		b := g.batteries[name]
		if b == nil || !api.HasCap[api.BatteryPowerController](b.Meter) {
			continue
		}

		p, ok := measured[name]
		if !ok {
			d := need(name)
			d.merge(c, dir, false, nil, true, hold)
			d.unmeasured = true
			continue
		}

		cand := candidate{name: name, phases: float64(b.Phases), measured: p}
		if bpl, ok := api.Cap[api.BatteryPowerLimiter](b.Meter); ok {
			if _, discharge, err := bpl.GetPowerLimits(); err == nil {
				cand.discharge = discharge
			}
		}
		setpoints = append(setpoints, cand)
	}

	// room in W in the direction: the discharge on export, the charging when the direction is unknown, else the
	// discharge headroom
	room := func(s candidate, chargeOnly bool) float64 {
		switch {
		case dir == Export:
			return max(0, s.measured)
		case chargeOnly:
			return max(0, -s.measured)
		case s.discharge > 0:
			return max(0, s.discharge-s.measured)
		default:
			return math.Inf(1)
		}
	}

	// distribute shares an excess in units over the setpoints, factor converts a unit into W per battery. It returns
	// what stays uncovered.
	distribute := func(excess float64, factor func(candidate) float64, chargeOnly bool) float64 {
		if excess <= 0 {
			return 0
		}

		var total float64
		unlimited := 0
		for _, s := range setpoints {
			if r := room(s, chargeOnly); math.IsInf(r, 1) {
				unlimited++
			} else {
				total += r / factor(s)
			}
		}

		remaining := excess
		for _, s := range setpoints {
			r := room(s, chargeOnly) / factor(s)
			if r <= 0 {
				continue
			}

			var share float64
			switch {
			case math.IsInf(r, 1):
				share = excess / float64(unlimited)
			case unlimited > 0:
				share = r
			default:
				share = excess * r / total
			}
			share = min(share, r)
			remaining -= share

			// the whole room lands exactly on its edge, a unit conversion must not leave a rest
			delta := share * factor(s)
			if share >= r {
				delta = room(s, chargeOnly)
			}

			var target float64
			switch {
			case dir == Export:
				target = max(0, math.Floor(s.measured-delta))
			case chargeOnly:
				// unknown direction: less charging only, never discharging
				target = min(0, math.Ceil(s.measured+delta))
			default:
				target = math.Ceil(s.measured + delta)
				if s.discharge > 0 {
					target = min(target, s.discharge)
				}
			}

			need(s.name).merge(c, dir, chargeOnly, &target, false, hold)
		}

		return max(0, remaining)
	}

	watts := func(candidate) float64 { return 1 }
	amps := func(s candidate) float64 { return grid.Voltage * s.phases }

	chargeOnly := false
	if dir == Import {
		uncoveredW = distribute(e.impPower, watts, false)
		// a current overload of unknown direction only lowers charging. It marks the battery's whole demand, also a
		// power excess in the same tick loses its discharge relief: the safe side.
		chargeOnly = e.impCurrent > 0 && !e.signed
		uncoveredA = distribute(e.impCurrent, amps, chargeOnly)
	} else {
		uncoveredW = distribute(e.expPower, watts, false)
		uncoveredA = distribute(e.expCurrent, amps, false)
	}

	if uncoveredW+uncoveredA*grid.Voltage <= deadband {
		return 0, 0
	}

	// what the setpoints do not cover: the modes of the batteries without setpoint, decided at write time. Whether a
	// released mode covers is only seen in the next tick, the loadpoints count with the setpoints alone.
	for _, name := range c.Batteries {
		need(name).merge(c, dir, chargeOnly, nil, true, hold)
	}

	return uncoveredW, uncoveredA
}

// write is the result of one battery's write
type write struct {
	iv  Intervention
	ok  bool // something was written
	err error
}

// apply writes the demands in parallel, once per battery, and logs each circuit's intervention
func (g *Guard) apply(now time.Time, demands map[string]*demand, lpDemands map[string]*lpDemand, excesses map[*circuitState]excess, circuits map[string]measurement) {
	var mu sync.Mutex
	results := make(map[string]write, len(demands))
	lpResults := make(map[string]lpWrite, len(lpDemands))
	calls := make(map[string]<-chan struct{}, len(demands)+len(lpDemands))

	g.startLoadpoints(now, lpDemands, calls, func(name string, res lpWrite) {
		mu.Lock()
		defer mu.Unlock()
		lpResults[name] = res
	})

	for name, d := range demands {
		b := g.batteries[name]
		if b == nil || b.Writer == nil {
			continue
		}

		iv := Intervention{Direction: d.dir, ChargeOnly: d.chargeOnly, Until: now.Add(d.hold)}

		calls[name] = g.call(name, func() {
			var res write
			if d.dir == Release {
				res.iv, res.ok, res.err = b.Writer.release(iv)
			} else {
				res.iv, res.ok, res.err = b.Writer.lower(iv, decide(d))
			}
			mu.Lock()
			defer mu.Unlock()
			results[name] = res
		})
	}

	done := g.wait(calls)

	mu.Lock()
	defer mu.Unlock()

	// per circuit: what was lowered
	lowered := make(map[*circuitState][]string)
	for name, d := range demands {
		if _, called := calls[name]; !called {
			continue
		}

		b := g.batteries[name]
		res := results[name]

		var text string
		switch {
		case !done[name]:
			g.log.ERROR.Printf("guard: %s: no response within %v", b.Title, g.deviceTimeout)
			continue
		case res.err != nil:
			g.log.ERROR.Printf("guard: %s: %v", b.Title, res.err)
			continue
		case !res.ok:
			continue
		case res.iv.Power != nil:
			text = fmt.Sprintf("%s %.0fW", b.Title, *res.iv.Power)
		case d.unmeasured:
			text = b.Title + " normal (unmeasured)"
		default:
			text = b.Title + " normal"
		}

		for _, c := range d.circuits {
			lowered[c] = append(lowered[c], text)
		}
	}

	g.finishLoadpoints(now, lpDemands, done, lpResults, lowered)

	for c, e := range excesses {
		devices := lowered[c]
		slices.Sort(devices)
		m := circuits[c.Name]

		if len(devices) == 0 {
			// nothing left to lower: warn once per overload, the control cycle reports it too
			log := g.log.DEBUG
			if !c.idle {
				log = g.log.WARN
			}
			c.idle = true
			log.Printf("guard %s: %s %.0fW over the limit (%s), no battery left to lower", c.Title, e.direction(), e.watts(), m.describe())
			continue
		}
		c.idle = false

		g.log.WARN.Printf("guard %s: %s %.0fW over the limit (%s), lowering %s", c.Title, e.direction(), e.watts(), m.describe(), strings.Join(devices, ", "))
		c.setLast(&Event{At: now, Direction: e.direction().String(), Excess: math.Round(e.watts()), Devices: devices})
	}

	// released while blind
	for c, devices := range lowered {
		if _, ok := excesses[c]; ok {
			continue
		}
		slices.Sort(devices)
		c.setLast(&Event{At: now, Direction: Release.String(), Devices: devices})
	}
}

// decide returns the plan of a demand, applied under the writer's lock against what was written last
func decide(d *demand) plan {
	return func(written *float64, mode api.BatteryMode) (*float64, bool) {
		// a battery that holds a setpoint: moved towards less load, never raised, released when unmeasured
		if written != nil {
			switch {
			case d.unmeasured:
				return nil, true
			case d.target == nil:
				return nil, false
			case d.dir == Export:
				// less discharging, never charging
				if *written <= 0 {
					return nil, false
				}
				target := min(*written, *d.target)
				if *written-target < deadband {
					return nil, false
				}
				return &target, false
			default:
				target := max(*written, *d.target)
				// unknown direction: never more discharging than written
				if d.chargeOnly {
					target = min(target, max(*written, 0))
				}
				if target-*written < deadband {
					return nil, false
				}
				return &target, false
			}
		}

		// a battery evcc never set, or one in normal, controls itself
		if !d.release || mode == api.BatteryUnknown || mode == api.BatteryNormal {
			return nil, false
		}

		if (Intervention{Direction: d.dir, ChargeOnly: d.chargeOnly}).Allows(mode) {
			return nil, false
		}

		return nil, true
	}
}

// goBlind marks a circuit blind, warning at most every blindWarnInterval
func (g *Guard) goBlind(now time.Time, c *circuitState) {
	if c.blind {
		return
	}
	c.blind = true
	c.setBlind(true)

	log := g.log.INFO
	if c.blindWarned.IsZero() || now.Sub(c.blindWarned) >= blindWarnInterval {
		log, c.blindWarned = g.log.WARN, now
	}
	log.Printf("guard %s: no measurement for %v, releasing the batteries to normal", c.Title, g.clock.Since(c.lastValid).Truncate(time.Second))
}

func (c *circuitState) setBlind(blind bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.status.Blind = blind
}

func (c *circuitState) setLast(e *Event) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.status.Last = e
}

func (m measurement) describe() string {
	res := fmt.Sprintf("%.0fW", m.power)
	if m.maxPower > 0 {
		res += fmt.Sprintf(" of %.0fW", m.maxPower)
	}
	if m.hasCurrent && m.maxCurrent > 0 {
		res += fmt.Sprintf(", %.1fA", m.current)
		if m.signed {
			res += fmt.Sprintf("/-%.1fA", m.exportCurrent)
		}
		res += fmt.Sprintf(" of %.1fA", m.maxCurrent)
	}
	if m.maxExport > 0 {
		res += fmt.Sprintf(", export limit %.0fW", m.maxExport)
	}
	return res
}
