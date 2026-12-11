// Package scheduler converts a Mimirheim battery power schedule into Victron
// local Dynamic ESS target-SOC windows.
//
// The conversion has three parts, kept separate so each can be reasoned about
// on its own: projecting the state of charge over the horizon, deciding the
// Victron strategy and restrictions per step, and packing the steps into the
// 48 available schedule slots.
package scheduler

import (
	"encoding/json"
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
	InProgress bool `json:"in_progress"`
	// Reanchored marks the step in progress whose target is the optimiser's
	// predicted state of charge at the end of the step rather than the
	// measured state of charge plus the planned power for the time left.
	// See activeReanchor.
	Reanchored bool `json:"reanchored,omitempty"`
	// apart marks a step pack always writes as a window of its own. See
	// keepApart.
	apart bool
	// CatchUpKW is the average AC power the step in progress needs, from
	// the measured state of charge, to reach its target in the time left.
	// Set only on a reanchored step.
	CatchUpKW       float64              `json:"catch_up_kw,omitempty"`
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

	// ZeroExchange marks a step written as SELFCONSUME because the optimiser
	// made the battery the zero-exchange enforcer for it. See window.
	ZeroExchange bool `json:"zero_exchange,omitempty"`
	// ZeroExchangeDeclined says why a step the optimiser flagged for zero
	// exchange was written as TARGETSOC instead. Empty on every other step.
	ZeroExchangeDeclined string `json:"zero_exchange_declined,omitempty"`
	// Saturated marks a zero-exchange step whose projected state of charge
	// was stopped at the ESS minimum or at full, which is where the
	// self-consuming battery physically stops.
	Saturated bool `json:"saturated,omitempty"`
	// TopOff marks a step rewritten as a charge to battery.max_soc because
	// the plan climbs to full shortly anyway. See applyTopOff.
	TopOff bool `json:"top_off,omitempty"`
}

// Reasons recorded in ProjectedStep.ZeroExchangeDeclined.
const (
	// DeclinedGated: the plan as a whole could not use zero exchange; see
	// Plan.ZeroExchangeDisabledReason.
	DeclinedGated = "gated"
	// DeclinedCareHold: the step is part of a battery-care hold, whose
	// target a SELFCONSUME window would discard.
	DeclinedCareHold = "care_hold"
	// DeclinedTopHold: the battery is, or is planned to be, full and idle or
	// charging; self-consuming there would let the house drain a hold at the
	// top, and a full battery cannot absorb a surplus anyway.
	DeclinedTopHold = "top_hold"
	// DeclinedDemoted: even self-consuming, the step would leave the allowed
	// state of charge range, so it is executed as a plain TARGETSOC window
	// under the normal rules.
	DeclinedDemoted = "demoted"
)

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
	// EssMinSoc is the ESS minimum state of charge of the device Dynamic ESS
	// drives, in percent, or nil when it is not known. Inside a SELFCONSUME
	// window it is the only floor, so zero exchange is not used without it.
	EssMinSoc *float64
	// SelfConsumeGridSetpointW is the grid setpoint, in W, that a SELFCONSUME
	// window holds on this system, or nil when it is not known: 0 on a Multi
	// RS, the ESS grid setpoint on VE.Bus. Zero exchange is used only when it
	// is known and close to zero.
	SelfConsumeGridSetpointW *float64
}

// selfConsumeSetpointToleranceW is how far from zero the grid setpoint a
// SELFCONSUME window holds may be for the window to still count as zero
// exchange. Installers often leave a small import bias, tens of watts, so the
// meter never reads export; a larger setpoint is a deliberate import or
// export the optimiser did not plan.
const selfConsumeSetpointToleranceW = 100.0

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
	// FinalTargetSoc is the target written into the last window. When that
	// window is a zero-exchange SELFCONSUME window, the controller does not
	// follow it and it is only the projected state of charge.
	FinalTargetSoc float64 `json:"final_target_soc"`

	InputSteps       int `json:"input_steps"`
	DroppedPastSteps int `json:"dropped_past_steps"`
	ProjectedSteps   int `json:"projected_steps"`
	TruncatedSteps   int `json:"truncated_steps"`

	Steps []ProjectedStep `json:"steps"`
	Slots []victron.Slot  `json:"slots"`

	FirstSlotStart time.Time `json:"first_slot_start"`
	LastSlotEnd    time.Time `json:"last_slot_end"`

	// ZeroExchangeSteps and ZeroExchangeSlots count the steps and the
	// written windows that use SELFCONSUME for zero exchange.
	ZeroExchangeSteps int `json:"zero_exchange_steps"`
	ZeroExchangeSlots int `json:"zero_exchange_slots"`
	// ZeroExchangeDeclinedSteps counts the flagged steps written as
	// TARGETSOC for a reason particular to the step (care hold, top hold,
	// demotion). With a correct optimiser it stays at zero.
	ZeroExchangeDeclinedSteps int `json:"zero_exchange_declined_steps"`
	// ZeroExchangeDisabledReason is set when the schedule flags steps for
	// zero exchange but this plan cannot use it at all.
	ZeroExchangeDisabledReason string `json:"zero_exchange_disabled_reason,omitempty"`

	// TopOffSteps counts the steps rewritten by policy.top_off, and
	// TopOffUntil is the end of the last of them.
	TopOffSteps int        `json:"top_off_steps,omitempty"`
	TopOffUntil *time.Time `json:"top_off_until,omitempty"`

	Warnings []Warning `json:"warnings,omitempty"`
}

// Warning is one thing about a plan worth telling the operator.
//
// The same schedule is rebuilt into a plan every reevaluate_interval, and
// several messages carry figures that drift as time passes: the power a
// catch-up needs grows as the window runs out. Key names the condition
// without those figures, so the service can report each condition once per
// solve instead of once per cycle.
type Warning struct {
	Key     string
	Message string
}

// String returns the message.
func (w Warning) String() string { return w.Message }

// MarshalJSON encodes the warning as its message, so /last-plan shows the
// same list of strings it always has.
func (w Warning) MarshalJSON() ([]byte, error) { return json.Marshal(w.Message) }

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

	zeroExchange, reason := zeroExchangeGate(sch, opt)
	plan.ZeroExchangeDisabledReason = reason

	topOff := topOffUntil(steps, opt)
	projected, warnings, err := project(steps, opt, zeroExchange, topOff)
	if err != nil {
		return plan, err
	}
	if topOff != nil {
		keepApartAsWithoutTopOff(projected, steps, opt, zeroExchange)
	}
	plan.Warnings = append(plan.Warnings, warnings...)
	plan.Steps = projected
	plan.ProjectedSteps = len(projected)
	for _, ps := range projected {
		if ps.TopOff {
			plan.TopOffSteps++
			plan.TopOffUntil = topOff
		}
		if ps.ZeroExchange {
			plan.ZeroExchangeSteps++
		}
		if ps.ZeroExchangeDeclined != "" && ps.ZeroExchangeDeclined != DeclinedGated {
			plan.ZeroExchangeDeclinedSteps++
		}
	}
	slots, truncated, packWarnings, zeroExchangeSlots := pack(projected, maxSlots, opt.MergePowerToleranceKW)
	if truncated > 0 {
		// A window kept apart buys stable slot indices with a slot. When
		// the plan does not fit, coverage comes first: if packing without
		// those boundaries drops fewer steps, that is what is written.
		loose := make([]ProjectedStep, len(projected))
		copy(loose, projected)
		for i := range loose {
			loose[i].apart = false
		}
		if s, t, w, z := pack(loose, maxSlots, opt.MergePowerToleranceKW); t < truncated {
			slots, truncated, packWarnings, zeroExchangeSlots = s, t, w, z
		}
	}
	plan.Slots = slots
	plan.ZeroExchangeSlots = zeroExchangeSlots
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

// zeroExchangeGate decides whether this plan may use SELFCONSUME for the
// steps the optimiser flagged for zero exchange, and if not, why not.
//
// The flags are honoured whenever the schedule carries them: the optimiser
// only publishes them when the battery's zero_exchange capability is on, so
// that capability is the switch. A schedule without flags is not an error and
// gives no reason.
//
// Inside a SELFCONSUME window the controller has no target and no maximum:
// the battery follows the grid meter until the ESS minimum state of charge or
// until it is full. So battery.max_soc must be 100, and the ESS floor must be
// known and protect battery.min_soc. Anything uncertain disables zero
// exchange for the plan, which is the behaviour from before it existed.
func zeroExchangeGate(sch mimirheim.Schedule, opt Options) (bool, string) {
	if !sch.ZeroExchangeCapable {
		return false, ""
	}
	if opt.Battery.MaxSoc < 100 {
		return false, fmt.Sprintf("battery.max_soc is %.1f%%, and a selfconsume window charges to full and cannot honour a lower maximum",
			opt.Battery.MaxSoc)
	}
	if opt.EssMinSoc == nil {
		return false, "the ESS minimum state of charge is unknown or ambiguous, and inside a selfconsume window it is the only floor"
	}
	if *opt.EssMinSoc < opt.Battery.MinSoc-opt.Policy.SocTolerancePct {
		return false, fmt.Sprintf("the ESS minimum state of charge %.1f%% is below battery.min_soc %.1f%% (tolerance %.1f%%), and inside a selfconsume window it is the only floor",
			*opt.EssMinSoc, opt.Battery.MinSoc, opt.Policy.SocTolerancePct)
	}
	if opt.SelfConsumeGridSetpointW == nil {
		return false, "the grid setpoint a selfconsume window holds is unknown: on VE.Bus it is the ESS grid setpoint, which could not be read, and on a mixed VE.Bus and Multi RS system it cannot be told which device Dynamic ESS drives"
	}
	if sp := *opt.SelfConsumeGridSetpointW; math.Abs(sp) > selfConsumeSetpointToleranceW {
		return false, fmt.Sprintf("a selfconsume window holds the grid at the ESS grid setpoint of %.0f W, not at zero; set it within %.0f W of zero to use zero exchange",
			sp, selfConsumeSetpointToleranceW)
	}
	return true, ""
}

// topHoldPct is the state of charge from which a battery counts as full for
// the zero-exchange top-hold guard. battery.max_soc is 100 whenever zero
// exchange is in use (see zeroExchangeGate).
const topHoldPct = 100 - socHoldTolerance

// isTopHold reports whether a flagged step must not self-consume because the
// battery is, or is planned to be, full while idle or charging.
//
// A SELFCONSUME window drops the target, so a hold the optimiser planned at
// the top would be drained by the house, and a full battery cannot absorb a
// surplus anyway. The planned end is the optimiser's own state of charge when
// it published one, which also catches a hold that is entered slightly low. A
// discharge is never a top hold: it absorbs a surplus by discharging less.
func isTopHold(ps ProjectedStep, s mimirheim.Step, effective time.Duration, opt Options) bool {
	if ps.Intent != IntentIdle && ps.Intent != IntentCharge {
		return false
	}
	if ps.SocStart >= topHoldPct {
		return true
	}
	end, ok := s.PredictedSocPercent(opt.CapacityKWh)
	if !ok {
		end = ps.SocStart + socDelta(s.BatteryKW, effective, opt)
	}
	return end >= topHoldPct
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

// maxActiveReanchorPct bounds the re-anchor of the step in progress more
// tightly than reanchorLimit. Adopting the optimiser's end point there asks
// the controller to recover the difference within the time left, so the
// disagreement it may cover is kept to what whole-percent telemetry and the
// optimiser's own rounding produce.
const maxActiveReanchorPct = 2.0

// activeReanchor sets the target of the step in progress to the optimiser's
// predicted state of charge at the end of the step, when it has one and it
// is close to the measured projection. It returns the disagreement between
// the two, and whether there was a prediction to compare with.
//
// Without it the target of the step in progress is the measured state of
// charge plus the planned power for the time left. The time left shrinks
// every evaluation, so the target moves every minute whenever the battery
// does not track the plan exactly - and with a state of charge reported in
// whole percent it never does. Every move rewrites the active window, which
// means deactivating it first, and every later window chained from it. The
// optimiser's end point is constant for the whole solve, so the windows stay
// put while the battery tracks the plan within the bound.
//
// The price is a change of meaning: the controller is asked to reach the
// optimiser's end point, which may need more or less power than planned for
// the time left. That catch-up is capped by BatteryChargeLimit and
// BatteryDischargeLimit on the GX, and project records it in CatchUpKW once
// the target has been through the min/max rule. A
// prediction that would reverse the planned direction - charging in a step
// planned as a discharge, or the other way round - is not adopted.
func activeReanchor(ps *ProjectedStep, s mimirheim.Step, opt Options) (float64, bool) {
	predicted, ok := s.PredictedSocPercent(opt.CapacityKWh)
	if !ok || math.IsNaN(predicted) || math.IsInf(predicted, 0) {
		return 0, false
	}
	drift := math.Abs(predicted - ps.SocEnd)
	if drift > activeReanchorLimit(opt) {
		return drift, true
	}
	switch {
	case s.BatteryKW > 0 && predicted > ps.SocStart:
		return drift, true
	case s.BatteryKW < 0 && predicted < ps.SocStart:
		return drift, true
	}
	ps.SocEnd = predicted
	ps.Reanchored = true
	return drift, true
}

// activeReanchorLimit is how far the optimiser's end point for the step in
// progress may be from the measured projection and still be adopted.
func activeReanchorLimit(opt Options) float64 {
	return math.Min(reanchorLimit(opt), maxActiveReanchorPct)
}

// catchUpWarnMinRemaining is the time left in the step in progress below
// which an unreachable catch-up is not reported: in the last minutes any
// whole-percent gap needs more power than the battery has, and the next
// step's window takes over shortly anyway.
const catchUpWarnMinRemaining = 5 * time.Minute

// catchUpWarning reports a re-anchored step in progress whose end point
// needs more power than the battery may deliver in the time left. The
// controller then runs at its limit and ends the window short of the target;
// nothing else changes.
//
// The comparison is made the way the controller makes it. venus-dynamicess
// (update_chargerate) asks for (target - soc) x BatteryCapacity / time left
// as a battery-side, DC rate, and caps it at BatteryChargeLimit or
// BatteryDischargeLimit - the same numbers as battery.max_charge_kw and
// max_discharge_kw, which this executor writes there. CatchUpKW is the AC
// equivalent and stays what the plan reports; comparing it with the DC limit
// would warn about a charge the controller can still make and stay silent
// about a discharge it cannot.
func catchUpWarning(ps ProjectedStep, effective time.Duration, opt Options) (Warning, bool) {
	if !ps.Reanchored || effective < catchUpWarnMinRemaining || opt.CapacityKWh <= 0 {
		return Warning{}, false
	}
	dcKW := (ps.SocEnd - ps.SocStart) / 100 * opt.CapacityKWh / effective.Hours()
	limit := opt.Battery.MaxChargeKW
	if dcKW < 0 {
		limit = opt.Battery.MaxDischargeKW
	}
	if math.Abs(dcKW) <= limit+opt.Battery.PowerToleranceKW {
		return Warning{}, false
	}
	end := ps.Start.Add(ps.Duration).UTC().Format(time.RFC3339)
	return Warning{
		Key: "catch_up|" + end,
		Message: fmt.Sprintf("the window in progress needs %.1f kW at the battery to reach the optimiser's %.2f%% by %s, more than the %.1f kW allowed; it will end short of the target",
			math.Abs(dcKW), ps.SocEnd, end, limit),
	}, true
}

// catchUpKW converts a state of charge change over d into the average AC
// battery power it takes, positive when discharging (the BatteryKW sign).
func catchUpKW(deltaPct float64, d time.Duration, opt Options) float64 {
	hours := d.Hours()
	if hours <= 0 || opt.CapacityKWh <= 0 {
		return 0
	}
	dcKW := deltaPct / 100 * opt.CapacityKWh / hours
	if dcKW > 0 {
		// Charging: the AC side supplies more than the cells take in.
		if eff := opt.Battery.ChargeEfficiency; eff > 0 {
			return -dcKW / eff
		}
		return -dcKW
	}
	// Discharging: the AC side receives less than the cells give up.
	if eff := opt.Battery.DischargeEfficiency; eff > 0 {
		return -dcKW * eff
	}
	return -dcKW
}

// project walks the horizon, integrating the battery power into a state of
// charge trajectory and deciding the Victron window parameters per step.
//
// Steps that end at or before topOff, when it is set, are written as a charge
// to battery.max_soc and skip everything else; see topOffUntil.
func project(steps []mimirheim.Step, opt Options, zeroExchange bool, topOff *time.Time) ([]ProjectedStep, []Warning, error) {
	var warnings []Warning
	out := make([]ProjectedStep, 0, len(steps))

	soc := opt.StartSoc
	// Whether soc still follows the measured state of charge rather than a
	// state of charge the optimiser planned. See keepApart. A start taken
	// from the optimiser's own prediction is the plan already.
	measured := opt.StartSocSource != StartSocPredicted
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
		if !s.Start.After(opt.Now) {
			ps.InProgress = true
			effective = s.End().Sub(opt.Now)
			if effective <= 0 {
				continue
			}
		}

		if topOff != nil && !s.End().After(*topOff) {
			// topOffUntil has already established that this step idles or
			// charges and is neither a zero-exchange nor a care-hold step,
			// so none of the handling below applies to it. Its target is
			// fixed for the whole solve, which keeps the window from moving
			// between evaluations.
			ps.SocEnd = opt.Battery.MaxSoc
			ps.Intent = IntentCharge
			ps.TopOff = true
			ps.Strategy, ps.Restrictions, ps.AllowGridFeedIn = window(ps, s, opt)
			// Build normally replaces the marks of a plan with top-off by
			// those of the same plan without it; see
			// keepApartAsWithoutTopOff. This is what remains when that plan
			// cannot be projected: the tracking goes on as it would have
			// through the step top-off replaces - through a charge, and not
			// past an idle step that would have taken its prediction.
			if classify(s, opt) == IntentIdle {
				if predicted, ok := s.PredictedSocPercent(opt.CapacityKWh); ok && math.Abs(predicted-soc) <= reanchorLimit(opt) {
					measured = false
				}
			}
			soc = ps.SocEnd
			out = append(out, ps)
			continue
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

		// A step the optimiser flagged for zero exchange is decided here and
		// only here: it self-consumes, or it is declined and executes the plan
		// as a TARGETSOC window. See window.
		flagged := s.ZeroExchangeEnforced()
		if flagged {
			switch {
			case !zeroExchange:
				ps.ZeroExchangeDeclined = DeclinedGated
			case ps.InCareHold:
				ps.ZeroExchangeDeclined = DeclinedCareHold
			case isTopHold(ps, s, effective, opt):
				ps.ZeroExchangeDeclined = DeclinedTopHold
			default:
				ps.ZeroExchange = true
			}
		}

		drift, hasDrift := 0.0, false
		// Whether this idle step's target is the optimiser's prediction.
		taken := false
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
				drift, hasDrift = math.Abs(predicted-soc), true
				if drift <= reanchorLimit(opt) {
					ps.SocEnd = predicted
					taken = true
				}
			}
		} else {
			ps.SocEnd = soc + socDelta(s.BatteryKW, effective, opt)
			if ps.InProgress && !ps.ZeroExchange {
				// The window in progress has its own, tighter limit, so its
				// disagreement is reported here rather than with the idle
				// windows'.
				if d, ok := activeReanchor(&ps, s, opt); ok {
					if limit := activeReanchorLimit(opt); d > limit {
						warnings = append(warnings, Warning{
							Key: "active_drift|" + s.Start.UTC().Format(time.RFC3339),
							Message: fmt.Sprintf(
								"the optimiser's predicted state of charge at the end of the window in progress and this executor's projection disagree by %.2f%%, more than the %.1f%% allowed, so the window keeps the measured projection and its target moves as time passes; the battery is not following the plan",
								d, limit),
						})
					}
				}
			}
		}

		// State of charge feasibility.
		minSoc := opt.Battery.MinSoc - opt.Policy.SocTolerancePct
		maxSoc := opt.Battery.MaxSoc + opt.Policy.SocTolerancePct

		// A self-consuming battery stops where the hardware stops it: at the
		// ESS minimum on the way down, and at full on the way up. Only in the
		// direction of travel, though - a step that starts below the floor is
		// never lifted to it, because nothing in a SELFCONSUME window charges
		// the battery back up.
		//
		// If the step still leaves the allowed range, it is demoted and goes
		// through the normal rules as a TARGETSOC window. Clamping it upwards
		// as SELFCONSUME would project a recovery that would never happen.
		//
		// The physical projection is the planned power alone. An idle step's
		// re-anchoring to the optimiser's state of charge stands for a target
		// the controller drives towards; a SELFCONSUME window has none, so a
		// prediction above the measured value is a recovery nothing performs.
		if ps.ZeroExchange {
			end, saturated := ps.SocEnd, false
			if ps.Intent == IntentIdle {
				end = soc
			}
			if floor := math.Min(ps.SocStart, *opt.EssMinSoc); end < floor {
				end, saturated = floor, true
			}
			if end > 100 {
				end, saturated = 100, true
			}
			if end < minSoc || end > maxSoc {
				ps.ZeroExchange = false
				ps.ZeroExchangeDeclined = DeclinedDemoted
			} else {
				ps.SocEnd, ps.Saturated = end, saturated
			}
		}

		// Under zero exchange the measured state of charge leaves the
		// optimiser's prediction by design, so those steps say nothing about
		// whether the two models agree.
		if hasDrift && !ps.ZeroExchange && drift > worstDrift {
			worstDrift, worstDriftAt = drift, s.Start
		}

		if ps.SocEnd < minSoc || ps.SocEnd > maxSoc {
			if !opt.Policy.ClampSoc {
				return nil, warnings, fmt.Errorf(
					"step at %s would take the battery to %.2f%%, outside the allowed %.1f%%..%.1f%% (tolerance %.1f%%); set policy.clamp_soc to clamp instead",
					s.Start.UTC().Format(time.RFC3339), ps.SocEnd, opt.Battery.MinSoc, opt.Battery.MaxSoc, opt.Policy.SocTolerancePct)
			}
			clamped := math.Min(math.Max(ps.SocEnd, opt.Battery.MinSoc), opt.Battery.MaxSoc)
			at := s.Start.UTC().Format(time.RFC3339)
			// Clamped up and clamped down are different conditions.
			side := "max"
			if ps.SocEnd < minSoc {
				side = "min"
			}
			warnings = append(warnings, Warning{
				Key:     "clamped|" + side + "|" + at,
				Message: fmt.Sprintf("clamped target soc at %s from %.2f%% to %.2f%%", at, ps.SocEnd, clamped),
			})
			ps.SocEnd = clamped
			ps.Clamped = true
		}
		// Never write a target outside the physical range.
		ps.SocEnd = math.Min(math.Max(ps.SocEnd, 0), 100)

		// The catch-up is what it takes to reach the target that is
		// actually written, so it is computed after every clamp.
		if ps.Reanchored {
			ps.CatchUpKW = catchUpKW(ps.SocEnd-ps.SocStart, effective, opt)
			if w, ok := catchUpWarning(ps, effective, opt); ok {
				warnings = append(warnings, w)
			}
		}

		ps.Strategy, ps.Restrictions, ps.AllowGridFeedIn = window(ps, s, opt)

		// A hold whose prediction is not taken keeps the measured projection
		// as its target, which is flat by construction, so it is not kept
		// apart and a run of them merges into one window. The first hold
		// that takes its prediction is, and from there the projection
		// follows the plan.
		//
		// A flagged step declined because of where the measured state of
		// charge is - at the top, or out of range when self-consuming - is
		// a SELFCONSUME window on the next reading, so it neither counts as
		// one nor ends the tracking: the hold behind it is kept apart either
		// way. A hold at the top that the optimiser itself planned is
		// declined on every reading and is an ordinary planned hold.
		declinedOnMeasurement := ps.ZeroExchangeDeclined == DeclinedDemoted
		if ps.ZeroExchangeDeclined == DeclinedTopHold {
			predicted, ok := s.PredictedSocPercent(opt.CapacityKWh)
			declinedOnMeasurement = !ok || predicted < topHoldPct
		}
		if measured && !declinedOnMeasurement && keepApart(ps, s, opt) && (ps.Intent != IntentIdle || taken) {
			ps.apart = true
			if ps.Intent == IntentIdle {
				measured = false
			}
		}
		soc = ps.SocEnd
		out = append(out, ps)
	}
	if limit := reanchorLimit(opt); worstDrift > limit {
		// The worst step moves as the horizon advances, so the key is the
		// condition alone.
		warnings = append(warnings, Warning{
			Key: "drift",
			Message: fmt.Sprintf(
				"the optimiser's predicted state of charge and this executor's projection disagree by %.2f%% at %s, more than the %.1f%% allowed, so idle windows keep the measured projection; check that victron.battery_capacity_kwh matches the capacity the optimiser models and that the efficiencies agree",
				worstDrift, worstDriftAt.UTC().Format(time.RFC3339), limit),
		})
	}
	return out, warnings, nil
}

// Where Options.StartSoc came from. Top-off acts only on a measured value.
const (
	// StartSocMeasured is the state of charge the GX reports.
	StartSocMeasured = "dbus:actual"
	// StartSocOperator is a value the operator passed to print-plan or
	// dry-run on the command line.
	StartSocOperator = "flag:--soc"
	// StartSocPredicted is the optimiser's own prediction, used when the GX
	// value is unavailable.
	StartSocPredicted = "schedule:predicted"
)

// plannedFullTolerancePct is how far below battery.max_soc the optimiser's
// own predicted state of charge may be and still count as a planned arrival
// at full. It absorbs the kWh-to-percent conversion, nothing more: a plan
// that parks the battery at 99.9% did not ask for 100%.
const plannedFullTolerancePct = 0.01

// topOffUntil decides whether policy.top_off applies to this schedule, and
// returns the end of the step at which the optimiser plans to arrive at
// battery.max_soc, or nil. Every step that ends at or before it is written as
// a charge to battery.max_soc. See config.TopOff for why.
//
// It is decided on the schedule itself, before the projection, for three
// reasons. The arrival must be the optimiser's intent - its own predicted
// state of charge - not a projection that a clamp or a tolerance happened to
// push near the top. Early charging moves the measured state of charge away
// from what the optimiser predicted for the steps in between, and the
// projection must not reject or re-anchor steps that are about to be
// rewritten anyway. And the flags that rule a step out - zero exchange, a care
// hold - are the optimiser's, whatever this executor later does with them.
//
// It applies only when:
//
//   - the starting state of charge is measured (or given by the operator),
//     never the optimiser's own prediction standing in for a GX read;
//   - that value is at or above top_off.from_soc;
//   - the optimiser's predicted state of charge reaches battery.max_soc at
//     the end of a step that ends within top_off.lookahead;
//   - every step up to and including that one idles or charges, carries a
//     prediction, and is neither flagged for zero exchange nor part of a care
//     hold;
//   - and something along the way is below full - the measured value, or a
//     prediction before the arrival - or the arrival step itself still
//     charges.
//
// The last condition covers a battery that is already full, which is not a
// reason to stop. When a shunt syncs to 100% ahead of the plan, the steps
// still predicted below full would otherwise be written at their old targets
// and the controller would discharge back down to them, only for top-off to
// restore 100% as soon as the measured value dipped. Holding at full until
// the planned arrival keeps the target where the plan is headed anyway.
//
// So the executor never decides to fill the battery; it only refuses to stop
// and start on the way to a full battery the plan asked for.
func topOffUntil(steps []mimirheim.Step, opt Options) *time.Time {
	cfg := opt.Policy.TopOff
	if !cfg.Enabled || opt.CapacityKWh <= 0 {
		return nil
	}
	if opt.StartSocSource != StartSocMeasured && opt.StartSocSource != StartSocOperator {
		return nil
	}
	full := opt.Battery.MaxSoc
	if opt.StartSoc < cfg.FromSoc {
		return nil
	}
	horizon := opt.Now.Add(cfg.Lookahead.D())
	belowFull := opt.StartSoc < full-plannedFullTolerancePct
	for _, s := range steps {
		if s.End().After(horizon) {
			return nil
		}
		intent := classify(s, opt)
		if intent != IntentIdle && intent != IntentCharge {
			return nil
		}
		if s.ZeroExchangeEnforced() || s.CareTargetKWh != nil {
			return nil
		}
		predicted, ok := s.PredictedSocPercent(opt.CapacityKWh)
		if !ok || math.IsNaN(predicted) || math.IsInf(predicted, 0) {
			return nil
		}
		if predicted >= full-plannedFullTolerancePct {
			// A full battery entering a planned charge is covered too:
			// integrated from a measured 100%, the rest of that charge
			// would project past the maximum and could reject the plan.
			if !belowFull && intent != IntentCharge {
				return nil
			}
			end := s.End()
			return &end
		}
		belowFull = true
	}
	return nil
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
//
// A step the optimiser made the battery the zero-exchange enforcer for is
// decided before any of that, by project:
//
//   - ZeroExchange: a SELFCONSUME window. The ESS loop then holds the grid at
//     its setpoint and the battery absorbs whatever the forecast got wrong.
//     The flag outranks the intent: the intent is classified with this
//     executor's idle threshold, the flag with the optimiser's own exchange
//     epsilon, so a few tens of watts can make a flagged step look like an
//     export. Feed-in follows default_allow_grid_feed_in rather than the
//     step's tiny planned export, and the restrictions are the policy's own.
//     A Multi RS ignores the restrictions in SELFCONSUME (dynamicess.py,
//     MultiRsDevice.self_consume); they are written for other devices.
//   - ZeroExchangeDeclined: TARGETSOC, always. A flagged step was meant to be
//     enforced; when it is not, it executes the plan exactly, and
//     idle_strategy is not consulted.
func window(ps ProjectedStep, s mimirheim.Step, opt Options) (victron.Strategy, victron.Restrictions, bool) {
	restrictions := victron.RestrictNone
	if !opt.Policy.AllowGridCharge {
		restrictions |= victron.RestrictGridToBat
	}
	if !opt.Policy.AllowBatteryExport {
		restrictions |= victron.RestrictBatToGrid
	}
	if ps.ZeroExchange {
		return victron.StrategySelfConsume, restrictions, opt.Policy.DefaultAllowGridFeedIn
	}
	declined := ps.ZeroExchangeDeclined != ""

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
		if opt.Policy.IdleStrategy == "selfconsume" && !declined {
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

// keepApartAsWithoutTopOff marks the steps of a projection with top-off
// applied apart exactly where the same plan without top-off marks them.
//
// Whether top-off applies follows the measured state of charge, at from_soc,
// and it rewrites the whole climb. The targets of the climb change with it
// anyway; the window boundaries must not, or every slot after the climb
// moves one index. Deciding them on the plan without top-off makes them the
// same on both sides of from_soc. If that projection cannot be built - top-off
// exists partly because a climb integrated from a measured full battery can
// project past the maximum - the top-off projection keeps its own marks.
func keepApartAsWithoutTopOff(projected []ProjectedStep, steps []mimirheim.Step, opt Options, zeroExchange bool) {
	plain, _, err := project(steps, opt, zeroExchange, nil)
	if err != nil {
		return
	}
	apart := make(map[time.Time]bool, len(plain))
	for _, ps := range plain {
		apart[ps.Start] = ps.apart
	}
	for i := range projected {
		projected[i].apart = apart[projected[i].Start]
	}
}

// keepApart reports whether a step is one pack must write as a window of its
// own while the projection it starts from still follows the measured state
// of charge: a TARGETSOC step the optimiser published a predicted state of
// charge for, that holds or is in progress. project asks only until the
// first hold that takes its prediction as its target, so at most the step in
// progress and that hold are kept apart. A hold whose prediction is not taken
// keeps the measured projection as its target, which is flat by construction,
// so it is not kept apart and a run of them merges into one window.
//
// Until a hold takes its target from the optimiser, every target is the
// measured state of charge carried forward - through the step in progress,
// zero-exchange windows, idle steps without a prediction, powered steps - so
// whether pack merges the first planned hold into the window behind it would
// follow the measurement: flat or not, inside the drift tolerance or not,
// dwelling or climbing. For the step in progress it is also whether its own
// prediction is taken, which decides what the hold after it starts from. The
// measured state of charge flickers by a hundredth of a percent between
// evaluations, and the optimiser's prediction is often the very float32
// reading it was solved from, so the exact flatness test flipped once a
// minute. Each flip merged the step into the hold or split it off again,
// which changed the number of windows and shifted every later slot index, so
// the GX was rewritten in full every minute.
//
// Kept apart, the window boundaries are a function of the plan alone, and the
// step's target is reached by the end of the step, so an arrival is never
// stretched across the window behind it. The price is a slot or two. The
// window behind one is merged on its own first step's power, as the window
// behind a re-anchored step always was, so the run behind the step in
// progress is cut the same way whether or not that step took its prediction. Holds
// without a prediction are not affected: their target is the projection
// itself, so they are flat by construction and merge the same way whatever
// the measurement. Powered steps that have not started merge on power alone.
//
// Six things stay measurement-dependent, all thresholds on a measurement
// rather than an equality the plan builds in. One is the re-anchor limit: a
// disagreement that large is reported as drift, the targets behind it move by
// up to the limit on either side, and the windows after it can be cut
// differently too. Another is a threshold a powered step's integrated
// projection crosses, such as the care target: the state of charge there is a
// genuine forecast, and a different forecast is allowed a different window.
// Another is top-off, which engages at from_soc on the measured state of
// charge and rewrites the whole climb; Build keeps the marks of the plan
// without it, but top-off merges the climb on its own terms. Another is
// clamp_soc: a step whose projection leaves the allowed range by
// more than the tolerance is clamped back into it, which turns a flat step
// into a recovery with its own deadline. The last two are the guards on a
// flagged step - the top hold, and the
// demotion of a step that would self-consume below the allowed range: on one
// side of them the step is TARGETSOC and on the other SELFCONSUME, which
// changes the window itself. Keeping such a step apart would instead leave a
// SELFCONSUME window whose target, which the controller ignores, moves every
// evaluation.
func keepApart(ps ProjectedStep, s mimirheim.Step, opt Options) bool {
	predicted, ok := s.PredictedSocPercent(opt.CapacityKWh)
	if !ok || math.IsNaN(predicted) || math.IsInf(predicted, 0) {
		return false
	}
	return (holdsItsSoc(ps) || ps.InProgress) &&
		ps.Strategy == victron.StrategyTargetSoc && !ps.ZeroExchange && !ps.TopOff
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
//
// Zero-exchange windows are the exception to all of that. In a SELFCONSUME
// window the controller uses neither the power, nor the intent, nor the
// target, so neighbouring zero-exchange steps merge whatever their power,
// as long as the restrictions and feed-in agree. That keeps a long stretch of
// varying planned power from spending one slot per step.
//
// The last return value counts the written windows that are zero-exchange
// windows.
func pack(steps []ProjectedStep, maxSlots int, powerTolerance float64) ([]victron.Slot, int, []Warning, int) {
	var warnings []Warning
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
		zero       bool
		reanchored bool
		topOff     bool
		standalone bool
		apart      bool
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
			sameShape = sameShape && g.zero == s.ZeroExchange
			// The re-anchored step in progress asks for its own end point by
			// its own end. Merged with the next step, the controller would
			// spread the catch-up over the longer window instead. A step
			// keepApart marked is a window of its own for the reasons given
			// there.
			forced := g.reanchored || s.Reanchored || g.apart || s.apart
			// A top-off window charges at the gap divided by the time left
			// in the window, so the step in progress keeps its own short
			// window: merged into a long one, the rate would be a trickle
			// even when the battery could take more.
			if g.topOff != s.TopOff || g.standalone || (s.TopOff && s.InProgress) {
				sameShape = false
			}
			contiguous := !s.Start.After(g.end)
			samePower := math.Abs(g.power-s.BatteryKW) <= powerTolerance
			if g.zero && s.ZeroExchange {
				sameShape = g.strategy == s.Strategy && g.restrict == s.Restrictions && g.feedIn == s.AllowGridFeedIn
				samePower = true
			}
			// Top-off steps all ask for full and nothing else, so their
			// planned power and hold shape no longer matter.
			if g.topOff && s.TopOff && !g.standalone && !s.InProgress {
				sameShape = g.strategy == s.Strategy && g.restrict == s.Restrictions && g.feedIn == s.AllowGridFeedIn
				samePower = true
			}
			// The window behind a forced boundary is merged on its own first
			// step's power, as the window behind a re-anchored step always
			// was, so the run behind it is cut the same way whether or not
			// the step in front of it took its prediction.
			if sameShape && contiguous && samePower && !forced {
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
			socStart: s.SocStart, steps: 1, zero: s.ZeroExchange,
			reanchored: s.Reanchored,
			topOff:     s.TopOff, standalone: s.TopOff && s.InProgress,
			apart: s.apart,
		})
	}

	truncated := 0
	if len(groups) > maxSlots {
		for _, g := range groups[maxSlots:] {
			truncated += g.steps
		}
		warnings = append(warnings, Warning{
			Key: "truncated",
			Message: fmt.Sprintf(
				"schedule needs %d windows but only %d slots are available; %d steps beyond %s were dropped and will be written on a later cycle",
				len(groups), maxSlots, truncated, groups[maxSlots].start.UTC().Format(time.RFC3339)),
		})
		groups = groups[:maxSlots]
	}

	zeroSlots := 0
	slots := make([]victron.Slot, 0, len(groups))
	for _, g := range groups {
		if g.zero {
			zeroSlots++
		}
		target := g.target
		if target < minWritableTargetSoc {
			// venus-dynamicess treats TargetSoc <= 0 as "not set" and falls
			// back to the legacy /Soc value, so a zero target can never be
			// written.
			at := g.start.UTC().Format(time.RFC3339)
			warnings = append(warnings, Warning{
				Key:     "raised|" + at,
				Message: fmt.Sprintf("raised target soc of the window at %s from %.2f%% to %.2f%%", at, target, minWritableTargetSoc),
			})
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
	return slots, truncated, warnings, zeroSlots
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
