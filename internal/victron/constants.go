// Package victron contains the Victron-specific constants, the local Dynamic
// ESS schedule slot model and the D-Bus access adapters used to write it.
//
// Every enum value in this file was taken from upstream venus-dynamicess
// (globals.py, constants.py) and verified against the settings a Venus OS
// v3.80 device registers. The executor writes only settings under
// com.victronenergy.settings; the stock Victron Dynamic ESS controller
// remains the sole executor of the schedule. Which process that is depends on
// the firmware: the Python venus-dynamicess on older releases, and
// hub4control on v3.80, where there is no com.victronenergy.dynamicess
// service at all.
package victron

// Mode holds the values of /Settings/DynamicEss/Mode.
//
// Upstream: venus-dynamicess/globals.py, class Mode.
//
//	OFF   = 0  Dynamic ESS disabled.
//	AUTO  = 1  VRM / cloud-driven Dynamic ESS. This executor never writes it.
//	BUY   = 2  VRM "buy" mode. Never written.
//	SELL  = 3  VRM "sell" mode. Never written.
//	LOCAL = 4  Local scheduler (Node-RED or, here, this executor).
type Mode int

const (
	ModeOff   Mode = 0
	ModeAuto  Mode = 1
	ModeBuy   Mode = 2
	ModeSell  Mode = 3
	ModeLocal Mode = 4
)

// String returns the upstream name of the mode.
func (m Mode) String() string {
	switch m {
	case ModeOff:
		return "off"
	case ModeAuto:
		return "vrm-auto"
	case ModeBuy:
		return "vrm-buy"
	case ModeSell:
		return "vrm-sell"
	case ModeLocal:
		return "local"
	default:
		return "unknown"
	}
}

// IsVRM reports whether the mode means "VRM owns the Dynamic ESS schedule".
// While a VRM mode is active the cloud rewrites the schedule slots every
// dispatch cycle, so writing our own slots would be pointless and confusing.
func (m Mode) IsVRM() bool {
	return m == ModeAuto || m == ModeBuy || m == ModeSell
}

// Strategy holds the values of /Settings/DynamicEss/Schedule/N/Strategy.
//
// Upstream: venus-dynamicess/globals.py, class Strategy. The comments describe
// the "missing energy / excess energy" coping behaviour of venus-dynamicess
// (dynamicess.py, _determine_reactive_strategy):
//
//	TARGETSOC   = 0  excess -> grid, missing -> grid (execute the plan as given)
//	SELFCONSUME = 1  excess -> battery, missing -> battery (ignore target SOC)
//	PROBATTERY  = 2  excess -> battery, missing -> grid
//	PROGRID     = 3  excess -> grid, missing -> battery
type Strategy int

const (
	StrategyTargetSoc   Strategy = 0
	StrategySelfConsume Strategy = 1
	StrategyProBattery  Strategy = 2
	StrategyProGrid     Strategy = 3
)

// String returns the upstream name of the strategy.
func (s Strategy) String() string {
	switch s {
	case StrategyTargetSoc:
		return "targetsoc"
	case StrategySelfConsume:
		return "selfconsume"
	case StrategyProBattery:
		return "probattery"
	case StrategyProGrid:
		return "progrid"
	default:
		return "unknown"
	}
}

// Restrictions is the bit field of /Settings/DynamicEss/Schedule/N/Restrictions.
//
// Upstream: venus-dynamicess/globals.py, class Restrictions (IntFlag).
//
//	NONE      = 0
//	BAT2GRID  = 1  battery must not be discharged into the grid
//	GRID2BAT  = 2  battery must not be charged from the grid
type Restrictions int

const (
	RestrictNone Restrictions = 0
	// RestrictBatToGrid forbids battery-to-grid export during the slot.
	RestrictBatToGrid Restrictions = 1
	// RestrictGridToBat forbids grid-to-battery charging during the slot.
	RestrictGridToBat Restrictions = 2

	// restrictionsMax is the sum of all defined flags and mirrors the upper
	// bound venus-dynamicess registers for the setting.
	restrictionsMax = int(RestrictBatToGrid | RestrictGridToBat)
)

// Has reports whether all bits of f are set.
func (r Restrictions) Has(f Restrictions) bool { return r&f == f }

// String renders the flags in a stable, log-friendly form.
func (r Restrictions) String() string {
	switch r {
	case RestrictNone:
		return "none"
	case RestrictBatToGrid:
		return "no-bat2grid"
	case RestrictGridToBat:
		return "no-grid2bat"
	case RestrictBatToGrid | RestrictGridToBat:
		return "no-bat2grid|no-grid2bat"
	default:
		return "unknown"
	}
}

// Flags is the bit field of /Settings/DynamicEss/Schedule/N/Flags.
//
// Upstream: venus-dynamicess/globals.py, class Flags (IntFlag).
//
//	NONE       = 0
//	FASTCHARGE = 1  charge at maximum rate, ignoring the smooth ramp
//	DISABLEPV  = 2  curtail PV during the slot
//
// This executor writes FlagNone unless a policy explicitly asks for more.
type Flags int

const (
	FlagNone       Flags = 0
	FlagFastCharge Flags = 1
	FlagDisablePV  Flags = 2

	flagsMax = int(FlagFastCharge | FlagDisablePV)
)

// MaxSlots is the number of schedule slots venus-dynamicess registers.
// Upstream: venus-dynamicess/constants.py, NUM_SCHEDULES = 48.
const MaxSlots = 48

// Settings service and value ranges as registered by venus-dynamicess.
const (
	// DefaultSettingsService is the D-Bus service that owns /Settings/*.
	DefaultSettingsService = "com.victronenergy.settings"
	// DefaultSystemService is the D-Bus service that publishes the measured
	// system state, including the battery state of charge.
	DefaultSystemService = "com.victronenergy.system"
	// DefaultActualSocPath is the measured battery SOC in percent.
	DefaultActualSocPath = "/Dc/Battery/Soc"

	// MinSystemEfficiencyPercent and MaxSystemEfficiencyPercent mirror the
	// range venus-dynamicess registers for /Settings/DynamicEss/SystemEfficiency
	// (default 85.0). The setting is a percentage, not a fraction.
	MinSystemEfficiencyPercent = 50.0
	MaxSystemEfficiencyPercent = 100.0

	// MaxBatteryCapacityKWh is the largest capacity the setting accepts.
	// Venus OS v3.80 registers /Settings/DynamicEss/BatteryCapacity with a
	// maximum of 1000 kWh, and localsettings rejects a value above the
	// registered maximum rather than clamping it.
	MaxBatteryCapacityKWh = 1000.0
)
