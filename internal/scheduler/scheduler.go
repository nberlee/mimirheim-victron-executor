// Package scheduler converts a Mimirheim battery power schedule into Victron
// local Dynamic ESS target-SOC windows.
//
// The conversion has three parts, kept separate so each can be reasoned about
// on its own: projecting the state of charge over the horizon, deciding the
// Victron strategy and restrictions per step, and packing the steps into the
// 48 available schedule slots.
package scheduler

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/nberlee/mimirheim-victron-executor/internal/config"
	"github.com/nberlee/mimirheim-victron-executor/internal/mimirheim"
	"github.com/nberlee/mimirheim-victron-executor/internal/victron"
)

// Intent is what a step is meant to achieve. It is the bridge between the
// optimiser's power plan and the Victron window semantics.
type Intent string

const (
	// IntentCharge charges the battery.
	IntentCharge Intent = "charge"
	// IntentDischargeHouse discharges the battery to cover household load
	// only.
	IntentDischargeHouse Intent = "discharge_house"
	// IntentExport discharges the battery into the grid.
	IntentExport Intent = "export"
	// IntentIdle leaves the battery where it is.
	IntentIdle Intent = "idle"
	// IntentFullCharge is a window injected by the full-charge policy.
	IntentFullCharge Intent = "full_charge"
)

// ProjectedStep is one input step with its state of charge trajectory and its
// Victron window parameters.
type ProjectedStep struct {
	Start    time.Time     `json:"start"`
	Duration time.Duration `json:"duration"`
	// BatteryKW is the planned battery power, positive when discharging.
	BatteryKW float64 `json:"battery_kw"`
	// SocStart and SocEnd are percentages.
	SocStart float64 `json:"soc_start"`
	SocEnd   float64 `json:"soc_end"`
	Intent   Intent  `json:"intent"`
	// InProgress marks the step that contains "now"; its energy has been
	// scaled to the part that is still ahead.
	InProgress      bool                 `json:"in_progress"`
	Strategy        victron.Strategy     `json:"strategy"`
	Restrictions    victron.Restrictions `json:"restrictions"`
	AllowGridFeedIn bool                 `json:"allow_grid_feed_in"`
	PriceImport     *float64             `json:"price_import,omitempty"`
	Clamped         bool                 `json:"clamped,omitempty"`
}

// End returns the exclusive end of the step.
func (p ProjectedStep) End() time.Time { return p.Start.Add(p.Duration) }

// FullChargeWindow is a full-charge window requested by the policy.
type FullChargeWindow struct {
	// Start is when charging towards the target should begin.
	Start time.Time `json:"start"`
	// HoldDuration is how long the battery must stay at the target once it
	// is reached.
	HoldDuration time.Duration `json:"hold_duration"`
	// HoldUntil is the absolute end of the hold, once the threshold has
	// actually been reached. It is what keeps the written hold from sliding
	// forward: without it every re-evaluation would grant another full
	// HoldDuration measured from the moment the projection re-reaches the
	// target, and the battery would be held, possibly on grid power, well
	// past the configured time.
	HoldUntil time.Time `json:"hold_until"`
	// TargetSoc is the SOC to reach, normally 100%.
	TargetSoc float64 `json:"target_soc"`
	// AllowGridCharge permits charging from the grid inside the window.
	AllowGridCharge bool `json:"allow_grid_charge"`
	// Reason documents why the window was placed here.
	Reason string `json:"reason"`
}

// Options are the inputs of Build besides the schedule itself.
type Options struct {
	Now time.Time
	// StartSoc is the state of charge at Now, in percent.
	StartSoc float64
	// StartSocSource documents where StartSoc came from.
	StartSocSource string
	// CapacityKWh is the usable battery capacity the conversion is based on.
	CapacityKWh float64
	Battery     config.Battery
	Policy      config.Policy
	MaxSlots    int
	// MergePowerToleranceKW is how far the battery power of two neighbouring
	// steps may differ before they are kept as separate windows.
	MergePowerToleranceKW float64
	// FullCharge, when set, overrides the schedule from its start until the
	// target has been held for the requested duration.
	FullCharge *FullChargeWindow
}

// Plan is the complete result of a conversion: the trajectory, the slots to
// write and everything worth logging about them.
type Plan struct {
	GeneratedAt    time.Time `json:"generated_at"`
	SolveTime      time.Time `json:"solve_time_utc"`
	SolveStatus    string    `json:"solve_status"`
	Format         string    `json:"payload_format"`
	TimeSource     string    `json:"time_source"`
	StartSoc       float64   `json:"start_soc"`
	StartSocSource string    `json:"start_soc_source"`
	FinalTargetSoc float64   `json:"final_target_soc"`

	InputSteps       int `json:"input_steps"`
	DroppedPastSteps int `json:"dropped_past_steps"`
	ProjectedSteps   int `json:"projected_steps"`
	TruncatedSteps   int `json:"truncated_steps"`

	Steps []ProjectedStep `json:"steps"`
	Slots []victron.Slot  `json:"slots"`

	FirstSlotStart time.Time `json:"first_slot_start"`
	LastSlotEnd    time.Time `json:"last_slot_end"`

	FullChargeInjected bool              `json:"full_charge_injected"`
	FullCharge         *FullChargeWindow `json:"full_charge,omitempty"`
	// FullChargeHoldEnds is the end of the last step that holds the target.
	// The service persists it so that a plan which keeps the battery at the
	// target can be recognised, and replaced, after the hold is over.
	FullChargeHoldEnds time.Time `json:"full_charge_hold_ends,omitempty"`

	Warnings []string `json:"warnings,omitempty"`
}

// Build converts a schedule into a plan.
//
// It returns an error when the schedule cannot be executed safely: an
// unusable state of charge trajectory, or an intent the policy forbids.
func Build(sch mimirheim.Schedule, opt Options) (Plan, error) {
	if opt.CapacityKWh <= 0 {
		return Plan{}, errors.New("battery capacity must be greater than 0")
	}
	if opt.Now.IsZero() {
		return Plan{}, errors.New("now must be set")
	}
	if opt.StartSoc < 0 || opt.StartSoc > 100 {
		return Plan{}, fmt.Errorf("start soc %.2f%% is out of range", opt.StartSoc)
	}
	maxSlots := opt.MaxSlots
	if maxSlots <= 0 || maxSlots > victron.MaxSlots {
		maxSlots = victron.MaxSlots
	}

	plan := Plan{
		GeneratedAt:    opt.Now.UTC(),
		SolveTime:      sch.SolveTime,
		SolveStatus:    sch.SolveStatus,
		Format:         sch.Format,
		TimeSource:     sch.TimeSource,
		StartSoc:       opt.StartSoc,
		StartSocSource: opt.StartSocSource,
		InputSteps:     len(sch.Steps),
		FullCharge:     opt.FullCharge,
	}

	steps := futureSteps(sch.Steps, opt.Now)
	plan.DroppedPastSteps = len(sch.Steps) - len(steps)
	if len(steps) == 0 {
		return plan, errors.New("schedule has no step that ends in the future")
	}

	projected, warnings, err := project(steps, opt)
	if err != nil {
		return plan, err
	}
	plan.Warnings = append(plan.Warnings, warnings...)
	plan.Steps = projected
	plan.ProjectedSteps = len(projected)
	slots, intents, truncated, packWarnings := pack(projected, maxSlots, opt.MergePowerToleranceKW)
	plan.Slots = slots

	// Describe the windows that are actually going to be written, not the
	// projection they came from: packing may have truncated the tail, and a
	// full-charge window that never reaches the GX must not be recorded as
	// one that did.
	for i, in := range intents {
		if in != IntentFullCharge {
			continue
		}
		plan.FullChargeInjected = true
		if end := slots[i].End(); end.After(plan.FullChargeHoldEnds) {
			plan.FullChargeHoldEnds = end
		}
	}
	plan.TruncatedSteps = truncated
	plan.Warnings = append(plan.Warnings, packWarnings...)
	if len(slots) == 0 {
		return plan, errors.New("conversion produced no schedule slots")
	}
	plan.FirstSlotStart = slots[0].Start
	plan.LastSlotEnd = slots[len(slots)-1].End()
	plan.FinalTargetSoc = slots[len(slots)-1].TargetSoc

	for i, s := range slots {
		if err := victron.ValidateSlot(s); err != nil {
			return plan, fmt.Errorf("generated slot %d is invalid: %w", i, err)
		}
	}
	return plan, nil
}

// futureSteps drops the steps that are already over and returns the rest in
// chronological order. The step that contains now is kept: its window is
// still ahead of us in part, and venus-dynamicess accepts a window that
// started in the past.
func futureSteps(steps []mimirheim.Step, now time.Time) []mimirheim.Step {
	out := make([]mimirheim.Step, 0, len(steps))
	for _, s := range steps {
		if s.End().After(now) {
			out = append(out, s)
		}
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].Start.Before(out[b].Start) })
	return out
}

// project walks the horizon, integrating the battery power into a state of
// charge trajectory and deciding the Victron window parameters per step.
// splitAtHoldUntil divides the step that straddles the end of a full-charge
// hold, so that the window written to the GX ends at that instant instead of
// at the next schedule boundary. Holding is a decision about a moment, and the
// optimiser's own steps know nothing about it; the remainder of the step keeps
// the power the optimiser planned for it.
func splitAtHoldUntil(steps []mimirheim.Step, holdUntil time.Time) []mimirheim.Step {
	if holdUntil.IsZero() {
		return steps
	}
	// Slots are written with whole-second durations, and rounding a split
	// with a fractional second in it would push the written window up to half
	// a second past the deadline. Truncating errs the other way.
	holdUntil = holdUntil.Truncate(time.Second)
	for i, s := range steps {
		if !s.Start.Before(holdUntil) || !s.End().After(holdUntil) {
			continue
		}
		head, tail := s, s
		head.Duration = holdUntil.Sub(s.Start)
		tail.Start = holdUntil
		tail.Duration = s.End().Sub(holdUntil)
		out := make([]mimirheim.Step, 0, len(steps)+1)
		out = append(out, steps[:i]...)
		out = append(out, head, tail)
		out = append(out, steps[i+1:]...)
		return out
	}
	return steps
}

func project(steps []mimirheim.Step, opt Options) ([]ProjectedStep, []string, error) {
	var warnings []string
	if opt.FullCharge != nil {
		steps = splitAtHoldUntil(steps, opt.FullCharge.HoldUntil)
	}
	out := make([]ProjectedStep, 0, len(steps))

	soc := opt.StartSoc
	holdUntil := time.Time{}
	fcReached := false

	for _, s := range steps {
		ps := ProjectedStep{
			Start:       s.Start,
			Duration:    s.Duration,
			BatteryKW:   s.BatteryKW,
			SocStart:    soc,
			PriceImport: s.PriceImport,
		}

		// The step that contains now only counts for the part still ahead.
		effective := s.Duration
		if s.Start.Before(opt.Now) {
			ps.InProgress = true
			effective = s.End().Sub(opt.Now)
			if effective <= 0 {
				continue
			}
		}

		// A step whose end coincides with the start of the full-charge window
		// does not overlap it: venus-dynamicess windows are start <= t < stop.
		// A hold whose end is already known applies from the first step: the
		// threshold was reached on an earlier cycle, so this projection must
		// not restart the clock.
		if opt.FullCharge != nil && !opt.FullCharge.HoldUntil.IsZero() && !fcReached {
			fcReached = true
			holdUntil = opt.FullCharge.HoldUntil
		}
		inFullCharge := opt.FullCharge != nil && s.End().After(opt.FullCharge.Start) &&
			(!fcReached || !holdUntil.IsZero() && s.Start.Before(holdUntil))

		switch {
		case inFullCharge:
			ps.Intent = IntentFullCharge
			target := opt.FullCharge.TargetSoc
			if !fcReached {
				// Charge at the configured maximum until the target is hit.
				delta := socDelta(-opt.Battery.MaxChargeKW, effective, opt)
				ps.SocEnd = math.Min(target, soc+delta)
				ps.BatteryKW = -opt.Battery.MaxChargeKW
				if ps.SocEnd >= target-1e-9 {
					fcReached = true
					holdUntil = opt.FullCharge.HoldUntil
					if holdUntil.IsZero() {
						holdUntil = s.End().Add(opt.FullCharge.HoldDuration)
					}
				}
			} else if soc < target-1e-9 {
				// The hold means "keep it at the target", so a battery that
				// is below it charges back up. This is the normal case on the
				// first step of a hold that a previous cycle started: the
				// threshold was reached then, and the pack has drifted since.
				delta := socDelta(-opt.Battery.MaxChargeKW, effective, opt)
				ps.SocEnd = math.Min(target, soc+delta)
				ps.BatteryKW = -opt.Battery.MaxChargeKW
			} else {
				ps.SocEnd = target
				ps.BatteryKW = 0
			}
		default:
			ps.Intent = classify(s, opt)
			if ps.Intent == IntentIdle {
				// Below the deadband the power is optimiser noise, not a
				// plan. Integrating it would make the target SOC of an idle
				// window drift away from the state of charge it is meant to
				// hold.
				ps.BatteryKW = 0
				ps.SocEnd = soc
			} else {
				ps.SocEnd = soc + socDelta(s.BatteryKW, effective, opt)
			}
		}

		// State of charge feasibility.
		//
		// Inside and after an injected full-charge window the optimiser's
		// assumption about the state of charge no longer holds: it planned
		// from a much lower SOC than the one battery care just created.
		// Clamping there is required, because rejecting the schedule would
		// mean the full charge could never complete.
		clampAllowed := opt.Policy.ClampSoc ||
			(opt.FullCharge != nil && s.End().After(opt.FullCharge.Start))
		minSoc := opt.Battery.MinSoc - opt.Policy.SocTolerancePct
		maxSoc := opt.Battery.MaxSoc + opt.Policy.SocTolerancePct
		if ps.SocEnd < minSoc || ps.SocEnd > maxSoc {
			if !clampAllowed {
				return nil, warnings, fmt.Errorf(
					"step at %s would take the battery to %.2f%%, outside the allowed %.1f%%..%.1f%% (tolerance %.1f%%); set policy.clamp_soc to clamp instead",
					s.Start.UTC().Format(time.RFC3339), ps.SocEnd, opt.Battery.MinSoc, opt.Battery.MaxSoc, opt.Policy.SocTolerancePct)
			}
			clamped := math.Min(math.Max(ps.SocEnd, opt.Battery.MinSoc), opt.Battery.MaxSoc)
			warnings = append(warnings, fmt.Sprintf("clamped target soc at %s from %.2f%% to %.2f%%",
				s.Start.UTC().Format(time.RFC3339), ps.SocEnd, clamped))
			ps.SocEnd = clamped
			ps.Clamped = true
		}
		// Never write a target outside the physical range.
		ps.SocEnd = math.Min(math.Max(ps.SocEnd, 0), 100)

		ps.Strategy, ps.Restrictions, ps.AllowGridFeedIn = window(ps, s, opt)

		soc = ps.SocEnd
		out = append(out, ps)
	}
	return out, warnings, nil
}

// socDelta returns the state of charge change, in percent, that batteryKW
// causes over d.
//
//	charging    (batteryKW < 0): |kW| * h * charge_efficiency / capacity * 100
//	discharging (batteryKW > 0): -kW * h / discharge_efficiency / capacity * 100
//
// The efficiency sits on the side where the loss happens: charging puts less
// into the cells than it takes from the AC side, discharging takes more out of
// the cells than it delivers.
func socDelta(batteryKW float64, d time.Duration, opt Options) float64 {
	return SocDeltaPercent(batteryKW, d, opt.Battery, opt.CapacityKWh)
}

// SocDeltaPercent is the same calculation as a standalone function, so that
// callers outside this package can undo one step of it. The service needs
// that for the fallback starting SOC: Mimirheim's soc_kwh is the state of
// charge at the *end* of a step, so the step's own energy has to be taken
// back out to get the state of charge now.
func SocDeltaPercent(batteryKW float64, d time.Duration, battery config.Battery, capacityKWh float64) float64 {
	hours := d.Hours()
	if hours <= 0 || batteryKW == 0 || capacityKWh <= 0 {
		return 0
	}
	if batteryKW < 0 {
		return -batteryKW * hours * battery.ChargeEfficiency / capacityKWh * 100
	}
	return -batteryKW * hours / battery.DischargeEfficiency / capacityKWh * 100
}

// PredictedStartSoc turns the optimiser's own state of charge prediction into
// a starting point for the projection at now.
//
// Mimirheim publishes soc_kwh as the state of charge at the *end* of a step,
// so the part of the first step that is still ahead has to be taken back out.
// Doing that here keeps the service and the offline print-plan command in
// agreement; it is only used when the GX cannot be asked for the measured
// value.
func PredictedStartSoc(sch mimirheim.Schedule, now time.Time, battery config.Battery, capacityKWh float64) (float64, bool) {
	steps := futureSteps(sch.Steps, now)
	if len(steps) == 0 || capacityKWh <= 0 {
		return 0, false
	}
	step := steps[0]
	soc, ok := step.PredictedSocPercent(capacityKWh)
	if !ok {
		return 0, false
	}
	remaining := step.Duration
	if step.Start.Before(now) {
		remaining = step.End().Sub(now)
	}
	if remaining < 0 {
		remaining = 0
	}
	soc -= SocDeltaPercent(step.BatteryKW, remaining, battery, capacityKWh)
	if soc < 0 || soc > 100 {
		return 0, false
	}
	return soc, true
}

// classify decides what a step is trying to do.
func classify(s mimirheim.Step, opt Options) Intent {
	dead := opt.Policy.IdleThresholdKW
	switch {
	case s.Charging(dead):
		return IntentCharge
	case s.Discharging(dead):
		if s.BatteryExportKW() > dead {
			return IntentExport
		}
		return IntentDischargeHouse
	default:
		return IntentIdle
	}
}

// window maps an intent onto the Victron window parameters.
//
// Two rules apply to every window, because they are household policy and not
// a property of the individual step:
//
//   - when grid charging is not allowed, the grid-to-battery restriction is
//     always set;
//   - when battery export is not allowed, the battery-to-grid restriction is
//     always set.
//
// AllowGridFeedIn follows the schedule's own export intent. This deviates
// from a literal reading of "discharging for the household means
// AllowGridFeedIn = false": on a PV system the same window often exports
// solar surplus, and denying feed-in would make venus-dynamicess curtail the
// PV. The battery is still kept out of the grid by the restriction bit.
func window(ps ProjectedStep, s mimirheim.Step, opt Options) (victron.Strategy, victron.Restrictions, bool) {
	restrictions := victron.RestrictNone
	allowGridCharge := opt.Policy.AllowGridCharge
	if ps.Intent == IntentFullCharge && opt.FullCharge != nil {
		allowGridCharge = opt.FullCharge.AllowGridCharge
	}
	if !allowGridCharge {
		restrictions |= victron.RestrictGridToBat
	}
	if !opt.Policy.AllowBatteryExport || ps.Intent == IntentFullCharge {
		restrictions |= victron.RestrictBatToGrid
	}

	feedIn := opt.Policy.DefaultAllowGridFeedIn || s.GridExport > opt.Policy.IdleThresholdKW

	strategy := victron.StrategyTargetSoc
	switch ps.Intent {
	case IntentIdle:
		if opt.Policy.IdleStrategy == "selfconsume" {
			strategy = victron.StrategySelfConsume
		}
	case IntentExport:
		// Trading windows must be able to push into the grid, but only when
		// the policy allows the battery to be exported at all. The intent is
		// derived from the schedule and the deadband is smaller than the
		// validation tolerance, so a step can be classified as an export
		// without having been rejected; clearing the restriction here would
		// then let the whole discharge rate go to the grid.
		feedIn = true
		if opt.Policy.AllowBatteryExport {
			restrictions &= ^victron.RestrictBatToGrid
		}
	}
	return strategy, restrictions, feedIn
}

// pack merges neighbouring steps that ask for the same window and turns them
// into Victron slots.
//
// Two steps are merged only when their window parameters are identical and
// their battery power is nearly the same. venus-dynamicess ramps the state of
// charge linearly towards TargetSoc across a window, so merging steps of
// equal power keeps the trajectory intact while merging steps of different
// power would flatten it.
func pack(steps []ProjectedStep, maxSlots int, powerTolerance float64) ([]victron.Slot, []Intent, int, []string) {
	var warnings []string
	if powerTolerance < 0 {
		powerTolerance = 0
	}

	type group struct {
		start    time.Time
		end      time.Time
		target   float64
		strategy victron.Strategy
		restrict victron.Restrictions
		feedIn   bool
		power    float64
		intent   Intent
		steps    int
	}
	var groups []group
	for _, s := range steps {
		if len(groups) > 0 {
			g := &groups[len(groups)-1]
			// The intent is part of the shape: a full-charge hold and an
			// ordinary idle window can look identical otherwise, and merging
			// them would hide where the injected window ends.
			sameShape := g.strategy == s.Strategy && g.restrict == s.Restrictions &&
				g.feedIn == s.AllowGridFeedIn && g.intent == s.Intent
			contiguous := !s.Start.After(g.end)
			samePower := math.Abs(g.power-s.BatteryKW) <= powerTolerance
			if sameShape && contiguous && samePower {
				g.end = s.End()
				g.target = s.SocEnd
				g.steps++
				continue
			}
		}
		groups = append(groups, group{
			start: s.Start, end: s.End(), target: s.SocEnd,
			strategy: s.Strategy, restrict: s.Restrictions, feedIn: s.AllowGridFeedIn,
			power: s.BatteryKW, intent: s.Intent, steps: 1,
		})
	}

	truncated := 0
	if len(groups) > maxSlots {
		for _, g := range groups[maxSlots:] {
			truncated += g.steps
		}
		warnings = append(warnings, fmt.Sprintf(
			"schedule needs %d windows but only %d slots are available; %d steps beyond %s were dropped and will be written on a later cycle",
			len(groups), maxSlots, truncated, groups[maxSlots].start.UTC().Format(time.RFC3339)))
		groups = groups[:maxSlots]
	}

	slots := make([]victron.Slot, 0, len(groups))
	intents := make([]Intent, 0, len(groups))
	for _, g := range groups {
		target := g.target
		if target < minWritableTargetSoc {
			// venus-dynamicess treats TargetSoc <= 0 as "not set" and falls
			// back to the legacy /Soc value, so a zero target can never be
			// written.
			warnings = append(warnings, fmt.Sprintf("raised target soc of the window at %s from %.2f%% to %.2f%%",
				g.start.UTC().Format(time.RFC3339), target, minWritableTargetSoc))
			target = minWritableTargetSoc
		}
		slots = append(slots, victron.Slot{
			Start:           g.start.UTC().Truncate(time.Second),
			Duration:        g.end.Sub(g.start).Round(time.Second),
			TargetSoc:       target,
			AllowGridFeedIn: g.feedIn,
			Restrictions:    g.restrict,
			Strategy:        g.strategy,
			Flags:           victron.FlagNone,
		})
		intents = append(intents, g.intent)
	}
	return slots, intents, truncated, warnings
}

// minWritableTargetSoc is the lowest target SOC that venus-dynamicess still
// reads as a real target.
//
// Upstream rejects a window when round(target, WorkingSocPrecision) <= 0.1
// (dynamicess.py, SELFCONSUME_INVALID_TARGETSOC). WorkingSocPrecision starts
// at 0, so on a system whose measured SOC has no decimals the target is
// rounded to a whole percent and anything below 1% can round down into the
// rejected range. One percent is the lowest value that survives every
// precision.
const minWritableTargetSoc = 1.0
