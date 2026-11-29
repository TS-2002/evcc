package guard

import (
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/evcc-io/evcc/util/grid"
)

// Loadpoint is a loadpoint inside a guarded circuit, written through its ChargerWriter only
type Loadpoint struct {
	Name, Title string
	Writer      *ChargerWriter
}

// lpState is the guard's memory of a loadpoint it lowered. A car follows a lower current only after seconds (up to
// 5 s by IEC 61851-1, plus meter latency): within the settle window the guard keeps measuring the old load. It then
// computes from the current offered before its first reduction, so reductions do not add up, and switches off only
// after the window.
type lpState struct {
	baseline    float64 // offered before the first reduction of the episode
	ceiling     float64 // last current the guard set
	settleUntil time.Time
}

// lpDemand is what the circuits require from one loadpoint in this tick
type lpDemand struct {
	target   float64 // highest current, the most relief over all circuits
	baseline float64 // offered before the episode's first reduction, starts the settle window
	off      bool    // switch off
	hold     time.Duration
	circuits []*circuitState
}

func (d *lpDemand) merge(c *circuitState, baseline, target float64, off bool, hold time.Duration) {
	if d.circuits == nil || target < d.target {
		d.target = target
	}
	d.baseline = max(d.baseline, baseline)
	d.off = d.off || off
	d.hold = max(d.hold, hold)
	d.circuits = append(d.circuits, c)
}

// settleWindow is how long the guard waits for a car to follow a reduction
func (g *Guard) settleWindow() time.Duration {
	return 2 * g.interval
}

// planLoadpoints lowers the loadpoints of a circuit for the import the batteries do not cover: first all towards
// their min current, shared by what each can still give, then off one after the other, the last one first, until it
// is covered. Off only after the settle window. Power excess in W, current excess in A per phase.
func (g *Guard) planLoadpoints(now time.Time, c *circuitState, uncoveredW, uncoveredA float64, need func(string) *lpDemand) {
	if uncoveredW <= deadband && uncoveredA*grid.Voltage <= deadband {
		return
	}

	type candidate struct {
		name     string
		base     float64 // current the reduction is computed from
		min      float64
		phases   float64
		settling bool
		ceiling  float64 // the guard's last ceiling while settling, else the offered current
	}

	var cc []candidate
	for _, name := range c.Loadpoints {
		lp := g.loadpoints[name]
		if lp == nil || lp.Writer == nil {
			continue
		}

		// a loadpoint whose write is in flight or that offers nothing is skipped. Its share falls on the others, which
		// are lowered more: the safe side.
		current, phases, ok := lp.Writer.offered()
		if !ok {
			continue
		}

		cand := candidate{name: name, base: current, min: lp.Writer.min(), phases: float64(phases), ceiling: current}
		if st := g.lpStates[name]; st != nil && now.Before(st.settleUntil) {
			cand.base, cand.ceiling, cand.settling = st.baseline, st.ceiling, true
		}
		cc = append(cc, cand)
	}

	if len(cc) == 0 {
		return
	}

	targets := make(map[string]float64, len(cc))
	for _, s := range cc {
		targets[s.name] = s.base
	}

	room := func(s candidate) float64 { return max(0, s.base-s.min) }

	// power: shared by what each can still give in W
	if uncoveredW > deadband {
		var total float64
		for _, s := range cc {
			total += room(s) * grid.Voltage * s.phases
		}
		for _, s := range cc {
			if total <= 0 {
				break
			}
			roomW := room(s) * grid.Voltage * s.phases
			shareW := min(roomW, uncoveredW*roomW/total)
			targets[s.name] = min(targets[s.name], s.base-shareW/(grid.Voltage*s.phases))
		}
		uncoveredW = max(0, uncoveredW-total)
	}

	// current: the three-phase loadpoints lower every phase, shared by their room; a single-phase one may sit on the
	// overloaded phase or not, it counts fully but only after the three-phase ones
	if uncoveredA > 0 {
		var total float64
		for _, s := range cc {
			if s.phases > 1 {
				total += room(s)
			}
		}
		remaining := uncoveredA
		for _, s := range cc {
			if s.phases <= 1 || total <= 0 {
				continue
			}
			share := min(room(s), uncoveredA*room(s)/total)
			targets[s.name] = min(targets[s.name], s.base-share)
		}
		remaining = max(0, remaining-total)

		for _, s := range cc {
			if s.phases > 1 || remaining <= 0 {
				continue
			}
			targets[s.name] = min(targets[s.name], s.base-min(room(s), remaining))
		}

		// what single-phase loadpoints give is not counted, their phase is unknown
		uncoveredA = remaining
	}

	// still uncovered at min current: off, the last loadpoint first, only after its settle window
	off := make(map[string]bool)
	if uncoveredW > deadband || uncoveredA > 0 {
		for _, s := range slices.Backward(cc) {
			if uncoveredW <= deadband && uncoveredA <= 0 {
				break
			}
			if s.settling || s.ceiling > s.min {
				continue
			}
			off[s.name] = true
			uncoveredW -= s.min * grid.Voltage * s.phases
			uncoveredA -= s.min
		}
	}

	for _, s := range cc {
		// to the mA towards less load, but never below min current: off is only ever the explicit step above
		target := max(math.Floor(targets[s.name]*1000)/1000, s.min)

		switch {
		case off[s.name]:
			need(s.name).merge(c, s.base, 0, true, c.Config.Hold)
		case target < s.ceiling:
			need(s.name).merge(c, s.base, target, false, c.Config.Hold)
		}
	}
}

// lpWrite is the result of one loadpoint's write
type lpWrite struct {
	iv  ChargerIntervention
	ok  bool
	err error
}

// lpPrefix keeps the loadpoints' calls apart from the batteries'
const lpPrefix = "\x00lp:"

// startLoadpoints starts the loadpoint writes
func (g *Guard) startLoadpoints(now time.Time, demands map[string]*lpDemand, calls map[string]<-chan struct{}, store func(string, lpWrite)) {
	for name, d := range demands {
		lp := g.loadpoints[name]
		if lp == nil || lp.Writer == nil {
			continue
		}

		until := now.Add(d.hold)
		calls[lpPrefix+name] = g.call(lpPrefix+name, func() {
			var res lpWrite
			res.iv, res.ok, res.err = lp.Writer.lower(until, func(current float64, _ bool, _ int) (float64, bool) {
				if d.off {
					return 0, true
				}
				return d.target, d.target < current
			})
			store(name, res)
		})
	}
}

// finishLoadpoints records the loadpoints' writes: the settle window of each new reduction and what was lowered
func (g *Guard) finishLoadpoints(now time.Time, demands map[string]*lpDemand, done map[string]bool, results map[string]lpWrite, lowered map[*circuitState][]string) {
	for name, d := range demands {
		lp := g.loadpoints[name]
		if lp == nil {
			continue
		}

		res := results[name]
		switch {
		case !done[lpPrefix+name]:
			g.log.ERROR.Printf("guard: %s: no response within %v", lp.Title, g.deviceTimeout)
			continue
		case res.err != nil:
			g.log.ERROR.Printf("guard: %s: %v", lp.Title, res.err)
			continue
		case !res.ok:
			continue
		}

		// a new episode settles from what was offered before its first reduction
		st := g.lpStates[name]
		if st == nil || !now.Before(st.settleUntil) {
			st = &lpState{baseline: d.baseline, settleUntil: now.Add(g.settleWindow())}
			g.lpStates[name] = st
		}
		st.ceiling = res.iv.Current

		text := fmt.Sprintf("%s %.1fA", lp.Title, res.iv.Current)
		if res.iv.Off() {
			text = lp.Title + " off"
		}
		for _, c := range d.circuits {
			lowered[c] = append(lowered[c], text)
		}
	}
}
