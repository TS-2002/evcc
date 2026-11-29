package circuit

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/plugin"
	"github.com/evcc-io/evcc/util"
	"github.com/evcc-io/evcc/util/config"
	"github.com/evcc-io/evcc/util/modbus"
)

var _ api.Circuit = (*Circuit)(nil)

// the circuit instances to control the load
type Circuit struct {
	mu  sync.RWMutex
	log *util.Logger

	title    string
	parent   api.Circuit   // parent circuit
	children []api.Circuit // child circuits
	meter    api.Meter     // meter to determine current power
	timeout  time.Duration

	maxCurrent     float64                 // max allowed current
	maxPower       float64                 // max allowed power
	maxExportPower float64                 // max allowed export power, 0 = none
	getMaxCurrent  func() (float64, error) // dynamic max allowed current
	getMaxPower    func() (float64, error) // dynamic max allowed power

	current       float64
	exportCurrent float64 // largest phase current fed into the grid, positive
	signedCurrent bool    // phase currents carry their direction this cycle
	power         float64

	reservedCurrent float64 // granted in this cycle, not measured yet
	reservedPower   float64

	dischargePower   float64 // measured discharge of the controllable batteries in this cycle, relieves no fuse
	dischargeCurrent float64

	hems         api.HEMS               // only set on the root circuit, supplies the HEMS consumption cap
	importTarget api.ConsumptionLimiter // only set on the root circuit, the grid import limit
	importBudget api.ConsumptionLimiter // only set on the root circuit, the slot budget of the grid import limit

	currentUpdated time.Time
	powerUpdated   time.Time

	guard          *GuardConfig // fast guard, nil = off
	lastMaxPower   *float64     // dynamic limits as the cycle read them last, for the guard
	lastMaxCurrent *float64
}

func init() {
	registry.AddCtx(api.Custom, NewConfigurableFromConfig)
}

// NewConfigurableFromConfig creates a new circuit from config
func NewConfigurableFromConfig(ctx context.Context, other map[string]any) (api.Circuit, error) {
	cc := struct {
		Title          string         // title
		ParentRef      string         `mapstructure:"parent"` // parent circuit reference
		MeterRef       string         `mapstructure:"meter"`  // meter reference
		MaxCurrent     float64        // the max allowed current
		MaxPower       float64        // the max allowed power
		MaxExportPower float64        // the max allowed export power
		GetMaxCurrent  *plugin.Config // dynamic max allowed current
		GetMaxPower    *plugin.Config // dynamic max allowed power
		Timeout        time.Duration  // timeout between meter updates
		Guard          any            // fast guard: unset or true = on with defaults, false = off, or its settings
	}{
		Timeout: time.Minute,
	}

	// drop circuit type- all circuits are custom
	delete(other, "type")

	if err := util.DecodeOther(other, &cc); err != nil {
		return nil, err
	}

	var meter api.Meter
	if cc.MeterRef != "" {
		dev, err := config.Meters().ByName(cc.MeterRef)
		if err != nil {
			return nil, err
		}
		// disabled meter has no instance, circuit falls back to loadpoint sum
		meter = dev.Instance()
	}

	log := util.ContextLoggerWithDefault(ctx, util.NewLogger("circuit"))
	circuit, err := New(log, cc.Title, cc.MaxCurrent, cc.MaxPower, meter, cc.Timeout)
	if err != nil {
		return nil, err
	}

	circuit.SetMaxExportPower(cc.MaxExportPower)

	if circuit.guard, err = guardConfig(cc.Guard, meter != nil); err != nil {
		return nil, fmt.Errorf("guard: %w", err)
	}
	if cc.Guard != nil && cc.Guard != false && meter == nil {
		circuit.log.WARN.Printf("guard of circuit %s requires a meter, disabled", cc.Title)
	}

	circuit.getMaxPower, err = cc.GetMaxPower.FloatGetter(ctx)
	if err != nil {
		return nil, err
	}

	circuit.getMaxCurrent, err = cc.GetMaxCurrent.FloatGetter(ctx)
	if err != nil {
		return nil, err
	}

	if cc.ParentRef != "" {
		dev, err := config.Circuits().ByName(cc.ParentRef)
		if err != nil {
			return nil, err
		}
		parent := dev.Instance()
		if parent == nil {
			return nil, fmt.Errorf("missing parent circuit instance: %s", cc.ParentRef)
		}
		circuit.setParent(parent)
	}

	return circuit, err
}

// New creates a circuit
func New(log *util.Logger, title string, maxCurrent, maxPower float64, meter api.Meter, timeout time.Duration) (*Circuit, error) {
	c := &Circuit{
		log:        log,
		title:      title,
		maxCurrent: maxCurrent,
		maxPower:   maxPower,
		meter:      meter,
		timeout:    timeout,
	}

	if maxPower == 0 {
		c.log.DEBUG.Printf("validation of max power disabled")
	}

	if maxCurrent == 0 {
		c.log.DEBUG.Printf("validation of max phase current disabled")
	} else if meter != nil && !api.HasCap[api.PhaseCurrents](meter) {
		return nil, errors.New("meter does not support phase currents")
	}

	return c, nil
}

func (c *Circuit) GetTitle() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.title
}

func (c *Circuit) SetTitle(title string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.title = title
}

// GetParent returns the parent circuit
func (c *Circuit) GetParent() api.Circuit {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.parent
}

// setParent set parent circuit
func (c *Circuit) setParent(parent api.Circuit) error {
	// prevent cyclical dependency
	for p := parent.GetParent(); p != nil; p = p.GetParent() {
		if c == p {
			return fmt.Errorf("cycle detected: %s and %s cannot be mutual parents", c.GetTitle(), parent.GetTitle())
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.parent != nil {
		return errors.New("circuit already has a parent")
	}
	c.parent = parent
	if parent != nil {
		parent.RegisterChild(c)
	}
	return nil
}

// SetHEMS attaches the HEMS instance to the circuit. Valid on root circuit only.
func (c *Circuit) SetHEMS(hems api.HEMS) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hems = hems
}

// SetImportLimiter attaches the grid import limit and its slot budget. Valid on root circuit only.
func (c *Circuit) SetImportLimiter(target, budget api.ConsumptionLimiter) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.importTarget, c.importBudget = target, budget
}

// HasMeter returns the max power setting
func (c *Circuit) HasMeter() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.meter != nil
}

// GetMaxPower returns the configured max power setting.
func (c *Circuit) GetMaxPower() float64 {
	if c.getMaxPower != nil {
		res, err := c.getMaxPower()
		if err == nil {
			return res
		}
		c.log.WARN.Printf("get max power: %v", err)
	}

	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.maxPower
}

// consumptionLimit returns the active limit of a limiter, false without statement or limit
func consumptionLimit(l api.ConsumptionLimiter) (float64, bool) {
	if l == nil {
		return 0, false
	}
	if v := l.MaxConsumptionPower(); v != nil && *v > 0 {
		return *v, true
	}
	return 0, false
}

// lowerLimit lowers a power limit (0 = none) by an active limiter
func lowerLimit(limit float64, l api.ConsumptionLimiter) float64 {
	v, ok := consumptionLimit(l)
	if !ok {
		return limit
	}
	// unconfigured limit means unlimited, so the limiter applies alone
	if limit <= 0 {
		return v
	}
	return min(limit, v)
}

func (c *Circuit) limiters() (hems, target, budget api.ConsumptionLimiter) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.hems != nil {
		hems = c.hems
	}
	return hems, c.importTarget, c.importBudget
}

// EffectiveMaxPower returns the configured max power clamped by the HEMS consumption limit and the grid import
// limit, used for planning. Only the root circuit applies them; non-root callers walk up the parent chain via
// ValidatePower.
func (c *Circuit) EffectiveMaxPower() float64 {
	hems, target, _ := c.limiters()
	return lowerLimit(lowerLimit(c.GetMaxPower(), hems), target)
}

// ImportLimit returns the load management limit: the effective max power, lowered further by the slot budget of
// the grid import limit. The budget acts on load management only, so planning does not jump within the slot.
func (c *Circuit) ImportLimit() float64 {
	_, _, budget := c.limiters()
	return lowerLimit(c.EffectiveMaxPower(), budget)
}

// SetMaxPower sets the max power
func (c *Circuit) SetMaxPower(power float64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.maxPower = power
}

// GetMaxExportPower returns the max export power setting, 0 = none
func (c *Circuit) GetMaxExportPower() float64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.maxExportPower
}

// SetMaxExportPower sets the max export power, 0 = none
func (c *Circuit) SetMaxExportPower(power float64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.maxExportPower = power
}

// GetMaxCurrent returns the max current setting
func (c *Circuit) GetMaxCurrent() float64 {
	if c.getMaxCurrent != nil {
		res, err := c.getMaxCurrent()
		if err == nil {
			return res
		}
		c.log.WARN.Printf("get max current: %v", err)
	}

	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.maxCurrent
}

// SetMaxCurrent sets the max current
func (c *Circuit) SetMaxCurrent(current float64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.maxCurrent = current
}

// RegisterChild registers child circuit
func (c *Circuit) RegisterChild(child api.Circuit) {
	c.children = append(c.children, child)
}

func (c *Circuit) updateLoadpoints(loadpoints []api.CircuitLoad) {
	c.power = 0
	c.current = 0

	for _, lp := range loadpoints {
		if lp.GetCircuit() != c {
			continue
		}

		c.power += lp.GetChargePower()
		c.current += lp.GetMaxPhaseCurrent()
	}
}

func (c *Circuit) overloadOnError(t time.Time, val *float64) {
	if c.timeout > 0 && time.Since(t) > c.timeout {
		*val = math.MaxFloat64
	}
}

func (c *Circuit) updateMeters() error {
	if f, err := backoff.RetryWithData(c.meter.CurrentPower, modbus.Backoff()); err == nil {
		c.power = f
		c.powerUpdated = time.Now()
	} else {
		c.overloadOnError(c.powerUpdated, &c.power)
		return fmt.Errorf("circuit power: %w", err)
	}

	if phaseMeter, ok := api.Cap[api.PhaseCurrents](c.meter); ok {
		var i1, i2, i3 float64
		if err := backoff.Retry(func() error {
			var err error
			i1, i2, i3, err = phaseMeter.Currents()
			return err
		}, modbus.Backoff()); err != nil {
			c.overloadOnError(c.currentUpdated, &c.current)
			return fmt.Errorf("circuit currents: %w", err)
		}

		var p1, p2, p3 float64
		var powersErr error
		signed := false
		if phaseMeter, ok := api.Cap[api.PhasePowers](c.meter); ok {
			// phases needed for signed currents, unsigned currents overestimate load which is safe
			if p1, p2, p3, powersErr = phaseMeter.Powers(); powersErr != nil {
				p1, p2, p3 = 0, 0, 0
				powersErr = fmt.Errorf("circuit powers: %w", powersErr)
			} else {
				signed = true
			}
		}
		c.signedCurrent = signed

		s1, s2, s3 := util.SignFromPower(i1, p1), util.SignFromPower(i2, p2), util.SignFromPower(i3, p3)
		c.current = max(s1, s2, s3)
		// a fuse knows no direction: track the phase that feeds most
		c.exportCurrent = max(0, -min(s1, s2, s3))
		c.currentUpdated = time.Now()

		return powersErr
	}

	return nil
}

func (c *Circuit) Update(loadpoints []api.CircuitLoad) (err error) {
	maxPower := c.GetMaxPower()
	maxCurrent := c.GetMaxCurrent()

	// a new cycle measures what was reserved in the last one, the battery discharge is recorded anew
	c.mu.Lock()
	c.reservedPower, c.reservedCurrent = 0, 0
	c.dischargePower, c.dischargeCurrent = 0, 0
	c.lastMaxPower, c.lastMaxCurrent = new(maxPower), new(maxCurrent)
	c.mu.Unlock()

	defer func() {
		if maxPower != 0 && c.power > maxPower {
			c.log.WARN.Printf("over power detected: %.0fW > %.0fW", c.power, maxPower)
		} else {
			c.log.DEBUG.Printf("power: %.0fW", c.power)
		}

		if maxCurrent != 0 && c.current > maxCurrent {
			c.log.WARN.Printf("over current detected: %.3gA > %.3gA", c.current, maxCurrent)
		} else {
			c.log.DEBUG.Printf("current: %.3gA", c.current)
		}
	}()

	// update children depth-first, a failing child must not leave this circuit stale
	var errs []error
	for _, ch := range c.children {
		if err := ch.Update(loadpoints); err != nil {
			errs = append(errs, err)
		}
	}

	// meter available
	if c.meter != nil {
		return errors.Join(append(errs, c.updateMeters())...)
	}

	// no meter available
	c.updateLoadpoints(loadpoints)
	for _, ch := range c.children {
		c.power += ch.GetChargePower()
		c.current += ch.GetMaxPhaseCurrent()
	}

	return errors.Join(errs...)
}

// GetChargePower returns the actual power
func (c *Circuit) GetChargePower() float64 {
	return c.power
}

// GetMaxPhaseCurrent returns the actual current
func (c *Circuit) GetMaxPhaseCurrent() float64 {
	return c.current
}

// Reserve records power and current granted in this cycle that the measurement does not show yet
func (c *Circuit) Reserve(power, current float64) {
	c.mu.Lock()
	c.reservedPower += max(0, power)
	c.reservedCurrent += max(0, current)
	c.mu.Unlock()

	if c.parent != nil {
		c.parent.Reserve(power, current)
	}
}

func (c *Circuit) reserved() (power, current float64) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.reservedPower, c.reservedCurrent
}

// SetBatteryDischarge records the measured discharge of the controllable batteries in this circuit
func (c *Circuit) SetBatteryDischarge(power, current float64) {
	c.mu.Lock()
	c.dischargePower += max(0, power)
	c.dischargeCurrent += max(0, current)
	c.mu.Unlock()

	if c.parent != nil {
		c.parent.SetBatteryDischarge(power, current)
	}
}

func (c *Circuit) discharge() (power, current float64) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.dischargePower, c.dischargeCurrent
}

// ValidatePower validates power request. The import limit counts the measured power, the fuse (max power) counts it
// without the batteries' discharge: a battery can stop any moment, its discharge never makes headroom over the fuse.
func (c *Circuit) ValidatePower(old, new float64) float64 {
	limit, maxPower := c.ImportLimit(), c.GetMaxPower()
	discharge, _ := c.discharge()

	if limit != 0 || maxPower != 0 && discharge > 0 {
		reservedPower, _ := c.reserved()
		delta := max(0, new-old)

		potential := math.MaxFloat64
		if limit != 0 {
			potential = limit - c.power - reservedPower
		}
		if maxPower != 0 && discharge > 0 {
			potential = min(potential, maxPower-(c.power+discharge)-reservedPower)
		}

		if delta > potential {
			capped := min(new, max(0, old+potential))
			c.log.DEBUG.Printf("validate power: %.0fW (discharge %.0fW) + (%.0fW -> %.0fW) > %.0fW/%.0fW capped at %.0fW", c.power, discharge, old, new, limit, maxPower, capped)
			new = capped
		} else {
			c.log.TRACE.Printf("validate power: %.0fW (discharge %.0fW) + (%.0fW -> %.0fW) <= %.0fW/%.0fW ok", c.power, discharge, old, new, limit, maxPower)
		}
	}

	if c.parent == nil {
		return new
	}

	return c.parent.ValidatePower(old, new)
}

// Blind reports a circuit whose meter has timed out: its power or current is treated as overload
func (c *Circuit) Blind() bool {
	return c.power >= math.MaxFloat64/2 || c.current >= math.MaxFloat64/2
}

// ValidateSignedPower validates the signed power request of a participant that consumes (positive) or feeds
// (negative), like a battery. Consumption is capped to the import headroom and lowered below zero when the circuit
// is over its limit, feeding is capped to the export headroom; the import limit wins if both conflict. A meterless
// circuit sums loadpoints only: it cannot measure the participant's feeding, so it neither asks for feeding nor
// caps it. A blind circuit allows no increase.
func (c *Circuit) ValidateSignedPower(old, new float64) float64 {
	if c.Blind() {
		new = min(old, new)
	} else {
		metered := c.HasMeter()

		if maxExport := c.GetMaxExportPower(); maxExport > 0 && metered {
			// export after the change: -(power + new - old)
			if limit := old - maxExport - c.power; new < limit {
				c.log.DEBUG.Printf("validate signed power: %.0fW + (%.0fW -> %.0fW) exports over %.0fW, capped at %.0fW", c.power, old, new, maxExport, limit)
				new = limit
			}
		}

		if maxPower := c.ImportLimit(); maxPower != 0 {
			reservedPower, _ := c.reserved()
			limit := old + maxPower - c.power - reservedPower
			if !metered {
				limit = max(0, limit)
			}

			if new > limit {
				c.log.DEBUG.Printf("validate signed power: %.0fW + (%.0fW -> %.0fW) > %.0fW capped at %.0fW", c.power, old, new, maxPower, limit)
				new = limit
			}
		}
	}

	if c.parent == nil {
		return new
	}

	return c.parent.ValidateSignedPower(old, new)
}

// ValidateSignedCurrent validates the signed phase current request of a participant that consumes (positive) or
// feeds (negative). A fuse knows no direction: consumption is capped to the current headroom and lowered below zero
// when the circuit is over its limit, feeding is capped to the headroom of the phase that feeds most; the import
// side wins if both conflict. A meterless circuit, or a meter without phase powers to sign its currents, measures
// no feeding: it neither asks for nor caps it, export is protected by the power limits only. A blind circuit
// allows no increase.
func (c *Circuit) ValidateSignedCurrent(old, new float64) float64 {
	if c.Blind() {
		new = min(old, new)
	} else if maxCurrent := c.GetMaxCurrent(); maxCurrent != 0 {
		// unsigned phase currents read feeding as consumption: lowering charging is safe, asking for discharging
		// would amplify an export, and the export side cannot be checked
		metered := c.HasMeter() && c.signedCurrent

		if metered {
			// export current after the change: exportCurrent + old - new
			if limit := old - maxCurrent + c.exportCurrent; new < limit {
				c.log.DEBUG.Printf("validate signed current: %.3gA export + (%.3gA -> %.3gA) > %.3gA capped at %.3gA", c.exportCurrent, old, new, maxCurrent, limit)
				new = limit
			}
		}

		_, reservedCurrent := c.reserved()
		limit := old + maxCurrent - c.current - reservedCurrent
		if !metered {
			limit = max(0, limit)
		}

		if new > limit {
			c.log.DEBUG.Printf("validate signed current: %.3gA + (%.3gA -> %.3gA) > %.3gA capped at %.3gA", c.current, old, new, maxCurrent, limit)
			new = limit
		}
	}

	if c.parent == nil {
		return new
	}

	return c.parent.ValidateSignedCurrent(old, new)
}

// ValidateCurrent validates current request. A fuse is a current: the batteries' discharge never makes headroom.
func (c *Circuit) ValidateCurrent(old, new float64) float64 {
	if maxCurrent := c.GetMaxCurrent(); maxCurrent != 0 {
		_, reservedCurrent := c.reserved()
		_, discharge := c.discharge()
		delta := max(0, new-old)
		potential := maxCurrent - (c.current + discharge) - reservedCurrent

		if delta > potential {
			capped := min(new, max(0, old+potential))
			c.log.DEBUG.Printf("validate current: %.3gA (discharge %.3gA) + (%.3gA -> %.3gA) > %.3gA capped at %.3gA", c.current, discharge, old, new, maxCurrent, capped)
			new = capped
		} else {
			c.log.TRACE.Printf("validate current: %.3gA + (%.3gA -> %.3gA) <= %.3gA ok", c.current, old, new, maxCurrent)
		}
	}

	if c.parent == nil {
		return new
	}

	return c.parent.ValidateCurrent(old, new)
}
