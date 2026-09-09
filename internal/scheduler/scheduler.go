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
	// InCareHold marks a step the optimiser's battery-care policy constrained
	// the state of charge on, and CareDwell the subset of those the battery
	// enters already at or above the target: the dwell itself, as opposed to
	// the step that climbs into it.
	//
	// Both are part of the window shape. InCareHold matters on its own for a
	// hold of zero length - upstream calls it a touch - where the target must
	// simply be reached by the end of one particular step. There is no dwell
	// to separate then, and only the boundary of the constrained step keeps
	// the controller from arriving at the target somewhere in the middle of a
	// longer window instead of at the end of that one.
	InCareHold bool `json:"in_care_hold,omitempty"`
	CareDwell  bool `json:"care_dwell,omitempty"`
}

// End returns the exclusive end of the step.
func (p ProjectedStep) End() time.Time { return p.Start.Add(p.Duration) }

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
	slots, truncated, packWarnings := pack(projected, maxSlots, opt.MergePowerToleranceKW)
	plan.Slots = slots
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

// reanchorLimit is how far the optimiser's state of charge may sit from this
// executor's projection before the projection wins.
//
// It follows policy.soc_tolerance_pct, which is exactly the question of how
// far the optimiser's estimate may be from the real battery before it stops
// being usable - but it does not inherit that setting's ceiling. The
// tolerance may be configured as high as 50%, which is a reasonable amount of
// slack to accept a schedule with and an absurd amount to re-anchor a target
// on: at 50 a stale prediction of 100% would be adopted over a measured 50%,
// and a window that plans no battery power at all would charge the pack.
// maxReanchorPct is the size of a disagreement that can still be accumulated
// efficiency error rather than a different model of the battery.
func reanchorLimit(opt Options) float64 {
	return math.Min(opt.Policy.SocTolerancePct, maxReanchorPct)
}

// maxReanchorPct bounds reanchorLimit. See the comment there.
const maxReanchorPct = 5.0

// project walks the horizon, integrating the battery power into a state of
// charge trajectory and deciding the Victron window parameters per step.
func project(steps []mimirheim.Step, opt Options) ([]ProjectedStep, []string, error) {
	var warnings []string
	out := make([]ProjectedStep, 0, len(steps))

	soc := opt.StartSoc
	// The largest disagreement between the optimiser's own state of charge
	// and this executor's projection of it, reported once per plan rather
	// than per step.
	worstDrift, worstDriftAt := 0.0, time.Time{}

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

		// Whether this step is the dwell of a battery-care hold or the climb
		// into it is decided on the state of charge the battery enters with,
		// which is the projection so far - the same number the controller
		// will be ramping from.
		if s.CareTargetKWh != nil {
			ps.InCareHold = true
			if opt.CapacityKWh > 0 {
				ps.CareDwell = soc >= *s.CareTargetKWh/opt.CapacityKWh*100-socHoldEpsilon
			}
		}

		ps.Intent = classify(s, opt)
		if ps.Intent == IntentIdle {
			// Below the deadband the power is optimiser noise, not a plan,
			// so integrating it would make the target SOC of an idle window
			// drift away from the state of charge it is meant to hold.
			//
			// Prefer the optimiser's own predicted SOC for the step when it
			// published one and the two models still agree. An idle window is
			// where the optimiser parks the battery deliberately - a planned
			// hold at the top for cell balancing is exactly this shape - and
			// the point of such a hold is the SOC it dwells at. Reusing the
			// projection's running SOC instead would carry every accumulated
			// efficiency error into the target, so a hold meant for 100%
			// could be written as 97% and never balance the pack.
			//
			// The agreement matters because taking the optimiser's number
			// re-anchors everything after it, and only one of the two numbers
			// is measured. Past the limit the measured anchor wins and the
			// disagreement is reported, because a stale or wrongly scaled
			// prediction would otherwise become a target the battery is sent
			// to chase.
			ps.BatteryKW = 0
			ps.SocEnd = soc
			if predicted, ok := s.PredictedSocPercent(opt.CapacityKWh); ok {
				drift := math.Abs(predicted - soc)
				if drift > worstDrift {
					worstDrift, worstDriftAt = drift, s.Start
				}
				if drift <= reanchorLimit(opt) {
					ps.SocEnd = predicted
				}
			}
		} else {
			ps.SocEnd = soc + socDelta(s.BatteryKW, effective, opt)
		}

		// State of charge feasibility.
		minSoc := opt.Battery.MinSoc - opt.Policy.SocTolerancePct
		maxSoc := opt.Battery.MaxSoc + opt.Policy.SocTolerancePct
		if ps.SocEnd < minSoc || ps.SocEnd > maxSoc {
			if !opt.Policy.ClampSoc {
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
	if limit := reanchorLimit(opt); worstDrift > limit {
		warnings = append(warnings, fmt.Sprintf(
			"the optimiser's predicted state of charge and this executor's projection disagree by %.2f%% at %s, more than the %.1f%% allowed, so idle windows keep the measured projection; check that victron.battery_capacity_kwh matches the capacity the optimiser models and that the efficiencies agree",
			worstDrift, worstDriftAt.UTC().Format(time.RFC3339), limit))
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
	if !opt.Policy.AllowGridCharge {
		restrictions |= victron.RestrictGridToBat
	}
	if !opt.Policy.AllowBatteryExport {
		restrictions |= victron.RestrictBatToGrid
	}

	feedIn := opt.Policy.DefaultAllowGridFeedIn || s.GridExport > opt.Policy.IdleThresholdKW

	strategy := victron.StrategyTargetSoc
	switch ps.Intent {
	case IntentIdle:
		// SELFCONSUME tells the controller to ignore the target and follow
		// the house; upstream clears TargetSoc entirely for such a window.
		// That is a fair choice for a window where the plan has nothing for
		// the battery to do, and the wrong one for a window where the
		// optimiser deliberately parked it at a particular state of charge.
		// A hold at the top is exactly the second kind: self-consuming
		// through it would let the household load pull the battery back down,
		// the cells would never balance, and the optimiser - which resets
		// only on a measured arrival at the top - would keep asking.
		//
		// So the option applies only where the optimiser expressed no
		// opinion. Where it published a state of charge for the step, that is
		// an instruction, and TARGETSOC is what executes it.
		if opt.Policy.IdleStrategy == "selfconsume" {
			if _, planned := s.PredictedSocPercent(opt.CapacityKWh); !planned {
				strategy = victron.StrategySelfConsume
			}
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

// holdsItsSoc reports whether a step asks for no battery power, which is what
// a hold looks like. Whether it really holds is decided per window rather than
// per step, by socHoldTolerance below.
func holdsItsSoc(s ProjectedStep) bool { return s.BatteryKW == 0 }

// socHoldTolerance is how far the state of charge may move across a window of
// zero-power steps before the window stops counting as a hold.
//
// It is what keeps the step that arrives at a hold's target out of the hold
// itself. The controller ramps linearly from the state of charge it measures
// to TargetSoc across the whole window, so folding the arrival into the hold
// stretches it over the hold's entire length: a battery that starts a
// two-hour hold at 98% would be walked up to 100% over those two hours and
// reach the top just as the window ends. Dwelling at the top is the only
// thing that balances the cells, and that dwell would be zero. Kept apart,
// the arrival gets its own short window and the hold that follows is flat.
//
// It is measured from the start of the window rather than per step, so a slow
// drift cannot accumulate across a long merge: eight steps of a tenth of a
// percent each are a climb of most of a percent, however gentle each one
// looks. It is not zero because the deadband lets a little real power through,
// and splitting a window over a tenth of a percent everywhere would spend
// slots out of a budget of 48 on differences nothing depends on.
//
// It applies only to a window that is drifting and outside a battery-care
// hold. A window that is deliberately flat - every step holding the state of charge exactly, which is what the
// optimiser plans when it parks the battery somewhere - never merges with one
// that is not, whatever the size of the difference. The controller reaches
// TargetSoc at the *end* of a window, so any shortfall at all is stretched
// across the whole of it, and it does not treat a measured 99.9% as full: a
// hold entered a twentieth of a percent low would spend its whole length
// climbing and dwell for none of it.
//
// Keying that on flatness rather than on where the hold sits is what makes it
// independent of the target. The optimiser's care target is its own setting
// and need not be this executor's battery.max_soc, or 100 at all.
//
// Flatness alone is not enough for a care hold, because the optimiser
// constrains one as "at or above the target" rather than as equality: a small
// surplus can keep trickling in throughout, and then no step is flat and the
// arrival has nothing to distinguish it. There the optimiser says outright
// which steps it held, and ProjectedStep.CareDwell carries the answer.
const socHoldTolerance = 0.1

// socHoldEpsilon is what counts as no movement at all. See socHoldTolerance.
const socHoldEpsilon = 1e-9

// flatHold reports whether a step asks for no battery power and no movement
// at all, which is what the optimiser plans for a deliberate hold. See
// socHoldTolerance.
func flatHold(s ProjectedStep) bool {
	return holdsItsSoc(s) && math.Abs(s.SocEnd-s.SocStart) <= socHoldEpsilon
}

// pack merges neighbouring steps that ask for the same window and turns them
// into Victron slots.
//
// Two steps are merged only when their window parameters are identical and
// their battery power is nearly the same. venus-dynamicess ramps the state of
// charge linearly towards TargetSoc across a window, so merging steps of
// equal power keeps the trajectory intact while merging steps of different
// power would flatten it.
//
// The same ramp is why a window with no battery power in it is not always
// mergeable with the next one: see holdsItsSoc.
func pack(steps []ProjectedStep, maxSlots int, powerTolerance float64) ([]victron.Slot, int, []string) {
	var warnings []string
	if powerTolerance < 0 {
		powerTolerance = 0
	}

	type group struct {
		start      time.Time
		end        time.Time
		target     float64
		strategy   victron.Strategy
		restrict   victron.Restrictions
		feedIn     bool
		power      float64
		intent     Intent
		holds      bool
		flat       bool
		inCareHold bool
		careDwell  bool
		socStart   float64
		steps      int
	}
	var groups []group
	for _, s := range steps {
		if len(groups) > 0 {
			g := &groups[len(groups)-1]
			// The intent is part of the shape: two windows that look
			// identical otherwise can mean different things, and merging
			// them would hide the boundary between them.
			sameShape := g.strategy == s.Strategy && g.restrict == s.Restrictions &&
				g.feedIn == s.AllowGridFeedIn && g.intent == s.Intent &&
				g.holds == holdsItsSoc(s) && g.flat == flatHold(s) &&
				g.inCareHold == s.InCareHold && g.careDwell == s.CareDwell
			// A drifting window of zero-power steps stays one window only
			// while it is still near the state of charge it started at. A
			// deliberately flat one cannot drift at all, and the check above
			// has already kept the step that climbs into it out.
			if sameShape && g.holds && !g.flat && math.Abs(s.SocEnd-g.socStart) > socHoldTolerance {
				sameShape = false
			}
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
			power: s.BatteryKW, intent: s.Intent, holds: holdsItsSoc(s),
			flat: flatHold(s), inCareHold: s.InCareHold, careDwell: s.CareDwell,
			socStart: s.SocStart, steps: 1,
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
	}
	return slots, truncated, warnings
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
