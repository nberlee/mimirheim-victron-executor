// Package mimirheim parses the schedules that the Mimirheim optimiser
// publishes on MQTT into one canonical, timestamped model.
//
// Two payload shapes are supported:
//
//  1. The generic shape documented in the README: absolute per-step
//     timestamps and an explicit battery power per step.
//
//  2. Mimirheim's own SolveResult (topic "<prefix>/strategy/schedule"), which
//     carries a "schedule" array of steps identified by the integer step index
//     "t" and a "devices" map per step. That payload contains no timestamps at
//     all, so the absolute time of step 0 has to come from somewhere else; see
//     Anchor.
package mimirheim

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// SignConvention describes how the battery power of a step is signed.
type SignConvention string

const (
	// SignPositiveDischarge is the default and matches both the README and
	// Mimirheim's DeviceSetpoint: positive means the device produces power
	// (battery discharging), negative means it consumes power (charging).
	SignPositiveDischarge SignConvention = "positive_discharge"
	// SignPositiveCharge is the opposite convention, kept configurable
	// because it is the more common one outside Mimirheim.
	SignPositiveCharge SignConvention = "positive_charge"
)

// Valid reports whether the convention is one of the known values.
func (s SignConvention) Valid() bool {
	return s == SignPositiveDischarge || s == SignPositiveCharge
}

// Step is one dispatch interval of a schedule, with absolute times and the
// canonical sign convention applied (positive battery power = discharging).
type Step struct {
	Start       time.Time
	Duration    time.Duration
	BatteryKW   float64
	GridImport  float64
	GridExport  float64
	PriceImport *float64
	PriceExport *float64
	Confidence  *float64
	// PredictedSoc is the state of charge in percent that the optimiser
	// expects for the step, when the payload provides it.
	PredictedSoc *float64
	// PredictedSocKWh is the same in kWh, as Mimirheim publishes it in the
	// per-step device entry ("soc_kwh").
	PredictedSocKWh *float64
	// NonBatteryNetKW is the net power of every device except the home
	// battery, using the same sign convention as the payload before
	// normalisation: positive means producing (PV), negative means consuming
	// (house load, EV charging). It is what makes it possible to tell PV
	// export apart from battery export.
	NonBatteryNetKW float64
	// HasDeviceBreakdown reports whether NonBatteryNetKW could be computed.
	HasDeviceBreakdown bool
	// CareTargetKWh is set on the steps the optimiser's battery-care policy
	// held the state of charge over, to the target it held it at. It is nil
	// everywhere else, including on every step when the policy is off or was
	// not due.
	//
	// It exists because a hold cannot be recognised from the power: the
	// optimiser constrains it as "at or above the target", so a small surplus
	// can keep trickling in while the battery is being held, and the steps
	// look like any other stretch of near-zero power.
	CareTargetKWh *float64
	// ZeroExchange is the battery's zero_exchange_active flag for this step:
	// true when the optimiser chose the home battery as the closed-loop
	// enforcer of a step planned at (near) zero grid exchange. It is nil when
	// the payload does not carry the flag - the generic format, a battery
	// without the zero-exchange capability, or an older Mimirheim - and the
	// executor then behaves exactly as it did before the flag existed.
	ZeroExchange *bool
}

// ZeroExchangeEnforced reports whether the optimiser asked the battery to
// hold the grid exchange at zero in this step.
func (s Step) ZeroExchangeEnforced() bool { return s.ZeroExchange != nil && *s.ZeroExchange }

// BatteryExportKW returns how much of the grid export in this step can only
// come from the battery.
//
// The step obeys the power balance
//
//	grid_export - grid_import = non_battery_net + battery_discharge
//
// so any export beyond the non-battery surplus must come out of the battery.
// When the payload has no device breakdown, the whole export is attributed to
// the battery whenever the battery is discharging, which is the conservative
// answer for a policy that forbids battery export.
func (s Step) BatteryExportKW() float64 {
	if s.GridExport <= 0 {
		return 0
	}
	if !s.HasDeviceBreakdown {
		if s.BatteryKW > 0 {
			return math.Min(s.BatteryKW, s.GridExport)
		}
		return 0
	}
	surplus := math.Max(0, s.NonBatteryNetKW)
	return math.Max(0, s.GridExport-surplus)
}

// GridChargeKW returns how much of the battery charging in this step can only
// come from the grid. It is the mirror image of BatteryExportKW: grid import
// beyond the deficit of everything that is not the battery must end up in the
// battery.
func (s Step) GridChargeKW() float64 {
	if s.GridImport <= 0 || s.BatteryKW >= 0 {
		return 0
	}
	charge := -s.BatteryKW
	if !s.HasDeviceBreakdown {
		return math.Min(charge, s.GridImport)
	}
	deficit := math.Max(0, -s.NonBatteryNetKW)
	return math.Min(charge, math.Max(0, s.GridImport-deficit))
}

// PredictedSocPercent returns the predicted state of charge in percent,
// converting from kWh when that is what the payload carried.
func (s Step) PredictedSocPercent(capacityKWh float64) (float64, bool) {
	if s.PredictedSoc != nil {
		return *s.PredictedSoc, true
	}
	if s.PredictedSocKWh != nil && capacityKWh > 0 {
		return *s.PredictedSocKWh / capacityKWh * 100, true
	}
	return 0, false
}

// End returns the exclusive end of the step.
func (s Step) End() time.Time { return s.Start.Add(s.Duration) }

// Charging reports whether the step charges the battery beyond the deadband.
func (s Step) Charging(deadbandKW float64) bool { return s.BatteryKW < -deadbandKW }

// Discharging reports whether the step discharges the battery beyond the
// deadband.
func (s Step) Discharging(deadbandKW float64) bool { return s.BatteryKW > deadbandKW }

// Idle reports whether the step leaves the battery alone.
func (s Step) Idle(deadbandKW float64) bool {
	return !s.Charging(deadbandKW) && !s.Discharging(deadbandKW)
}

// Schedule is a parsed, timestamped Mimirheim schedule.
type Schedule struct {
	// SolveTime is when the optimiser produced this schedule. Freshness of
	// the whole schedule is judged by this timestamp only.
	SolveTime time.Time
	// SolveStatus is the optimiser's own verdict, e.g. "optimal".
	SolveStatus string
	// Strategy is the optimisation strategy that was active, when reported.
	Strategy string
	// DispatchSuppressed is Mimirheim's flag for "the optimised plan was not
	// worth executing, here is an idle plan instead". It is a valid schedule.
	DispatchSuppressed bool
	// StepSeconds is the nominal step length of the payload.
	StepSeconds int
	// Steps are the dispatch intervals, in chronological order.
	Steps []Step
	// BatteryDevice is the device name the battery power was taken from, for
	// the device-map payload shape.
	BatteryDevice string
	// Format names the payload shape that was recognised.
	Format string
	// TimeSource documents where the absolute times came from. It is part of
	// the audit trail of a schedule that is about to move real energy.
	TimeSource string
	// SolveTimeSource documents where SolveTime came from.
	SolveTimeSource string
	// ZeroExchangeCapable reports whether any step carries a non-null
	// zero_exchange_active flag for the battery, i.e. whether the optimiser
	// has the battery's zero-exchange capability switched on at all.
	ZeroExchangeCapable bool
}

// Payload shape names reported in Schedule.Format.
const (
	FormatGenericSteps = "generic_steps"
	FormatSolveResult  = "mimirheim_solve_result"
)

// Horizon returns the exclusive end of the last step.
func (s Schedule) Horizon() time.Time {
	if len(s.Steps) == 0 {
		return time.Time{}
	}
	return s.Steps[len(s.Steps)-1].End()
}

// FirstStart returns the start of the first step.
func (s Schedule) FirstStart() time.Time {
	if len(s.Steps) == 0 {
		return time.Time{}
	}
	return s.Steps[0].Start
}

// Age returns how long ago the schedule was solved.
func (s Schedule) Age(now time.Time) time.Duration { return now.Sub(s.SolveTime) }

// parseTime accepts the timestamp spellings seen on the Mimirheim topics:
// RFC3339 with a "Z" suffix, RFC3339 with a numeric offset (Python's
// datetime.isoformat() writes "+00:00"), and, tolerantly, a timestamp with no
// zone at all, which Mimirheim always means as UTC.
func parseTime(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, fmt.Errorf("empty timestamp")
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05",
	}
	for _, l := range layouts {
		if t, err := time.Parse(l, s); err == nil {
			// Layouts without zone information are interpreted as UTC by
			// time.Parse, which is exactly what Mimirheim means.
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("unrecognised timestamp %q", s)
}

// floorTo rounds t down to a multiple of d since the Unix epoch.
func floorTo(t time.Time, d time.Duration) time.Time {
	if d <= 0 {
		return t
	}
	return t.Add(-time.Duration(t.UnixNano() % int64(d))).UTC()
}
