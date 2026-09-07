// Package policy holds the household rules: which schedules may be executed
// at all, and when the battery must be taken to a full charge.
//
// Nothing in this package writes anything. It answers two questions:
// "is this schedule trustworthy?" and "does a full charge have to be injected
// right now?".
package policy

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/nberlee/mimirheim-victron-executor/internal/config"
	"github.com/nberlee/mimirheim-victron-executor/internal/mimirheim"
)

// Rejection is a validation failure with a stable, machine-readable reason.
// The reason ends up in the state file and on the HTTP endpoint, so it must
// stay comparable across releases.
type Rejection struct {
	Reason string
	Detail string
}

func (r *Rejection) Error() string { return r.Reason + ": " + r.Detail }

// Rejection reasons.
const (
	ReasonSolveStatus      = "solve_status_not_accepted"
	ReasonNoSolveTime      = "solve_time_missing"
	ReasonStale            = "schedule_stale"
	ReasonFuture           = "schedule_in_the_future"
	ReasonNoSteps          = "schedule_empty"
	ReasonNoFutureSteps    = "schedule_exhausted"
	ReasonShortHorizon     = "horizon_too_short"
	ReasonNotMonotonic     = "steps_not_monotonic"
	ReasonBadDuration      = "step_duration_invalid"
	ReasonPowerLimit       = "battery_power_exceeds_limit"
	ReasonGridChargeDenied = "grid_charge_not_allowed"
	ReasonExportDenied     = "battery_export_not_allowed"

	// Reasons the service reports for failures outside Validate.
	ReasonNoSchedule  = "no_schedule_received"
	ReasonUnparsable  = "schedule_unparsable"
	ReasonNoAnchor    = "schedule_has_no_time_anchor"
	ReasonAnchorMatch = "time_anchor_does_not_match"
	ReasonNoSoc       = "starting_soc_unavailable"
	ReasonConversion  = "conversion_failed"
	ReasonWriteFailed = "write_failed"
	// ReasonWriteUnaccounted is the state file saying that an earlier write
	// was begun and never accounted for, so what the GX is executing is
	// unknown regardless of how fresh the recorded plan looks.
	ReasonWriteUnaccounted = "write_unaccounted_for"
	// ReasonSolveAlreadyPartial is this same schedule having already failed
	// part way through a write. Retrying it at once is what flaps the mode.
	ReasonSolveAlreadyPartial = "solve_already_partially_written"
)

// Reject builds a rejection with a stable reason. It is exported so that the
// service can report its own failures with the same vocabulary.
func Reject(reason, format string, args ...any) error {
	return reject(reason, format, args...)
}

func reject(reason, format string, args ...any) error {
	return &Rejection{Reason: reason, Detail: fmt.Sprintf(format, args...)}
}

// DetailOf returns the human-readable part of a validation error, without the
// reason prefix, so that a log line can carry the two separately.
func DetailOf(err error) string {
	var r *Rejection
	if errors.As(err, &r) {
		return r.Detail
	}
	if err == nil {
		return ""
	}
	return err.Error()
}

// ReasonOf returns the stable reason of a validation error, or "invalid" for
// anything else.
func ReasonOf(err error) string {
	var r *Rejection
	if errors.As(err, &r) {
		return r.Reason
	}
	if err == nil {
		return ""
	}
	return "invalid"
}

// Validate checks a parsed schedule against the configured policy.
//
// A retained MQTT message is never trusted: the checks below are what stands
// between an hours-old optimiser result and the battery.
func Validate(sch mimirheim.Schedule, cfg config.Config, now time.Time) error {
	var errs []error

	// The optimiser's own verdict.
	if !statusAccepted(sch.SolveStatus, cfg.Policy.AcceptedSolveStatuses) {
		errs = append(errs, reject(ReasonSolveStatus, "solve_status %q is not in %v",
			sch.SolveStatus, cfg.Policy.AcceptedSolveStatuses))
	}

	// Freshness.
	switch {
	case sch.SolveTime.IsZero():
		errs = append(errs, reject(ReasonNoSolveTime, "the schedule carries no solve time and none could be derived"))
	default:
		age := now.Sub(sch.SolveTime)
		if age > cfg.Policy.StaleAfter.D() {
			errs = append(errs, reject(ReasonStale, "solved %s ago at %s, which is older than %s",
				age.Round(time.Second), sch.SolveTime.UTC().Format(time.RFC3339), cfg.Policy.StaleAfter))
		}
		if -age > cfg.Policy.ScheduleTimeTolerance.D() {
			errs = append(errs, reject(ReasonFuture, "solve time %s is %s in the future; check the clocks",
				sch.SolveTime.UTC().Format(time.RFC3339), (-age).Round(time.Second)))
		}
	}

	if len(sch.Steps) == 0 {
		errs = append(errs, reject(ReasonNoSteps, "the schedule has no steps"))
		return errors.Join(errs...)
	}

	// Shape of the horizon.
	var lastEnd time.Time
	for i, s := range sch.Steps {
		if s.Duration <= 0 {
			errs = append(errs, reject(ReasonBadDuration, "step %d at %s has duration %s",
				i, s.Start.UTC().Format(time.RFC3339), s.Duration))
			continue
		}
		if s.Start.IsZero() {
			errs = append(errs, reject(ReasonNotMonotonic, "step %d has no start time", i))
			continue
		}
		if i > 0 && s.Start.Before(lastEnd) {
			errs = append(errs, reject(ReasonNotMonotonic, "step %d starts at %s, before step %d ends at %s",
				i, s.Start.UTC().Format(time.RFC3339), i-1, lastEnd.UTC().Format(time.RFC3339)))
		}
		lastEnd = s.End()
	}

	horizonEnd := sch.Horizon()
	if !horizonEnd.After(now) {
		errs = append(errs, reject(ReasonNoFutureSteps, "the last step ended at %s",
			horizonEnd.UTC().Format(time.RFC3339)))
	} else if horizonEnd.Sub(now) < cfg.Policy.MinScheduleHorizon.D() {
		errs = append(errs, reject(ReasonShortHorizon, "the schedule reaches only %s ahead, less than %s",
			horizonEnd.Sub(now).Round(time.Minute), cfg.Policy.MinScheduleHorizon))
	}
	if first := sch.FirstStart(); !first.IsZero() && first.Sub(now) > cfg.Policy.ScheduleTimeTolerance.D() {
		errs = append(errs, reject(ReasonFuture, "the first step starts at %s, %s from now, more than the %s tolerance",
			first.UTC().Format(time.RFC3339), first.Sub(now).Round(time.Second), cfg.Policy.ScheduleTimeTolerance))
	}

	// Power and intent, for the part of the horizon that is still ahead.
	tol := cfg.Battery.PowerToleranceKW
	dead := cfg.Policy.IdleThresholdKW
	for i, s := range sch.Steps {
		if !s.End().After(now) {
			continue
		}
		if s.BatteryKW < 0 && -s.BatteryKW > cfg.Battery.MaxChargeKW+tol {
			errs = append(errs, reject(ReasonPowerLimit, "step %d at %s charges at %.3f kW, above the %.3f kW limit",
				i, s.Start.UTC().Format(time.RFC3339), -s.BatteryKW, cfg.Battery.MaxChargeKW))
		}
		if s.BatteryKW > 0 && s.BatteryKW > cfg.Battery.MaxDischargeKW+tol {
			errs = append(errs, reject(ReasonPowerLimit, "step %d at %s discharges at %.3f kW, above the %.3f kW limit",
				i, s.Start.UTC().Format(time.RFC3339), s.BatteryKW, cfg.Battery.MaxDischargeKW))
		}
		if !cfg.Policy.AllowGridCharge {
			if g := s.GridChargeKW(); g > math.Max(dead, tol) {
				errs = append(errs, reject(ReasonGridChargeDenied,
					"step %d at %s charges %.3f kW from the grid while policy.allow_grid_charge is false",
					i, s.Start.UTC().Format(time.RFC3339), g))
			}
		}
		if !cfg.Policy.AllowBatteryExport {
			if e := s.BatteryExportKW(); e > math.Max(dead, tol) {
				errs = append(errs, reject(ReasonExportDenied,
					"step %d at %s exports %.3f kW from the battery while policy.allow_battery_export is false",
					i, s.Start.UTC().Format(time.RFC3339), e))
			}
		}
	}

	return errors.Join(errs...)
}

// statusAccepted compares the optimiser verdict case-insensitively.
func statusAccepted(status string, accepted []string) bool {
	if status == "" {
		return false
	}
	for _, a := range accepted {
		if strings.EqualFold(status, a) {
			return true
		}
	}
	return false
}
