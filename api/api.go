package api

import (
	"net/url"
	"time"

	"golang.org/x/oauth2"
)

//go:generate go tool mockgen -package api -destination mock.go github.com/evcc-io/evcc/api Charger,ChargeState,CurrentLimiter,PowerLimiter,CurrentGetter,PhaseSwitcher,PhaseGetter,FeatureDescriber,Identifier,Meter,MeterEnergy,MeterReturnEnergy,PhaseCurrents,Vehicle,ConnectionTimer,ChargeRater,Battery,BatteryController,BatteryHandBacker,BatteryModeConfirmer,BatteryPowerController,BatteryPowerOverrider,BatterySocLimiter,Circuit,ConsumptionLimiter,Dimmer,HEMS,Tariff

// Meter provides total active power in W
type Meter interface {
	CurrentPower() (float64, error)
}

// MeterEnergy provides total energy in kWh
type MeterEnergy interface {
	TotalEnergy() (float64, error)
}

// MeterReturnEnergy provides total returned energy in kWh
type MeterReturnEnergy interface {
	ReturnEnergy() (float64, error)
}

// PhaseCurrents provides per-phase current A
type PhaseCurrents interface {
	Currents() (float64, float64, float64, error)
}

// PhaseVoltages provides per-phase voltage V
type PhaseVoltages interface {
	Voltages() (float64, float64, float64, error)
}

// PhasePowers provides signed per-phase power W
type PhasePowers interface {
	Powers() (float64, float64, float64, error)
}

// Battery provides battery Soc in %
type Battery interface {
	Soc() (float64, error)
}

// BatteryCapacity provides a capacity in kWh
type BatteryCapacity interface {
	Capacity() (float64, error)
}

// BatteryPowerLimiter provides max AC charge- and discharge power in W
type BatteryPowerLimiter interface {
	GetPowerLimits() (charge, discharge float64, err error)
}

// BatterySocLimiter provides min/max battery soc in %
type BatterySocLimiter interface {
	GetSocLimits() (min, max float64, err error)
}

// MaxACPowerGetter provides max AC power in W
type MaxACPowerGetter interface {
	MaxACPower() float64
}

// ChargeState provides current charging status
type ChargeState interface {
	Status() (ChargeStatus, error)
}

type StatusReasoner interface {
	StatusReason() (Reason, error)
}

// CurrentController provides settings charging maximum charging current
type CurrentController interface {
	MaxCurrent(current int64) error
}

// CurrentGetter provides getting charging maximum charging current for validation
type CurrentGetter interface {
	GetMaxCurrent() (float64, error)
}

// BatteryController optionally allows to control home battery (dis)charging behavior
type BatteryController interface {
	BatteryModes() []BatteryMode
	SetBatteryMode(BatteryMode) error
}

// BatteryPowerController optionally sets the home battery AC power in W.
// The sign follows the battery meter: positive discharges, negative charges, 0 holds the battery idle.
// The setpoint holds only while the control cycle confirms it: evcc sets it each cycle, the meter writes it on
// change only. Not confirmed for batterypowertimeout (default three control cycles) it expires: the meter sets
// BatteryNormal at once, retried until it succeeds, and the next setpoint returns ErrBatteryPowerExpired once. A
// hanging cycle never keeps the battery charging or discharging. The timeout never exceeds the device's own
// fallback (batterypowerfallback), the time after which the device ends a setpoint by itself, which is only the net
// below. Such a device is rewritten by its meter (batterypowerrefresh, shorter than the fallback) while the setpoint
// holds. Any battery mode ends the setpoint, SetBatteryMode(BatteryNormal) hands control back to the device: 0 W
// first, then normal. Without a mode register the device has no normal of its own, every mode is a 0 W setpoint.
type BatteryPowerController interface {
	SetBatteryPower(power float64) error
}

// BatteryModeConfirmer optionally holds a battery mode other than normal only while the control cycle confirms it.
// evcc confirms each cycle the mode stays unchanged. Not confirmed for the timeout of the battery power setpoint
// (default three control cycles) it expires: the meter sets BatteryNormal at once, retried until it succeeds, and the
// next confirmation returns ErrBatteryModeExpired once. A hanging cycle neither keeps a device watchdog rewriting a
// forced mode nor leaves a held mode behind.
type BatteryModeConfirmer interface {
	ConfirmBatteryMode() error
}

// BatteryHandBacker optionally hands a battery with a power setpoint back to the device once, before the first
// control cycle: after a crash and restart the device may still hold the last setpoint. 0 W first, then normal;
// without a mode register 0 W. A failure is returned and retried in the background until it succeeds or a new
// setpoint is set. Only the site calls it, a meter built for a test or the command line writes nothing.
type BatteryHandBacker interface {
	HandBack() error
}

// BatteryPowerOverrider optionally changes a held battery power setpoint without confirming it, for a fast guard
// beside the control cycle. It never extends the setpoint's timeout. Without a held setpoint it writes nothing and
// returns ErrBatteryPowerExpired: the device controls itself.
type BatteryPowerOverrider interface {
	OverrideBatteryPower(power float64) error
}

// Charger provides current charging status and enable/disable charging
type Charger interface {
	ChargeState
	Enabled() (bool, error)
	Enable(enable bool) error
	CurrentController
}

// ChargerEx provides milli-amp precision charger current control
type ChargerEx interface {
	MaxCurrentMillis(current float64) error
}

// PhaseSwitcher provides 1p3p switching
type PhaseSwitcher interface {
	Phases1p3p(phases int) error
}

type PhaseGetter interface {
	GetPhases() (int, error)
}

// Diagnosis is a helper interface that allows to dump diagnostic data to console
type Diagnosis interface {
	Diagnose()
}

// ChargeTimer provides current charge cycle duration
type ChargeTimer interface {
	ChargeDuration() (time.Duration, error)
}

// ConnectionTimer provides current connection duration
type ConnectionTimer interface {
	ConnectionDuration() (time.Duration, error)
}

// ChargeRater provides charged energy amount in kWh
type ChargeRater interface {
	ChargedEnergy() (float64, error)
}

// Identifier identifies a vehicle and is implemented by the charger.
// A charger may know more than one identity, e.g. an RFID tag and a vehicle id.
type Identifier interface {
	Identify() ([]string, error)
}

// Authorizer authorizes a charging session by supplying RFID credentials
type Authorizer interface {
	Authorize(key string) error
}

// PhaseDescriber returns the number of physically connected phases
// Used for vehicles and to limit switch sockets to 1p only
type PhaseDescriber interface {
	Phases() int
}

// Vehicle represents the EV and it's battery
type Vehicle interface {
	Battery
	IconDescriber
	FeatureDescriber
	PhaseDescriber
	TitleDescriber
	SetTitle(string)
	Capacity() float64 // kWh, static configuration
	Identifiers() []string
	OnIdentified() ActionConfig
}

// VehicleRange provides the vehicles remaining km range
type VehicleRange interface {
	Range() (int64, error)
}

// VehicleClimater provides climatisation data
type VehicleClimater interface {
	Climater() (bool, error)
}

// VehicleOdometer returns the vehicles milage
type VehicleOdometer interface {
	Odometer() (float64, error)
}

// VehiclePosition returns the vehicles position in latitude and longitude
type VehiclePosition interface {
	Position() (float64, float64, error)
}

// CurrentLimiter returns the current limits
type CurrentLimiter interface {
	GetMinMaxCurrent() (float64, float64, error)
}

// PowerLimiter returns the power limits in W
type PowerLimiter interface {
	GetMinMaxPower() (float64, float64, error)
}

// SocLimiter returns the soc limit
type SocLimiter interface {
	GetLimitSoc() (int64, error)
}

// Dimmer provides EnWG §14a dimming
type Dimmer interface {
	Dimmed() (bool, error)
	Dim(bool) error
}

// Curtailer provides EEG §9 curtailment
type Curtailer interface {
	CurtailedPercent() (int, error) // feed-in limit as percent of nominal (0..100, 100 = uncurtailed)
	SetCurtailPercent(int) error    // limit feed-in to the given percent of nominal (0..100, 100 = uncurtailed)
}

// ChargeController allows to start/stop the charging session on the vehicle side
type ChargeController interface {
	ChargeEnable(bool) error
}

// Resurrector provides wakeup calls to the vehicle with an API call or a CP interrupt from the charger
type Resurrector interface {
	WakeUp() error
}

// Tariff is a tariff capable of retrieving tariff rates
type Tariff interface {
	Rates() (Rates, error)
	Type() TariffType
}

// AuthProvider is the ability to provide OAuth authentication through the ui
type AuthProvider interface {
	Login(state string) (string, *oauth2.DeviceAuthResponse, error)
	Logout() error
	HandleCallback(params url.Values) error
	Authenticated() bool
	DisplayName() string
}

// AuthChallenge is user input a login needs that no browser redirect can
// deliver, e.g. a captcha or a code copied from the vendor's login page.
type AuthChallenge struct {
	Kind  string `json:"kind"`            // AuthChallengeCaptcha or AuthChallengeCode
	Image string `json:"image,omitempty"` // data URI shown to the user
	Link  string `json:"link,omitempty"`  // url the user opens to obtain the answer
}

const (
	AuthChallengeCaptcha = "captcha"
	AuthChallengeCode    = "code"
)

// AuthChallenger is implemented by AuthProviders whose login runs server-side
// with stored credentials instead of a redirect or device flow.
type AuthChallenger interface {
	// StartChallenge begins the login. Returns the first challenge, or nil when no user input is needed.
	StartChallenge() (*AuthChallenge, error)
	// SubmitChallenge answers the current challenge. Returns the next challenge, or nil when authenticated.
	SubmitChallenge(answer string) (*AuthChallenge, error)
}

// IconDescriber optionally provides an icon
type IconDescriber interface {
	Icon() string
}

// FeatureDescriber optionally provides a list of supported non-api features
type FeatureDescriber interface {
	Features() []Feature
}

// TitleDescriber optionally provides an title
type TitleDescriber interface {
	GetTitle() string
}

// CircuitMeasurements is the measurements a circuit or load must deliver
type CircuitMeasurements interface {
	GetChargePower() float64
	GetMaxPhaseCurrent() float64
}

// CircuitLoad represents a loadpoint attached to a circuit
type CircuitLoad interface {
	CircuitMeasurements
	GetCircuit() Circuit
}

// Circuit defines the load control domain
type Circuit interface {
	CircuitMeasurements
	GetTitle() string
	SetTitle(string)
	GetParent() Circuit
	RegisterChild(child Circuit)
	SetHEMS(HEMS)
	HasMeter() bool
	GetMaxPower() float64
	EffectiveMaxPower() float64
	GetMaxCurrent() float64
	SetMaxPower(float64)
	SetMaxCurrent(float64)
	Update([]CircuitLoad) error
	ValidateCurrent(old, new float64) float64
	ValidatePower(old, new float64) float64
	// ValidateSignedPower validates a signed request of a participant that consumes (positive) or feeds (negative)
	// against the import and export headroom of the circuit and its parents
	ValidateSignedPower(old, new float64) float64
	// ValidateSignedCurrent validates a signed phase current request against the circuit and its parents
	ValidateSignedCurrent(old, new float64) float64
	// Blind reports a circuit whose meter has timed out
	Blind() bool
	// Reserve records power and current granted in this cycle that the measurement does not show yet. Validate
	// offers only the rest, Update clears the reservations. Parents reserve as well.
	// Contract: reserve only what is applied and will be measured in the next cycle. Participants regulated before
	// loadpoints in the same cycle reserve (batteries); loadpoints do not, only one is regulated per cycle and
	// Validate is also used for checks.
	Reserve(power, current float64)
	// SetImportLimiter attaches the grid import limit (target, lowers planning and load management) and its slot
	// budget (load management only). Valid on the root circuit only, as the peak limiter of evcc-io/evcc#35251.
	SetImportLimiter(target, budget ConsumptionLimiter)
	// ImportLimit returns the load management limit: max power, lowered by HEMS, the grid import limit and its slot
	// budget, 0 = none. All Validate* use it.
	ImportLimit() float64
	// SetBatteryDischarge records the measured discharge (W, A, positive) of the controllable batteries in this
	// circuit, in any mode. It relieves the import limit, never the fuse: a battery can stop any moment, loadpoints are
	// never offered headroom over max power or max current that only its discharge makes. Parents record it as
	// well, Update clears it.
	SetBatteryDischarge(power, current float64)
}

// ConsumptionLimiter limits the consumption of the root circuit, as in evcc-io/evcc#35251
type ConsumptionLimiter interface {
	// MaxConsumptionPower returns the active limit in W, nil = no statement, 0 = no limit
	MaxConsumptionPower() *float64
}

// HEMS exposes the runtime state of the home energy management system.
type HEMS interface {
	SetUpdated(func())
	CurtailedPercent() *int        // allowed feed-in percent of nominal production power (0..100), nil = no statement
	MaxProductionPower() *float64  // nil = limiting undefined, else active limit
	MaxConsumptionPower() *float64 // nil = limiting undefined, else active limit (0 = none)
}

// Redactor is an interface to redact sensitive data
type Redactor interface {
	Redacted() any
}

// Messenger implements message sending
type Messenger interface {
	Send(title, msg string)
}
