// Package service wires everything together: it caches the Mimirheim topics,
// decides on every cycle whether a trustworthy schedule is available, and
// either applies it or falls back to a safe state.
package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/nberlee/mimirheim-victron-executor/internal/config"
	"github.com/nberlee/mimirheim-victron-executor/internal/mimirheim"
	"github.com/nberlee/mimirheim-victron-executor/internal/mqttclient"
	"github.com/nberlee/mimirheim-victron-executor/internal/policy"
	"github.com/nberlee/mimirheim-victron-executor/internal/scheduler"
	"github.com/nberlee/mimirheim-victron-executor/internal/state"
	"github.com/nberlee/mimirheim-victron-executor/internal/version"
	"github.com/nberlee/mimirheim-victron-executor/internal/victron"
)

// Startup timing. Both are short on purpose: they only exist to avoid a
// pointless mode flap between the subscription and the first retained
// payload, and must never delay the fail-safe by anything noticeable.
const (
	startupGrace        = 5 * time.Second
	retainedSettleDelay = 500 * time.Millisecond
	// evaluateTimeout bounds a whole cycle, including the D-Bus reads that
	// happen before the write burst. Without it a call that never answers
	// would hold the apply lock, and with it the HTTP override, for as long
	// as the process lives, and no later cycle would ever run the fail-safe.
	evaluateTimeout = time.Minute
	// applyTimeout bounds the write burst inside that budget.
	applyTimeout = 30 * time.Second
	// failSafeTimeout bounds the emergency mode-off write.
	failSafeTimeout = 10 * time.Second
)

// failSafeContext returns a context for a write that must still be attempted
// while the service is shutting down.
//
// The service context is cancelled on SIGTERM, and godbus does not even send
// a method call on a cancelled context. Switching Dynamic ESS off is exactly
// the write that must not be skipped in that moment, so it is detached from
// the cancellation and bounded by its own timeout.
func failSafeContext(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(parent), failSafeTimeout)
}

// cachedMessage is the last payload seen on a topic.
type cachedMessage struct {
	Payload  []byte
	Retained bool
	Received time.Time
}

// Service is the running executor.
type Service struct {
	cfg     config.Config
	log     *slog.Logger
	victron VictronClient
	store   *state.Store
	now     func() time.Time
	// evaluateTimeout bounds one cycle. It is a field so tests can shorten
	// it; nothing else changes it.
	evaluateTimeout time.Duration

	mqtt *mqttclient.Client

	// lastUnusable and lastFallback keep the fail-safe path from repeating
	// the same warning on every cycle. They are only touched from the
	// evaluation goroutine.
	lastUnusable     string
	lastFallback     string
	lastSocLimitWarn string

	// applyMu is held for a whole evaluation, including the D-Bus writes.
	// The HTTP override handler takes it too, so that its 200 response means
	// "no write from an earlier cycle is still in flight". Every write comes
	// from this one loop, so it is never contended for long.
	applyMu sync.Mutex

	mu       sync.Mutex
	messages map[string]cachedMessage
	status   Status
	lastPlan *scheduler.Plan

	trigger chan struct{}
}

// VictronClient is the part of the Victron client the service uses. It is an
// interface so the service can be tested without any bus at all.
type VictronClient interface {
	Live() bool
	ReadActualSoc(ctx context.Context) (float64, bool, error)
	ReadMode(ctx context.Context) (victron.Mode, bool, error)
	ReadActiveSocLimit(ctx context.Context) (float64, bool, error)
	Apply(ctx context.Context, in victron.ApplyInput, log *slog.Logger) (victron.ApplyResult, error)
	DisableDynamicEss(ctx context.Context, opts victron.DisableOptions) (bool, error)
}

// New builds a service.
func New(cfg config.Config, log *slog.Logger, vc VictronClient, store *state.Store) (*Service, error) {
	if vc == nil {
		return nil, errors.New("victron client is required")
	}
	if store == nil {
		return nil, errors.New("state store is required")
	}
	s := &Service{
		cfg:             cfg,
		log:             log,
		victron:         vc,
		store:           store,
		now:             func() time.Time { return time.Now().UTC() },
		evaluateTimeout: evaluateTimeout,
		messages:        map[string]cachedMessage{},
		trigger:         make(chan struct{}, 1),
	}
	s.status = Status{
		Version:      version.Version,
		DryRun:       !vc.Live(),
		Healthy:      false,
		Ready:        false,
		LastMessages: map[string]time.Time{},
	}
	return s, nil
}

// Run connects to MQTT, serves the status endpoint and evaluates the schedule
// until the context is cancelled.
func (s *Service) Run(ctx context.Context) error {
	client, err := mqttclient.New(s.cfg, s.log, s.onMessage)
	if err != nil {
		return err
	}
	s.mqtt = client
	if err := client.Start(ctx); err != nil {
		// A broker that is not reachable yet is not fatal: the client keeps
		// retrying and the executor stays in its fail-safe state until a
		// schedule arrives.
		s.log.Warn("mqtt connect failed, will keep retrying", "error", err)
	}
	defer client.Stop()

	var httpDone func()
	if s.cfg.HTTP.Enabled {
		stop, err := s.serveHTTP(ctx)
		if err != nil {
			return err
		}
		httpDone = stop
		defer httpDone()
	}

	ticker := time.NewTicker(s.cfg.Policy.ReevaluateInterval.D())
	defer ticker.Stop()

	// Evaluate once at startup: after a GX reboot the previous schedule and
	// mode 4 are still in the settings, and nothing else would fail them
	// closed.
	//
	// Wait a moment first. The retained payloads arrive within milliseconds
	// of the subscription, and evaluating before they do would disable
	// Dynamic ESS and re-enable it a second later, which makes
	// venus-dynamicess tear down and rebuild its control loop for nothing.
	// The wait ends as soon as the first message arrives, and it is short
	// enough that a broker which is down does not delay the fail-safe.
	select {
	case <-ctx.Done():
		return nil
	case <-s.trigger:
		// Messages are arriving; give the sibling retained topics a moment.
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(retainedSettleDelay):
		}
	case <-time.After(startupGrace):
	}
	s.evaluate(ctx)

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			s.evaluate(ctx)
		case <-s.trigger:
			s.evaluate(ctx)
		}
	}
}

// onMessage caches a message and asks for a re-evaluation.
func (s *Service) onMessage(m mqttclient.Message) {
	s.mu.Lock()
	s.messages[m.Topic] = cachedMessage{Payload: m.Payload, Retained: m.Retained, Received: m.Received}
	if s.status.LastMessages == nil {
		s.status.LastMessages = map[string]time.Time{}
	}
	s.status.LastMessages[m.Topic] = m.Received
	s.mu.Unlock()

	s.log.Debug("mqtt message", "topic", m.Topic, "bytes", len(m.Payload), "retained", m.Retained)
	s.Trigger()
}

// Trigger asks for a re-evaluation without blocking.
func (s *Service) Trigger() {
	select {
	case s.trigger <- struct{}{}:
	default:
	}
}

// evaluate runs one full cycle: parse, validate, convert, write or fall back.
func (s *Service) evaluate(parent context.Context) {
	s.applyMu.Lock()
	defer s.applyMu.Unlock()

	budget := s.evaluateTimeout
	if budget <= 0 {
		budget = evaluateTimeout
	}
	ctx, cancel := context.WithTimeout(parent, budget)
	defer cancel()

	now := s.now()
	st := s.store.Get()

	if st.OverrideDisabled {
		unaccounted := st.WriteInFlight != nil
		s.setStatus(func(x *Status) {
			x.LastEvaluation = now
			x.OverrideDisabled = true
			x.Fallback = "manual override: the executor writes nothing"
			// An operator asked for this, so the service is healthy but not
			// ready to control the battery.
			x.Healthy = true
			x.Ready = false
			x.LastRejectReason = ""
			if unaccounted {
				// The override promised that nothing would be written, so
				// the GX is not switched off here. Reporting it is the most
				// that can be done, and saying nothing would be worse: the
				// override would silently pin an unaccounted schedule in
				// place for as long as it is set.
				x.Healthy = false
				x.LastRejectReason = policy.ReasonWriteUnaccounted
				x.Fallback = "manual override is active while a schedule that was never accounted for may still be executing on the GX"
			}
		})
		if unaccounted {
			s.log.Error("manual override is active while an earlier write was never accounted for; switch Dynamic ESS off by hand or clear the override",
				"write_began", st.WriteInFlight.UTC().Format(time.RFC3339))
		}
		s.log.Info("evaluation skipped: manual override is active")
		return
	}

	// A write that was begun and never accounted for means the GX may be
	// executing something no record describes - a mixture of two plans, or a
	// schedule whose result was never learnt. It is switched off before
	// anything new is written.
	//
	// This is skipped when nothing would switch it off anyway: the marker
	// would then never clear and the executor would refuse to write for good.
	// Under those settings the right answer for a half-written schedule is
	// the opposite one, a complete fresh plan written over it, which the save
	// at the end of the cycle then accounts for.
	// A dry run is exempt for the same reason: it writes nothing at all, and
	// it cannot clear the marker either, so gating it would refuse every
	// cycle for as long as the executor is run that way.
	if st.WriteInFlight != nil && s.victron.Live() && s.unaccountedWriteMustBeStopped() {
		s.recoverUnaccountedWrite(ctx, now)
		return
	}

	sch, err := s.buildSchedule(now)
	if err != nil {
		s.handleUnusable(ctx, now, err)
		return
	}

	if err := policy.Validate(sch, s.cfg, now); err != nil {
		s.handleUnusable(ctx, now, err)
		return
	}

	// This exact schedule already failed part way through a write. Sending it
	// again on the next cycle is what turns one lost D-Bus reply - a write
	// that took effect but whose answer never arrived - into a Dynamic ESS
	// that is switched on, found half written, switched off, and switched on
	// again, every cycle. A new solve is written normally; until then the
	// fail-safe governs, so nothing of ours keeps running either.
	if st.PartiallyWrittenSolve != nil && s.writeCouldFlapTheMode() &&
		sch.SolveTime.Equal(st.PartiallyWrittenSolve.UTC()) {
		s.handleUnusable(ctx, now, policy.Reject(policy.ReasonSolveAlreadyPartial,
			"the schedule solved at %s already failed part way through a write; waiting for a new solve",
			sch.SolveTime.Format(time.RFC3339)))
		return
	}

	// Starting point of the SOC projection.
	startSoc, socSource, socKnown := s.startSoc(ctx, sch)
	if !socKnown {
		s.handleUnusable(ctx, now, policy.Reject(policy.ReasonNoSoc,
			"no starting state of charge: neither the GX nor the schedule provides one"))
		return
	}

	actualSoc, actualKnown := 0.0, false
	if socSource == socSourceDBus {
		actualSoc, actualKnown = startSoc, true
	} else if v, ok, err := s.victron.ReadActualSoc(ctx); err == nil && ok {
		actualSoc, actualKnown = v, true
	}

	decision := policy.DecideFullCharge(s.cfg, st, sch, now, actualSoc, actualKnown)
	// Closing out a full charge does not depend on the write: reaching the
	// success threshold is an observation about the battery, and a hold that
	// is over is over even if this cycle's schedule turns out to be
	// unusable.
	st, settled := s.settleFullCharge(now, st, decision, actualSoc, actualKnown)
	if !settled {
		// The full-charge state could not be recorded, so the deadline this
		// cycle would write is the projected one rather than the measured
		// one, and it can be later. Writing it and then crashing would leave
		// the battery held past the time it was meant to be. The hold that is
		// already on the GX keeps running until the fail-safe judges it.
		s.handleUnusable(ctx, now, policy.Reject(policy.ReasonWriteFailed,
			"refusing to write a full-charge window whose progress could not be recorded first"))
		return
	}
	window := fullChargeWindow(st, decision)

	plan, err := scheduler.Build(sch, scheduler.Options{
		Now:                   now,
		StartSoc:              startSoc,
		StartSocSource:        socSource,
		CapacityKWh:           s.cfg.Victron.BatteryCapacityKWh,
		Battery:               s.cfg.Battery,
		Policy:                s.cfg.Policy,
		MaxSlots:              s.cfg.Victron.MaxSlots,
		MergePowerToleranceKW: s.cfg.Battery.PowerToleranceKW / 2,
		FullCharge:            window,
	})
	if err != nil {
		s.handleUnusable(ctx, now, policy.Reject(policy.ReasonConversion, "%s", err))
		return
	}

	s.warnBelowActiveSocLimit(ctx, plan)

	// Record before writing, not after.
	//
	// Between the D-Bus write and the state file there is a window in which a
	// crash would leave the GX executing a plan with nothing on disk to say
	// so. Committing first makes that window fail the other way: the record
	// may describe a plan that was never written, which only ever causes an
	// unnecessary switch-off later.
	//
	// The commit is also the proof that the state file works, so nothing is
	// written to the GX that this executor could not have recorded, and it is
	// where the write-in-flight marker is laid down. A process that dies
	// between here and the save leaves that marker behind, which is what
	// tells its successor that the timestamps it can read no longer describe
	// what the GX is executing.
	// An older write-in-flight marker is left alone: it describes a write
	// that is still unaccounted for, and this attempt cannot answer for it.
	// The partially-written solve is different - it names the solve it is
	// about, so it always describes the attempt being made now and is
	// replaced rather than preserved.
	writeMarkerIsOurs := st.WriteInFlight == nil
	if s.victron.Live() {
		next, err := s.store.Update(func(x *state.State) {
			started := now
			if x.WriteInFlight == nil {
				x.WriteInFlight = &started
			}
			// Recorded here rather than after the failure, because a crash
			// between the mode write taking effect and the failure being
			// handled would otherwise lose it, and the successor would write
			// the same solve again. Only a write that can enable the mode can
			// flap it, and an installation that has opted out of switching
			// off after a partial write has opted out of this too: there the
			// wanted answer is to finish the mixture, not to wait.
			if s.writeCouldFlapTheMode() {
				solve := sch.SolveTime.UTC()
				x.PartiallyWrittenSolve = &solve
			}
			if plan.FullChargeInjected && !plan.FullChargeHoldEnds.IsZero() {
				ends := plan.FullChargeHoldEnds
				x.FullChargeHoldEnds = &ends
			}
		})
		if err != nil {
			s.handleUnusable(ctx, now, policy.Reject(policy.ReasonWriteFailed,
				"refusing to write a schedule that could not be recorded first: %v", err))
			return
		}
		st = next
	}

	applyCtx, cancelApply := context.WithTimeout(ctx, applyTimeout)
	defer cancelApply()
	res, err := s.victron.Apply(applyCtx, victron.ApplyInput{
		Slots:                   plan.Slots,
		BatteryCapacityKWh:      s.cfg.Victron.BatteryCapacityKWh,
		SystemEfficiencyPercent: s.cfg.SystemEfficiencyPercent(),
		BatteryChargeLimitKW:    s.batteryLimit(s.cfg.Battery.MaxChargeKW),
		BatteryDischargeLimitKW: s.batteryLimit(s.cfg.Battery.MaxDischargeKW),
		SetLocalMode:            s.cfg.Victron.SetModeWhenValid,
		TakeOverVRMMode:         s.cfg.Victron.TakeOverVRMMode,
		QuiesceMode:             s.cfg.Victron.QuiesceModeDuringWrite,
		MaxSlots:                s.cfg.Victron.MaxSlots,
	}, s.log)
	if err != nil {
		s.handleWriteFailure(ctx, now, sch.SolveTime, err, res, len(plan.Slots), writeMarkerIsOurs)
		return
	}

	// The full-charge attempt bookkeeping only advances when the window is
	// really being executed: a dry run writes nothing, and a live write with
	// set_mode_when_valid off leaves Dynamic ESS disabled. In both cases no
	// charging happens, and an attempt recorded now would age, be abandoned,
	// and then throttle the first real one.
	executing := !res.DryRun && res.ModeAfter == victron.ModeLocal
	fullChargeRecorded := true
	if executing {
		// A window that packing truncated away never reached the GX, so it
		// must not be recorded as an attempt that started.
		windowWritten := decision.Window == nil || plan.FullChargeInjected
		if !windowWritten {
			s.log.Warn("the full-charge window did not fit in the schedule slots and was not written",
				"reason", decision.Reason)
		}
		st, fullChargeRecorded = s.commitFullChargeAttempt(now, st, decision, actualSoc, actualKnown, windowWritten)
	} else if decision.Window != nil || decision.Abandon {
		s.log.Info("the full-charge state was left untouched: the window is not being executed",
			"dry_run", res.DryRun, "dynamic_ess_mode", int(res.ModeAfter), "would_do", decision.Reason)
	}

	// Only a live apply says anything about what the GX is executing. A dry
	// run must not leave a timestamp behind that would later suppress the
	// fallback in live mode.
	stateSaved := fullChargeRecorded
	if !res.DryRun {
		if _, err := s.store.Update(func(x *state.State) {
			solve := sch.SolveTime
			x.LastScheduleSolve = &solve
			written := now
			x.LastSuccessfulWrite = &written
			x.LastError = ""
			// The markers are dropped only when the whole cycle is accounted
			// for. If the full-charge attempt could not be recorded, this
			// write is about to be undone, and clearing them here would leave
			// a crash during that undo with nothing to recover from.
			if fullChargeRecorded {
				x.WriteInFlight = nil
				x.PartiallyWrittenSolve = nil
			}
			// Correct the marker written ahead of the apply. Only a plan that
			// is actually being executed counts: with the mode still off,
			// nothing holds anything, and a stale marker would make a later
			// cycle switch off a Dynamic ESS that was never on.
			x.FullChargeHoldEnds = nil
			if executing && plan.FullChargeInjected && !plan.FullChargeHoldEnds.IsZero() {
				ends := plan.FullChargeHoldEnds
				x.FullChargeHoldEnds = &ends
			}
		}); err != nil {
			s.log.Error("persisting state failed", "error", err)
			stateSaved = false
		}
	} else if _, err := s.store.Update(func(x *state.State) { x.LastError = "" }); err != nil {
		s.log.Error("persisting state failed", "error", err)
		stateSaved = false
	}

	s.lastUnusable = ""
	s.lastFallback = ""

	s.mu.Lock()
	planCopy := plan
	s.lastPlan = &planCopy
	s.mu.Unlock()

	if !stateSaved {
		// The GX is now executing a plan this executor cannot remember
		// writing: the fail-safe would judge it by the previous plan's age,
		// and could not stop the local mode it just enabled if the mode
		// setting later became unreadable. If we cannot record what we did,
		// we undo it.
		s.undoAfterLostState(ctx, res)
	}

	s.setStatus(func(x *Status) {
		x.LastEvaluation = now
		x.LastApply = now
		// A schedule that was written but not recorded leaves the fail-safe
		// without its reference, so the service says so rather than
		// reporting itself healthy.
		x.Healthy = stateSaved
		x.Ready = stateSaved
		x.LastError = ""
		if !stateSaved {
			x.LastError = "the schedule was written but the state file could not be updated"
		}
		x.LastRejectReason = ""
		x.Fallback = ""
		x.SolveTime = sch.SolveTime
		x.SolveStatus = sch.SolveStatus
		x.ScheduleAgeSeconds = int(now.Sub(sch.SolveTime).Seconds())
		x.SlotsWritten = res.SlotsWritten
		x.SlotsCleared = res.SlotsCleared
		x.ModeBefore = int(res.ModeBefore)
		x.ModeAfter = int(res.ModeAfter)
		x.ModeWritten = res.ModeWritten
		x.StartSoc = plan.StartSoc
		x.FinalTargetSoc = plan.FinalTargetSoc
		x.FirstSlotStart = plan.FirstSlotStart
		x.LastSlotEnd = plan.LastSlotEnd
		x.FullChargeInjected = plan.FullChargeInjected
		x.FullChargeReason = decision.Reason
		x.Verified = res.Verified
	})

	// One line per application, with everything needed to audit it later.
	s.log.Info("schedule applied",
		"solve_time_utc", sch.SolveTime.Format(time.RFC3339),
		"solve_status", sch.SolveStatus,
		"schedule_age", now.Sub(sch.SolveTime).Round(time.Second).String(),
		"payload_format", sch.Format,
		"time_source", sch.TimeSource,
		"input_steps", plan.InputSteps,
		"dropped_past_steps", plan.DroppedPastSteps,
		"slots", len(plan.Slots),
		"slots_written", res.SlotsWritten,
		"slots_cleared", res.SlotsCleared,
		"slots_skipped", res.SlotsSkipped,
		"first_slot_start", plan.FirstSlotStart.Format(time.RFC3339),
		"last_slot_end", plan.LastSlotEnd.Format(time.RFC3339),
		"start_soc", fmt.Sprintf("%.2f", plan.StartSoc),
		"start_soc_source", plan.StartSocSource,
		"final_target_soc", fmt.Sprintf("%.2f", plan.FinalTargetSoc),
		"full_charge_injected", plan.FullChargeInjected,
		"full_charge", decision.Reason,
		"mode_set_local", res.ModeWritten || res.ModeAfter == 4,
		"mode_written", res.ModeWritten,
		"took_effect_immediately", res.TookEffectImmediately,
		"verified", res.Verified,
		"dry_run", res.DryRun)
	for _, w := range plan.Warnings {
		s.log.Warn("plan warning", "warning", w)
	}
}

// undoAfterLostState switches Dynamic ESS off again after a schedule was
// written but could not be recorded.
//
// It only acts when something is really executing: a live apply that left the
// GX in local mode. The write-in-flight marker is still on disk, because the
// save that would have cleared it is the one that failed, so if this undo
// fails too then the next cycle - in this process, or in a successor should
// it be restarted for any other reason - still finds the GX unaccounted for
// and switches it off before writing anything new.
func (s *Service) undoAfterLostState(ctx context.Context, res victron.ApplyResult) {
	if res.DryRun || res.ModeAfter != victron.ModeLocal {
		// Nothing is executing that has to be accounted for: a dry run
		// changed nothing at all, and with Dynamic ESS off the slots that
		// were written are not acted on.
		s.log.Error("the schedule was written but the state file could not be updated",
			"dry_run", res.DryRun, "dynamic_ess_mode", int(res.ModeAfter))
		return
	}
	changed, err := s.disableDynamicEss(ctx, victron.DisableOptions{},
		"switched off after a schedule that could not be recorded")
	if err != nil {
		s.log.Error("the schedule was written, the state file could not be updated, and Dynamic ESS could not be switched off either",
			"error", err)
		return
	}
	s.log.Error("Dynamic ESS switched off again: the schedule was written but the state file could not be updated",
		"mode_changed", changed)
}

// executingPlanAge reports how old the plan the GX is executing is, and
// whether that is past policy.stale_after.
//
// The reference is the solve time of the schedule that was last written, not
// the moment of the write. They differ by up to stale_after, and using the
// write time would let a plan that was already 44 minutes old when it was
// accepted keep running for another 45. Nothing written at all means whatever
// is in the settings comes from an earlier run or from VRM, which counts as
// expired.
func (s *Service) executingPlanAge(now time.Time, st state.State) (age string, expired bool) {
	if st.WriteInFlight != nil {
		// A write was begun and never accounted for. Whatever the timestamps
		// say, they describe the plan before that write, not what the GX is
		// executing now.
		return "unknown", true
	}
	if st.LastScheduleSolve == nil || st.LastSuccessfulWrite == nil {
		return "unknown", true
	}
	since := now.Sub(st.LastScheduleSolve.UTC())
	return since.Round(time.Second).String(), since > s.cfg.Policy.StaleAfter.D()
}

// staleFallback switches Dynamic ESS off when the plan the GX is executing
// has gone stale, and returns a one-line description of what it did for the
// status endpoint.
func (s *Service) staleFallback(ctx context.Context, now time.Time, st state.State) (string, bool) {
	planAge, expired := s.executingPlanAge(now, st)

	// A plan whose full-charge hold is over is not trustworthy however fresh
	// it is: it keeps the battery at the target for no reason, and possibly
	// keeps charging from the grid to do so. Clearing the attempt only stops
	// the executor from injecting a new window; the one already written on
	// the GX still has to be replaced, and if it cannot be, switched off.
	// The deadline the GX was told about can be later than the real one: it
	// was written before the battery actually reached the threshold, from a
	// projection that could only estimate when that would happen. Once the
	// measured instant is known it governs, whether or not the corrective
	// write ever reached the GX.
	holdEnds := st.FullChargeHoldEnds
	// Not conditional on the policy still being enabled: switching future
	// full charges off does not undo the deadline of one already executing.
	if st.FullChargeSocReached != nil {
		measured := st.FullChargeSocReached.UTC().Add(s.cfg.Policy.FullCharge.HoldDuration.D())
		if holdEnds == nil || measured.Before(holdEnds.UTC()) {
			holdEnds = &measured
		}
	}
	holdOver := holdEnds != nil && !now.Before(holdEnds.UTC())
	if holdOver && !expired {
		s.log.Warn("the plan on the GX holds the full-charge target although its hold is over, and it could not be replaced",
			"hold_ended", holdEnds.UTC().Format(time.RFC3339))
		expired = true
		planAge += " (full-charge hold over)"
	}

	if !expired {
		return fmt.Sprintf("waiting for a fresh schedule; the plan on the GX was solved %s ago and keeps running", planAge), false
	}

	switch s.cfg.Policy.FallbackOnInvalid {
	case config.FallbackLeaveMode:
		return "Dynamic ESS mode left unchanged (policy.fallback_on_invalid = leave_mode)", true
	case config.FallbackDisable:
		if s.cfg.Victron.FallbackMode != 0 {
			return "Dynamic ESS mode left unchanged (victron.fallback_mode = -1)", true
		}
	}

	// A schedule this executor began and never accounted for may have
	// replaced part of a VRM-owned one, which is the case take_over_vrm_mode
	// exists for. Without it the mode-off is refused every cycle and the
	// marker never clears.
	changed, err := s.disableDynamicEss(ctx, victron.DisableOptions{
		OverrideVRM: st.WriteInFlight != nil && s.cfg.Victron.TakeOverVRMMode,
	}, "the plan on the GX went stale")
	switch {
	case err != nil:
		s.log.Error("disabling Dynamic ESS failed", "error", err)
		return "failed to disable Dynamic ESS: " + err.Error(), true
	case changed:
		if s.lastFallback != "disabled" {
			s.log.Warn("Dynamic ESS disabled: no trustworthy schedule", "executing_plan_age", planAge)
		} else {
			s.log.Debug("Dynamic ESS disabled: no trustworthy schedule", "executing_plan_age", planAge)
		}
		s.lastFallback = "disabled"
		if !s.victron.Live() {
			return "Dynamic ESS would be disabled (dry run)", true
		}
		return "Dynamic ESS disabled (mode 0)", true
	default:
		return "Dynamic ESS already disabled", true
	}
}

// disableDynamicEss is the single way this service switches Dynamic ESS off.
//
// Every branch that stops the controller goes through here, so the record of
// what is executing is dropped in one place instead of at each call site.
func (s *Service) disableDynamicEss(ctx context.Context, opts victron.DisableOptions, reason string) (bool, error) {
	failSafeCtx, cancel := failSafeContext(ctx)
	defer cancel()

	changed, err := s.victron.DisableDynamicEss(failSafeCtx, opts)
	if err == nil {
		// The mode is off now, whether we changed it or found it that way, so
		// nothing this executor wrote is executing, nothing is held, and any
		// write that was never accounted for has been undone.
		st := s.store.Get()
		if s.victron.Live() && (st.FullChargeHoldEnds != nil || st.WriteInFlight != nil) {
			if uerr := s.clearWrittenHold(); uerr != nil {
				s.log.Error("persisting state failed", "error", uerr)
			}
		}
		if changed {
			s.log.Info("Dynamic ESS switched off", "reason", reason)
		}
	}
	return changed, err
}

// clearWrittenHold drops what the GX was executing. With Dynamic ESS off,
// nothing is holding anything and there is no write left to account for.
func (s *Service) clearWrittenHold() error {
	_, err := s.store.Update(func(x *state.State) {
		x.FullChargeHoldEnds = nil
		x.WriteInFlight = nil
	})
	return err
}

// handleUnusable is the fail-safe path: no trustworthy schedule is available.
func (s *Service) handleUnusable(ctx context.Context, now time.Time, cause error) {
	reason := policy.ReasonOf(cause)
	st := s.store.Get()

	planAge, expired := s.executingPlanAge(now, st)

	// The same complaint repeats on every cycle while the optimiser is
	// silent. Say it loudly once, then keep it at debug level.
	logUnusable := s.log.Warn
	if s.lastUnusable == reason+cause.Error() {
		logUnusable = s.log.Debug
	}
	s.lastUnusable = reason + cause.Error()
	logUnusable("no trustworthy schedule",
		"reason", reason,
		"detail", policy.DetailOf(cause),
		"executing_plan_age", planAge,
		"expired", expired,
		"fallback", string(s.cfg.Policy.FallbackOnInvalid))

	fallback, _ := s.staleFallback(ctx, now, st)

	if _, err := s.store.Update(func(x *state.State) { x.LastError = cause.Error() }); err != nil {
		s.log.Error("persisting state failed", "error", err)
	}
	s.setStatus(func(x *Status) {
		x.LastEvaluation = now
		x.Ready = false
		// Being unable to control the battery is unhealthy only once the
		// schedule we wrote has expired; before that the GX is still running
		// a plan we trust.
		x.Healthy = !expired
		x.LastError = cause.Error()
		x.LastRejectReason = reason
		x.Fallback = fallback
	})
}

// handleWriteFailure deals with a write that failed part way through.
//
// The schedule on the GX is then a mixture: the slots that were written
// already hold the new plan, the slot that failed is inactive because its
// duration was zeroed first, and the later slots still hold the previous
// plan. venus-dynamicess has no idea any of that happened and keeps
// executing whatever window matches the current time, so if Dynamic ESS is
// enabled it must be switched off now rather than after stale_after.
func (s *Service) handleWriteFailure(ctx context.Context, now time.Time, solve time.Time, cause error, res victron.ApplyResult, slots int, writeMarkerIsOurs bool) {
	s.log.Error("writing the schedule failed; Dynamic ESS mode was left untouched",
		"error", cause, "slots", slots, "writes_attempted", res.Attempted, "writes_acknowledged", res.Writes)
	// The apply read the mode before it failed. A VRM mode discovered there
	// means the schedule is not ours any more.

	// Attempted, not acknowledged: localsettings applies a value before it
	// answers, so a write whose reply was lost may well have taken effect.
	partial := res.Attempted > 0 && !errors.Is(cause, victron.ErrVRMModeActive)

	fallback := ""
	if !partial {
		// Nothing was changed by this attempt, so it has nothing to answer
		// for. Only the marker this cycle laid down may be cleared: an older
		// one describes a write that is still unaccounted for, and clearing
		// it here would tell a successor to trust timestamps that do not
		// describe what the GX is executing.
		if _, err := s.store.Update(func(x *state.State) {
			if writeMarkerIsOurs {
				x.WriteInFlight = nil
			}
			// Only this solve's record is ours to drop. It cannot be another
			// one's: the pre-write commit just wrote this solve into it.
			if x.PartiallyWrittenSolve != nil && x.PartiallyWrittenSolve.Equal(solve.UTC()) {
				x.PartiallyWrittenSolve = nil
			}
		}); err != nil {
			s.log.Error("persisting state failed", "error", err)
		}
		if !writeMarkerIsOurs {
			s.log.Warn("an earlier write is still unaccounted for and this attempt could not replace it")
		}
		// What we wrote last may itself have gone stale while these failures
		// repeat, and then it has to be switched off exactly as if no
		// schedule had arrived at all.
		var expired bool
		fallback, expired = s.staleFallback(ctx, now, s.store.Get())
		if !expired {
			fallback = "write failed before anything was changed; " + fallback
		}
	}
	if partial {
		if !s.cfg.Victron.DisableOnPartialWrite {
			fallback = "the schedule on the GX is partially replaced, and victron.disable_on_partial_write is false"
			s.log.Warn("the schedule on the GX is partially replaced; Dynamic ESS was left enabled by configuration")
			// The option says the mode stays enabled. Leaving the marker set
			// would have the next cycle switch it off through the fail-safe,
			// which would make the option mean "disabled one cycle later".
			if _, err := s.store.Update(func(x *state.State) { x.WriteInFlight = nil }); err != nil {
				s.log.Error("persisting state failed", "error", err)
			}
		} else {
			// A takeover was authorised, so switching a VRM mode off is
			// allowed here: the slots the cloud owns now hold a mixture.
			changed, err := s.disableDynamicEss(ctx, victron.DisableOptions{
				OverrideVRM: s.cfg.Victron.TakeOverVRMMode,
			}, "the schedule was only partially written")
			switch {
			case err != nil:
				fallback = "failed to disable Dynamic ESS after a partial write: " + err.Error()
				s.log.Error("disabling Dynamic ESS after a partial write failed", "error", err)
				// The GX holds a mixture of two plans and could not be
				// stopped. The write-in-flight marker stays on disk, so every
				// following cycle - in this process or in its successor -
				// fails closed and retries the mode-off before writing
				// anything new.
			default:
				fallback = "Dynamic ESS disabled after a partial write"
				s.log.Warn("Dynamic ESS disabled: the schedule was only partially written", "mode_changed", changed)
			}
			s.lastFallback = "disabled"
		}
	}

	if _, err := s.store.Update(func(x *state.State) { x.LastError = cause.Error() }); err != nil {
		s.log.Error("persisting state failed", "error", err)
	}
	s.setStatus(func(x *Status) {
		x.LastEvaluation = now
		x.Healthy = false
		x.Ready = false
		x.LastError = cause.Error()
		x.LastRejectReason = policy.ReasonWriteFailed
		x.Fallback = fallback
	})
}

// unaccountedWriteMustBeStopped reports whether anything in the configuration
// asks for a Dynamic ESS that this executor cannot account for to be switched
// off.
//
// disable_on_partial_write is its own authority, separate from the stale-plan
// fallback: an operator who asked for a half-written schedule to be stopped
// asked for it whether or not they also want a stale one stopped. Without
// this, a mode-off that failed once would never be retried under
// fallback_on_invalid: leave_mode.
func (s *Service) unaccountedWriteMustBeStopped() bool {
	return s.cfg.FallbackDisables() || s.cfg.Victron.DisableOnPartialWrite
}

// recoverUnaccountedWrite switches off a Dynamic ESS that no record describes.
//
// It does not go through the stale-plan fallback, because this is not a stale
// plan: the settings may hold a mixture of two schedules, and the authority to
// stop that is disable_on_partial_write as much as fallback_on_invalid.
func (s *Service) recoverUnaccountedWrite(ctx context.Context, now time.Time) {
	changed, err := s.disableDynamicEss(ctx, victron.DisableOptions{
		OverrideVRM: s.cfg.Victron.TakeOverVRMMode,
	}, "an earlier write was never accounted for")
	fallback := "Dynamic ESS switched off: an earlier write was never accounted for"
	if err != nil {
		fallback = "an earlier write was never accounted for and Dynamic ESS could not be switched off: " + err.Error()
		s.log.Error("switching off an unaccounted write failed", "error", err)
	} else if changed {
		s.log.Warn("Dynamic ESS switched off: an earlier write was never accounted for")
	}
	s.setStatus(func(x *Status) {
		x.LastEvaluation = now
		x.Healthy = err == nil
		x.Ready = false
		x.LastRejectReason = policy.ReasonWriteUnaccounted
		x.Fallback = fallback
	})
}

// writeCouldFlapTheMode reports whether a write that fails part way through
// could switch Dynamic ESS on and off repeatedly if it were retried at once.
//
// It is asked both when the solve is remembered and when it is refused, so
// that a setting changed in between cannot leave a solve refused for a risk
// that no longer applies. A dry run writes nothing; without
// set_mode_when_valid the mode is never enabled; and an installation that has
// opted out of switching off after a partial write wants the mixture
// finished rather than left waiting.
func (s *Service) writeCouldFlapTheMode() bool {
	return s.victron.Live() && s.cfg.Victron.SetModeWhenValid && s.cfg.Victron.DisableOnPartialWrite
}

// fullChargeWindow returns the window to inject, keeping the start of an
// attempt that is already running so the injected window does not slide
// forward on every cycle.
func fullChargeWindow(st state.State, d policy.FullChargeDecision) *scheduler.FullChargeWindow {
	if d.Window == nil {
		return nil
	}
	window := *d.Window
	if st.FullChargeInProgressSince != nil {
		window.Start = st.FullChargeInProgressSince.UTC()
	}
	// The deadline is derived here, from the state as it stands after this
	// cycle's observation was settled. Deriving it in the policy would miss
	// the cycle on which the threshold is first crossed, because the decision
	// is taken before that observation is recorded, and the hold would then
	// start from the end of a schedule step instead of from the moment the
	// battery actually reached the target.
	if st.FullChargeSocReached != nil {
		window.HoldUntil = st.FullChargeSocReached.UTC().Add(window.HoldDuration)
	}
	return &window
}

// settleFullCharge closes out a full charge: it records a calibration the
// battery reached, and it ends an attempt whose hold is over.
//
// It is an observation about the measured state of charge, so it does not
// depend on the schedule being writable, and it is recorded in a dry run too:
// the battery really was full.
func (s *Service) settleFullCharge(now time.Time, st state.State, d policy.FullChargeDecision, actualSoc float64, socKnown bool) (state.State, bool) {
	if !s.cfg.Policy.FullCharge.Enabled && st.FullChargeInProgressSince != nil {
		// The policy was switched off while an attempt was running. The next
		// plan will not contain the hold, so the attempt is over; leaving its
		// timestamps behind would have them describe something that is no
		// longer on the GX.
		// The measured deadline goes into the record the fail-safe reads
		// before the timestamps it is derived from are cleared, exactly as a
		// normal completion does. The window already on the GX may hold until
		// a later, projected deadline, and if the replacement never lands
		// this is the only thing that still knows when it was really over.
		measured := time.Time{}
		if st.FullChargeSocReached != nil {
			measured = st.FullChargeSocReached.UTC().Add(s.cfg.Policy.FullCharge.HoldDuration.D())
		}
		next, err := s.store.Update(func(x *state.State) {
			x.FullChargeInProgressSince = nil
			x.FullChargeSocReached = nil
			// Only an existing deadline is shortened. A nil one means no
			// window is recorded as written, and inventing a deadline for a
			// window that is not there would have the fail-safe switch off a
			// perfectly good schedule when it arrived.
			if !measured.IsZero() && x.FullChargeHoldEnds != nil && measured.Before(x.FullChargeHoldEnds.UTC()) {
				ends := measured
				x.FullChargeHoldEnds = &ends
			}
		})
		if err != nil {
			s.log.Error("persisting state failed", "error", err)
			return st, false
		}
		s.log.Warn("the full-charge policy was switched off while an attempt was running; the attempt is dropped")
		return next, true
	}
	fc := s.cfg.Policy.FullCharge
	if !fc.Enabled {
		return st, true
	}

	// The hold is over. Clearing the attempt here, rather than after the
	// write, keeps a schedule that happens to be unusable from leaving the
	// attempt open until it is eventually abandoned and throttles the next
	// one.
	if d.Complete {
		// The measured deadline is written into the record the fail-safe
		// reads before the timestamps it was derived from are cleared. The
		// plan on the GX still holds until a projected deadline that can be
		// later, and if the replacement write never lands, this is the only
		// thing left that knows when the hold was really over.
		measured := time.Time{}
		if st.FullChargeSocReached != nil {
			measured = st.FullChargeSocReached.UTC().Add(fc.HoldDuration.D())
		}
		next, err := s.store.Update(func(x *state.State) {
			x.FullChargeInProgressSince = nil
			x.FullChargeSocReached = nil
			// Only an existing deadline is shortened. A nil one means no
			// window is recorded as written, and inventing a deadline for a
			// window that is not there would have the fail-safe switch off a
			// perfectly good schedule when it arrived.
			if !measured.IsZero() && x.FullChargeHoldEnds != nil && measured.Before(x.FullChargeHoldEnds.UTC()) {
				ends := measured
				x.FullChargeHoldEnds = &ends
			}
		})
		if err != nil {
			s.log.Error("persisting state failed", "error", err)
			return st, false
		}
		s.log.Info("full charge complete", "reason", d.Reason)
		return next, true
	}

	if !d.Due || !socKnown || actualSoc < fc.SuccessSoc {
		return st, true
	}

	running := d.Window != nil
	if running && st.FullChargeSocReached != nil {
		// Already recorded for this attempt; the hold is running.
		return st, true
	}

	next, err := s.store.Update(func(x *state.State) {
		t := now
		x.LastFullChargeSuccess = &t
		x.FullChargeLastAbandoned = nil
		x.FullChargeForced = false
		if running {
			// Keep the attempt so the hold can finish, and remember when the
			// threshold was crossed.
			x.FullChargeSocReached = &t
			return
		}
		x.FullChargeInProgressSince = nil
		x.FullChargeSocReached = nil
	})
	if err != nil {
		s.log.Error("persisting state failed", "error", err)
		return st, false
	}
	if running {
		s.log.Info("full charge reached the success threshold",
			"actual_soc", actualSoc, "success_soc", fc.SuccessSoc, "hold", fc.HoldDuration.String())
	} else {
		s.log.Info("full charge satisfied without action",
			"actual_soc", actualSoc, "success_soc", fc.SuccessSoc, "reason", d.Reason)
	}
	return next, true
}

// commitFullChargeAttempt advances the part of the state machine that is about
// an attempt this executor is running: when it started, when it reached the
// threshold, when the hold is over and when it was given up. It runs only
// after a schedule has actually been written to the GX, so that a dry run or
// a failed write cannot record an attempt that never happened.
func (s *Service) commitFullChargeAttempt(now time.Time, st state.State, d policy.FullChargeDecision, actualSoc float64, socKnown bool, windowWritten bool) (state.State, bool) {
	fc := s.cfg.Policy.FullCharge
	if !fc.Enabled {
		return st, true
	}

	// A failure here is not cosmetic. If the GX is executing a full-charge
	// window that was never recorded as running, the next cycle sees a
	// battery at the target with no attempt in progress, treats it as already
	// full, and writes a plan without the window - so the hold is never
	// served. The caller therefore learns about it and treats the cycle as
	// one whose result could not be recorded.
	// Only one of the records below is worth undoing a good write for: the
	// one that says an attempt is running. Losing the abandonment throttle
	// costs a retry next cycle, and switching Dynamic ESS off over it would
	// interrupt energy control that is working.
	attemptRecorded := true
	update := func(fn func(*state.State)) bool {
		next, err := s.store.Update(fn)
		if err != nil {
			s.log.Error("persisting state failed", "error", err)
			return false
		}
		st = next
		return true
	}

	if d.Window == nil {
		if d.Abandon || st.FullChargeInProgressSince != nil {
			// The policy gave up on the attempt. Recording when that happened
			// is what keeps the next cycle from starting another one
			// immediately. A completed hold has already been cleared by
			// settleFullCharge.
			if d.Abandon {
				s.log.Warn("giving up on the full charge", "reason", d.Reason)
			}
			update(func(x *state.State) {
				x.FullChargeInProgressSince = nil
				x.FullChargeSocReached = nil
				if d.Abandon {
					t := now
					x.FullChargeLastAbandoned = &t
				}
			})
			// Not gated on: this only throttles the next attempt.
		}
		return st, attemptRecorded
	}

	// Remember when the attempt started so the injected window stays put.
	if st.FullChargeInProgressSince == nil && windowWritten {
		start := d.Window.Start
		attemptRecorded = update(func(x *state.State) { x.FullChargeInProgressSince = &start })
		s.log.Info("full charge starting", "start", start.Format(time.RFC3339),
			"target_soc", fc.TargetSoc, "hold", fc.HoldDuration.String(), "reason", d.Reason)
	}

	// Crossing the success threshold is recorded by recordFullChargeSuccess,
	// because it is an observation about the battery rather than part of the
	// attempt. What is left here is the hold and the give-up.

	return st, attemptRecorded
}

// batteryLimit returns the limit to write to venus-dynamicess, or 0 to leave
// the setting alone.
func (s *Service) batteryLimit(kw float64) float64 {
	if !s.cfg.Victron.WriteBatteryLimits {
		return 0
	}
	return kw
}

// startSoc sources.
const (
	socSourceDBus     = "dbus:actual"
	socSourceSchedule = "schedule:predicted"
)

// startSoc returns the state of charge the projection starts from.
//
// The measured value from the GX wins: it is the only number that reflects
// what the battery actually did since the optimiser ran. The optimiser's own
// prediction is a fallback for a development machine or a GX that does not
// publish a SOC.
func (s *Service) startSoc(ctx context.Context, sch mimirheim.Schedule) (float64, string, bool) {
	if soc, ok, err := s.victron.ReadActualSoc(ctx); err != nil {
		s.log.Warn("reading the battery state of charge failed", "error", err)
	} else if ok {
		return soc, socSourceDBus, true
	}
	if soc, ok := scheduler.PredictedStartSoc(sch, s.now(), s.cfg.Battery, s.cfg.Victron.BatteryCapacityKWh); ok {
		s.log.Warn("using the optimiser's predicted state of charge; the GX value is unavailable", "soc", soc)
		return soc, socSourceSchedule, true
	}
	return 0, "", false
}

// warnBelowActiveSocLimit warns when the plan aims below the minimum state of
// charge the ESS is enforcing.
//
// venus-dynamicess will not discharge below max(target soc, active soc
// limit), so such a window silently does less than the optimiser planned.
// This is a warning, not a rejection: the limit is owned by ESS and
// BatteryLife, and respecting it is correct behaviour.
func (s *Service) warnBelowActiveSocLimit(ctx context.Context, plan scheduler.Plan) {
	limit, ok, err := s.victron.ReadActiveSocLimit(ctx)
	if err != nil || !ok {
		return
	}
	for _, slot := range plan.Slots {
		if slot.TargetSoc < limit {
			// Once per change: the same plan is re-applied every cycle.
			key := fmt.Sprintf("%.2f<%.2f", slot.TargetSoc, limit)
			if s.lastSocLimitWarn != key {
				s.lastSocLimitWarn = key
				s.log.Warn("the plan aims below the active ESS minimum state of charge; those windows will not discharge that far",
					"active_soc_limit", limit, "target_soc", slot.TargetSoc,
					"window_start", slot.Start.Format(time.RFC3339))
			}
			return
		}
	}
	s.lastSocLimitWarn = ""
}

// setStatus mutates the status under the lock.
func (s *Service) setStatus(fn func(*Status)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(&s.status)
}
