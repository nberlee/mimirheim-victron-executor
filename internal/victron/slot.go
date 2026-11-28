package victron

import (
	"fmt"
	"math"
	"time"
)

// Slot is one local Dynamic ESS schedule window, i.e. the contents of
// /Settings/DynamicEss/Schedule/<index>/*.
type Slot struct {
	// Start is the beginning of the window. It is written as a Unix
	// timestamp; venus-dynamicess turns it back into a wall clock time.
	Start time.Time
	// Duration is the window length. Zero means "slot unused".
	Duration time.Duration
	// TargetSoc is the state of charge, in percent, that the battery should
	// have reached at the end of the window.
	TargetSoc float64
	// AllowGridFeedIn permits feeding excess energy into the grid.
	AllowGridFeedIn bool
	// Restrictions forbids grid-to-battery and/or battery-to-grid flows.
	Restrictions Restrictions
	// Strategy selects the venus-dynamicess coping behaviour.
	Strategy Strategy
	// Flags carries optional per-window flags. Normally FlagNone.
	Flags Flags
}

// End returns the exclusive end of the window.
func (s Slot) End() time.Time { return s.Start.Add(s.Duration) }

// Used reports whether the slot describes a real window.
func (s Slot) Used() bool { return s.Duration > 0 && !s.Start.IsZero() }

// Setting is a single path/value pair to write.
type Setting struct {
	Path  string
	Value Value
}

// Field names of a schedule slot, as registered by venus-dynamicess.
const (
	FieldStart           = "Start"
	FieldDuration        = "Duration"
	FieldTargetSoc       = "TargetSoc"
	FieldSoc             = "Soc"
	FieldAllowGridFeedIn = "AllowGridFeedIn"
	FieldRestrictions    = "Restrictions"
	FieldStrategy        = "Strategy"
	FieldFlags           = "Flags"
	// FieldToEVBattery holds the per-window EV charging instruction as a JSON
	// string. In local mode this executor owns the slots, so it writes an
	// empty object into every slot it touches: reusing a slot that VRM once
	// populated would otherwise replay an old EV instruction at the new
	// window time.
	//
	// Not every firmware registers it. Venus OS v3.80 does not, and a write
	// to a path that does not exist fails the whole apply, so it is only
	// written when it is actually there.
	FieldToEVBattery = "ToEVBattery"
	// EmptyToEVBattery is the value venus-dynamicess registers as the
	// default for FieldToEVBattery.
	EmptyToEVBattery = "{}"
)

// Setting paths under com.victronenergy.settings.
const (
	PathMode             = "/Settings/DynamicEss/Mode"
	PathBatteryCapacity  = "/Settings/DynamicEss/BatteryCapacity"
	PathSystemEfficiency = "/Settings/DynamicEss/SystemEfficiency"
	// PathBatteryChargeLimit and PathBatteryDischargeLimit cap the AC-side
	// charge and discharge rate venus-dynamicess computes for a window, in
	// kW.
	//
	// They matter more than they look. venus-dynamicess applies them as
	//
	//	chargerate = chargerate if limit is None else min(chargerate, limit * 1000 * efficiency)
	//
	// (dynamicess.py, _update_chargerate) while localsettings registers the
	// default as -1.0, not None. On a system where nothing ever set them, the
	// min() therefore caps the rate at a negative number, and the caller
	// takes its absolute value: scheduled charging silently runs at about
	// 1 kW. Writing the real limits avoids that.
	PathBatteryChargeLimit    = "/Settings/DynamicEss/BatteryChargeLimit"
	PathBatteryDischargeLimit = "/Settings/DynamicEss/BatteryDischargeLimit"
	// PathGridImportLimit and PathGridExportLimit cap the grid power
	// venus-dynamicess requests for a window, in kW.
	//
	// They must be set. localsettings registers -1, which venus-dynamicess
	// reads as None, and on a Multi RS (MultiRsDevice.charge, discharge and
	// idle, dynamicess.py v3.85) the setpoint is then clamped with
	// grid_export_limit * -1000.0 without a None check. The TypeError aborts
	// every control loop that has to clamp, and the controller falls back to
	// plain self-consumption (ReactiveStrategy 93,
	// SELFCONSUME_UNEXPECTED_EXCEPTION) instead of executing the window.
	PathGridImportLimit = "/Settings/DynamicEss/GridImportLimit"
	PathGridExportLimit = "/Settings/DynamicEss/GridExportLimit"
)

// MaxBatteryPowerLimitKW mirrors the upper bound venus-dynamicess registers
// for the two battery power limits and the two grid power limits.
const MaxBatteryPowerLimitKW = 9999.9

// PathActiveSocLimit is the minimum state of charge the ESS/BatteryLife
// delegate currently enforces. It lives on the system service, not in the
// settings, and venus-dynamicess reads it as its own floor
// (vebus_device.py, property minsoc). This executor only reads it, to warn
// when a plan would aim below it.
const PathActiveSocLimit = "/Control/ActiveSocLimit"

// PathEssGridSetpoint is the ESS grid setpoint of a VE.Bus system, in W on
// the settings service. A SELFCONSUME window on VE.Bus clears the Dynamic ESS
// setpoint override and leaves the grid at this value (dynamicess.py,
// VebusDevice.self_consume), so it is what zero exchange actually holds there.
const PathEssGridSetpoint = "/Settings/CGwacs/AcPowerSetPoint"

// PathDynamicEssMinimumSoc is where venus-dynamicess publishes the ESS minimum
// state of charge of the device it selected (dynamicess.py, _set_device and
// the /DynamicEss/MinimumSoc output). It is only set while Dynamic ESS is
// active.
const PathDynamicEssMinimumSoc = "/DynamicEss/MinimumSoc"

// PathEssMinimumSocLimit is the ESS minimum state of charge of a Multi RS,
// which venus-dynamicess reads from the acsystem service
// (dynamicess.py, MultiRsDevice.minsoc).
const PathEssMinimumSocLimit = "/Settings/Ess/MinimumSocLimit"

// AcSystemServicePrefix names the services venus-dynamicess drives on a
// Multi RS system.
const AcSystemServicePrefix = "com.victronenergy.acsystem."

// SlotPath returns the settings path of one field of one schedule slot.
func SlotPath(index int, field string) string {
	return fmt.Sprintf("/Settings/DynamicEss/Schedule/%d/%s", index, field)
}

// Settings renders the slot as the ordered list of settings to write, without
// Start and Duration. Those two are written separately so that a slot can be
// deactivated (Duration=0) before its payload changes and reactivated
// afterwards; venus-dynamicess polls the settings every few seconds and would
// otherwise be able to observe a half-updated window.
func (s Slot) Settings(index int) []Setting {
	return []Setting{
		{SlotPath(index, FieldTargetSoc), Float(roundSoc(s.TargetSoc))},
		// Legacy /Soc is still read by venus-dynamicess when /TargetSoc is 0,
		// and it is registered as an integer. Keep both consistent.
		{SlotPath(index, FieldSoc), Int(int64(math.Round(s.TargetSoc)))},
		{SlotPath(index, FieldAllowGridFeedIn), Bool(s.AllowGridFeedIn)},
		{SlotPath(index, FieldRestrictions), Int(int64(s.Restrictions))},
		{SlotPath(index, FieldStrategy), Int(int64(s.Strategy))},
		{SlotPath(index, FieldFlags), Int(int64(s.Flags))},
	}
}

// OptionalSettings renders the settings that only exist on some firmware
// versions. They are written only when the settings service already knows
// the path.
func (s Slot) OptionalSettings(index int) []Setting {
	return []Setting{
		{SlotPath(index, FieldToEVBattery), String(EmptyToEVBattery)},
	}
}

// StartSetting returns the Start path/value pair.
func (s Slot) StartSetting(index int) Setting {
	return Setting{SlotPath(index, FieldStart), Int(s.Start.Unix())}
}

// DurationSetting returns the Duration path/value pair.
func (s Slot) DurationSetting(index int) Setting {
	return Setting{SlotPath(index, FieldDuration), Int(int64(s.Duration / time.Second))}
}

// ClearedSlotSettings returns the settings that mark slot index as unused.
// ToEVBattery is not touched on purpose.
func ClearedSlotSettings(index int) []Setting {
	return []Setting{
		{SlotPath(index, FieldStart), Int(0)},
		{SlotPath(index, FieldDuration), Int(0)},
		{SlotPath(index, FieldTargetSoc), Float(0)},
		{SlotPath(index, FieldSoc), Int(0)},
		{SlotPath(index, FieldAllowGridFeedIn), Int(0)},
		{SlotPath(index, FieldRestrictions), Int(0)},
		{SlotPath(index, FieldStrategy), Int(0)},
		{SlotPath(index, FieldFlags), Int(0)},
	}
}

// roundSoc rounds a target SOC to two decimals. venus-dynamicess advertises
// DECIMAL_TARGET_SOC_VALUES, so fractional target SOC values are honoured,
// but there is no point in writing full float noise to flash.
func roundSoc(v float64) float64 {
	return math.Round(v*100) / 100
}

// ValidateSlot checks a slot against the ranges venus-dynamicess registers for
// the settings. A slot that fails this check would be rejected or clamped by
// localsettings, so it must never be written.
func ValidateSlot(s Slot) error {
	if !s.Used() {
		return fmt.Errorf("slot is unused (start=%v duration=%v)", s.Start, s.Duration)
	}
	if s.Start.Unix() <= 0 || s.Start.Unix() > math.MaxInt32 {
		return fmt.Errorf("start %d out of range for an int32 unix timestamp", s.Start.Unix())
	}
	secs := int64(s.Duration / time.Second)
	if secs <= 0 || secs > math.MaxInt32 {
		return fmt.Errorf("duration %ds out of range", secs)
	}
	// venus-dynamicess falls back to the legacy /Soc value when /TargetSoc is
	// 0, and refuses any target at or below 0.1% outright
	// (SELFCONSUME_INVALID_TARGETSOC). Nothing in that range may be written.
	if math.IsNaN(s.TargetSoc) || math.IsInf(s.TargetSoc, 0) {
		return fmt.Errorf("target soc is not a finite number")
	}
	if s.TargetSoc <= 0.1 || s.TargetSoc > 100 {
		return fmt.Errorf("target soc %.2f%% out of range (0.1 < soc <= 100)", s.TargetSoc)
	}
	if int(s.Restrictions) < 0 || int(s.Restrictions) > restrictionsMax {
		return fmt.Errorf("restrictions %d out of range", int(s.Restrictions))
	}
	if s.Strategy < StrategyTargetSoc || s.Strategy > StrategyProGrid {
		return fmt.Errorf("strategy %d out of range", int(s.Strategy))
	}
	if int(s.Flags) < 0 || int(s.Flags) > flagsMax {
		return fmt.Errorf("flags %d out of range", int(s.Flags))
	}
	return nil
}
