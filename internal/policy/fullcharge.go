package policy

import (
	"fmt"
	"math"
	"time"

	"github.com/nberlee/mimirheim-victron-executor/internal/config"
	"github.com/nberlee/mimirheim-victron-executor/internal/mimirheim"
	"github.com/nberlee/mimirheim-victron-executor/internal/scheduler"
	"github.com/nberlee/mimirheim-victron-executor/internal/state"
)

// FullChargeDecision is the outcome of the periodic full-charge policy.
type FullChargeDecision struct {
	// Window is the window to inject, or nil when nothing is due.
	Window *scheduler.FullChargeWindow
	// Due reports whether a full charge is currently due.
	Due bool
	// Running reports whether one was already in progress.
	Running bool
	// Abandon reports that a running attempt has been given up. The caller
	// records that in the state file.
	Abandon bool
	// Complete reports that a running attempt has served its hold. No window
	// is injected any more and the caller clears the attempt.
	Complete bool
	// Reason explains the decision in one line, for the logs and /state.
	Reason string
	// NextDue is when the next full charge becomes due, when known.
	NextDue time.Time
}

// DecideFullCharge decides whether a full charge has to be injected into the
// schedule, and where.
//
// BatteryLife may be switched off on this system, in which case nothing else
// in the stack ever takes the battery to 100% and the BMS loses its
// calibration. This policy is the replacement for it.
func DecideFullCharge(cfg config.Config, st state.State, sch mimirheim.Schedule, now time.Time, actualSoc float64, socKnown bool) FullChargeDecision {
	fc := cfg.Policy.FullCharge
	if !fc.Enabled {
		return FullChargeDecision{Reason: "full-charge policy disabled"}
	}

	// A running full charge keeps its original start time: the injected
	// window must not slide forward on every re-evaluation, or the hold
	// would never complete.
	if st.FullChargeInProgressSince != nil {
		started := st.FullChargeInProgressSince.UTC()

		// The hold is over: stop injecting the window. This has to be decided
		// here, before the schedule is converted, or the cycle that ends the
		// hold would still write a fresh window that holds the battery at the
		// target for the whole remaining horizon.
		if st.FullChargeSocReached != nil && now.Sub(st.FullChargeSocReached.UTC()) >= fc.HoldDuration.D() {
			return FullChargeDecision{
				Complete: true,
				Reason: fmt.Sprintf("full charge complete: held the target since %s for %s",
					st.FullChargeSocReached.UTC().Format(time.RFC3339), fc.HoldDuration),
			}
		}

		// Give the attempt the time a full charge from the bottom of the
		// window would take, plus the hold and a generous margin.
		maxRun := fc.HoldDuration.D() + estimateChargeDuration(cfg, fc.TargetSoc-cfg.Battery.MinSoc) + 6*time.Hour
		if now.Sub(started) <= maxRun {
			window := &scheduler.FullChargeWindow{
				Start:           started,
				HoldDuration:    fc.HoldDuration.D(),
				TargetSoc:       fc.TargetSoc,
				AllowGridCharge: fc.AllowGridCharge,
				Reason:          "in progress",
			}
			return FullChargeDecision{
				Due:     true,
				Running: true,
				Reason:  fmt.Sprintf("full charge in progress since %s", started.Format(time.RFC3339)),
				Window:  window,
			}
		}
		// It ran far too long. If the battery did reach the threshold in the
		// meantime, that is a success and not a failure: the executor may
		// simply not have been running when it happened.
		if socKnown && actualSoc >= fc.SuccessSoc {
			return FullChargeDecision{
				Due: true,
				Reason: fmt.Sprintf("the attempt started at %s is overdue, but the battery is at %.1f%% (>= %.1f%%)",
					started.Format(time.RFC3339), actualSoc, fc.SuccessSoc),
			}
		}
		// Give up on this attempt. The caller records the moment so the retry
		// is throttled instead of looping.
		return FullChargeDecision{
			Abandon: true,
			Reason: fmt.Sprintf("abandoning the full charge started at %s: it exceeded %s without reaching %.1f%%",
				started.Format(time.RFC3339), maxRun, fc.SuccessSoc),
		}
	}

	// An attempt that was given up is not retried straight away.
	if st.FullChargeLastAbandoned != nil && !st.FullChargeForced {
		retryAfter := st.FullChargeLastAbandoned.UTC().Add(abandonRetryDelay(fc.Interval.D()))
		if now.Before(retryAfter) {
			return FullChargeDecision{
				Reason: fmt.Sprintf("the previous attempt was given up at %s; not retrying before %s",
					st.FullChargeLastAbandoned.UTC().Format(time.RFC3339), retryAfter.Format(time.RFC3339)),
				NextDue: retryAfter,
			}
		}
	}

	forced := st.FullChargeForced
	var nextDue time.Time
	if st.LastFullChargeSuccess != nil {
		nextDue = st.LastFullChargeSuccess.UTC().Add(fc.Interval.D())
	}
	switch {
	case forced:
		// An operator asked for it.
	case st.LastFullChargeSuccess == nil:
		// Never calibrated as far as this executor knows.
	case now.Before(nextDue):
		return FullChargeDecision{
			Reason:  fmt.Sprintf("not due: last full charge %s, next due %s", st.LastFullChargeSuccess.UTC().Format(time.RFC3339), nextDue.Format(time.RFC3339)),
			NextDue: nextDue,
		}
	}

	// Already at or above the success threshold? Then there is nothing to do
	// and the calibration can be recorded straight away by the caller.
	if socKnown && actualSoc >= fc.SuccessSoc {
		return FullChargeDecision{
			Due:     true,
			Reason:  fmt.Sprintf("due, and the battery is already at %.1f%% (>= %.1f%%)", actualSoc, fc.SuccessSoc),
			NextDue: nextDue,
		}
	}

	soc := actualSoc
	if !socKnown {
		soc = cfg.Battery.MinSoc
	}
	need := estimateChargeDuration(cfg, math.Max(0, fc.TargetSoc-soc))
	window := &scheduler.FullChargeWindow{
		Start:           now,
		HoldDuration:    fc.HoldDuration.D(),
		TargetSoc:       fc.TargetSoc,
		AllowGridCharge: fc.AllowGridCharge,
		Reason:          "as soon as possible",
	}
	reason := "due: starting as soon as possible"
	if forced {
		reason = "forced over HTTP: starting as soon as possible"
	}

	if fc.PreferCheapestWindow {
		latest := now.Add(fc.MaxDelayAfterDue.D())
		if !nextDue.IsZero() {
			latest = nextDue.Add(fc.MaxDelayAfterDue.D())
		}
		if latest.Before(now) {
			latest = now
		}
		start, ok, why := cheapestWindowStart(sch, now, latest, need+fc.HoldDuration.D())
		switch {
		case ok:
			window.Start = start
			window.Reason = "cheapest window"
			reason = fmt.Sprintf("due: cheapest window starts at %s (%s of charging plus %s hold)",
				start.UTC().Format(time.RFC3339), need.Round(time.Minute), fc.HoldDuration)
		default:
			reason = "due: " + why + "; starting as soon as possible"
		}
	}

	return FullChargeDecision{Due: true, Window: window, Reason: reason, NextDue: nextDue}
}

// abandonRetryDelay is how long an abandoned full charge is left alone. A
// quarter of the interval retries often enough to catch a transient problem
// and rarely enough not to fight the optimiser permanently.
func abandonRetryDelay(interval time.Duration) time.Duration {
	const minimum = 6 * time.Hour
	d := interval / 4
	if d < minimum {
		return minimum
	}
	return d
}

// estimateChargeDuration returns how long it takes to raise the state of
// charge by socDelta percent at the configured maximum charge power.
func estimateChargeDuration(cfg config.Config, socDelta float64) time.Duration {
	if socDelta <= 0 || cfg.Battery.MaxChargeKW <= 0 || cfg.Victron.BatteryCapacityKWh <= 0 {
		return 0
	}
	kwh := socDelta / 100 * cfg.Victron.BatteryCapacityKWh
	hours := kwh / (cfg.Battery.MaxChargeKW * cfg.Battery.ChargeEfficiency)
	return time.Duration(hours * float64(time.Hour))
}

// cheapestWindowStart finds the start of the cheapest contiguous stretch of
// the schedule that is long enough for the full charge.
//
// Mimirheim's schedule payload carries no prices of its own, so this only
// works when the price topic has been configured and its data attached to the
// schedule. Without prices the caller falls back to charging immediately,
// which is the safe choice: a late calibration is worse than an expensive one.
func cheapestWindowStart(sch mimirheim.Schedule, earliest, latest time.Time, length time.Duration) (time.Time, bool, string) {
	if length <= 0 {
		return earliest, true, ""
	}
	if !sch.HasPrices() {
		return time.Time{}, false, "the schedule carries no import prices"
	}
	candidates := 0
	best := time.Time{}
	bestCost := math.Inf(1)
	for i, s := range sch.Steps {
		if s.Start.Before(earliest) || s.Start.After(latest) {
			continue
		}
		end := s.Start.Add(length)
		if end.After(sch.Horizon()) {
			continue
		}
		cost, ok := meanPrice(sch.Steps[i:], s.Start, end)
		if !ok {
			continue
		}
		candidates++
		if cost < bestCost {
			bestCost = cost
			best = s.Start
		}
	}
	if candidates == 0 {
		return time.Time{}, false, fmt.Sprintf("no window of %s fits between %s and the end of the horizon",
			length.Round(time.Minute), earliest.UTC().Format(time.RFC3339))
	}
	return best, true, ""
}

// meanPrice returns the energy-weighted mean import price between from and to.
func meanPrice(steps []mimirheim.Step, from, to time.Time) (float64, bool) {
	var weighted, total float64
	for _, s := range steps {
		if !s.End().After(from) {
			continue
		}
		if !s.Start.Before(to) {
			break
		}
		if s.PriceImport == nil {
			return 0, false
		}
		overlapStart := s.Start
		if overlapStart.Before(from) {
			overlapStart = from
		}
		overlapEnd := s.End()
		if overlapEnd.After(to) {
			overlapEnd = to
		}
		h := overlapEnd.Sub(overlapStart).Hours()
		if h <= 0 {
			continue
		}
		weighted += *s.PriceImport * h
		total += h
	}
	if total <= 0 {
		return 0, false
	}
	// The window must be fully covered by priced steps.
	if total < to.Sub(from).Hours()-1e-6 {
		return 0, false
	}
	return weighted / total, true
}
