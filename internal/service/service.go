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
	// lastZeroExchangeNote deduplicates the zero-exchange notes per solve,
	// because the same plan is rebuilt every reevaluate_interval.
	lastZeroExchangeNote string
	// warnedSolve and warnedKeys deduplicate the plan warnings the same way:
	// each warning key is logged once per solve.
	warnedSolve time.Time
	warnedKeys  map[string]bool
	// loggedApply is the solve whose apply was last logged at Info. It is
	// cleared by every cycle that does not end in a successful apply, so the
	// first apply after a failure or a fallback is always logged.
	loggedApply time.Time
	// overrideLogged is set while the manual override is active and has
	// been reported.
	overrideLogged bool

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
	ReadEssMinimumSoc(ctx context.Context) (float64, bool, error)
	ReadSelfConsumeGridSetpoint(ctx context.Context) (float64, bool, error)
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

	// Only a successful apply sets this again, so any cycle that ends some
	// other way makes the next apply log at Info.
	loggedApply := s.loggedApply
	s.loggedApply = time.Time{}

	if !st.OverrideDisabled {
		s.overrideLogged = false
	}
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
		if !s.overrideLogged {
			// Once per override: it is re-checked every cycle.
			s.overrideLogged = true
			s.log.Info("evaluation skipped: manual override is active")
		}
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

	// The ESS floor is read before the conversion: inside a SELFCONSUME
	// window it is the only floor, so zero exchange depends on it.
	essMinSoc := s.readEssMinimumSoc(ctx)
	selfConsumeSetpoint := s.readSelfConsumeGridSetpoint(ctx)

	plan, err := scheduler.Build(sch, scheduler.Options{
		Now:                      now,
		StartSoc:                 startSoc,
		StartSocSource:           socSource,
		CapacityKWh:              s.cfg.Victron.BatteryCapacityKWh,
		Battery:                  s.cfg.Battery,
		Policy:                   s.cfg.Policy,
		MaxSlots:                 s.cfg.Victron.MaxSlots,
		MergePowerToleranceKW:    s.cfg.Battery.PowerToleranceKW / 2,
		EssMinSoc:                essMinSoc,
		SelfConsumeGridSetpointW: selfConsumeSetpoint,
	})
	if err != nil {
		s.handleUnusable(ctx, now, policy.Reject(policy.ReasonConversion, "%s", err))
		return
	}

	s.warnBelowActiveSocLimit(plan, essMinSoc)
	s.noteZeroExchange(sch, plan)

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
		GridImportLimitKW:       s.cfg.Victron.GridImportLimitKW,
		GridExportLimitKW:       s.cfg.Victron.GridExportLimitKW,
		SetLocalMode:            s.cfg.Victron.SetModeWhenValid,
		TakeOverVRMMode:         s.cfg.Victron.TakeOverVRMMode,
		QuiesceMode:             s.cfg.Victron.QuiesceModeDuringWrite,
		MaxSlots:                s.cfg.Victron.MaxSlots,
	}, s.log)
	if err != nil {
		s.handleWriteFailure(ctx, now, sch.SolveTime, err, res, len(plan.Slots), writeMarkerIsOurs)
		return
	}

	// Only a live apply says anything about what the GX is executing. A dry
	// run must not leave a timestamp behind that would later suppress the
	// fallback in live mode.
	stateSaved := true
	if !res.DryRun {
		if _, err := s.store.Update(func(x *state.State) {
			solve := sch.SolveTime
			x.LastScheduleSolve = &solve
			written := now
			x.LastSuccessfulWrite = &written
			x.LastError = ""
			x.WriteInFlight = nil
			x.PartiallyWrittenSolve = nil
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
		x.Verified = res.Verified
	})

	// One line per apply that changed something, with everything needed to
	// audit it later. The same plan is re-applied every reevaluate_interval,
	// and a line per idle cycle filled the GX's 100 kB log in about an hour;
	// those go to Debug, and /state still shows the latest cycle.
	level := slog.LevelDebug
	// Writes also counts the system settings (capacity, efficiency, power
	// limits), which can change without any slot or the mode changing.
	if res.SlotsWritten > 0 || res.SlotsCleared > 0 || res.ModeWritten || res.Writes > 0 || !sch.SolveTime.Equal(loggedApply) {
		level = slog.LevelInfo
	}
	if stateSaved {
		// A schedule that could not be recorded was undone, so the next
		// apply is a recovery and is logged at Info.
		s.loggedApply = sch.SolveTime
	}
	s.log.Log(ctx, level, "schedule applied",
		"solve_time_utc", sch.SolveTime.Format(time.RFC3339),
		"solve_status", sch.SolveStatus,
		"schedule_age", now.Sub(sch.SolveTime).Round(time.Second).String(),
		"payload_format", sch.Format,
		"time_source", sch.TimeSource,
		"input_steps", plan.InputSteps,
		"dropped_past_steps", plan.DroppedPastSteps,
		"slots", len(plan.Slots),
		"zero_exchange_slots", plan.ZeroExchangeSlots,
		"top_off_steps", plan.TopOffSteps,
		"slots_written", res.SlotsWritten,
		"slots_cleared", res.SlotsCleared,
		"slots_skipped", res.SlotsSkipped,
		"first_slot_start", plan.FirstSlotStart.Format(time.RFC3339),
		"last_slot_end", plan.LastSlotEnd.Format(time.RFC3339),
		"start_soc", fmt.Sprintf("%.2f", plan.StartSoc),
		"start_soc_source", plan.StartSocSource,
		"final_target_soc", fmt.Sprintf("%.2f", plan.FinalTargetSoc),
		"mode_set_local", res.ModeWritten || res.ModeAfter == 4,
		"mode_written", res.ModeWritten,
		"took_effect_immediately", res.TookEffectImmediately,
		"verified", res.Verified,
		"dry_run", res.DryRun)
	s.logPlanWarnings(sch.SolveTime, plan.Warnings)
}

// logPlanWarnings logs each plan warning once per solve.
//
// The plan is rebuilt from the same solve every reevaluate_interval, so a
// warning that holds for one cycle usually holds for the rest of the solve,
// often with a figure that changes every minute. The key, not the message,
// decides whether it has been reported. /last-plan always shows the current
// messages.
func (s *Service) logPlanWarnings(solve time.Time, warnings []scheduler.Warning) {
	if !solve.Equal(s.warnedSolve) || s.warnedKeys == nil {
		s.warnedSolve = solve
		s.warnedKeys = map[string]bool{}
	}
	for _, w := range warnings {
		if s.warnedKeys[w.Key] {
			continue
		}
		s.warnedKeys[w.Key] = true
		s.log.Warn("plan warning", "warning", w.Message)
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
		if s.victron.Live() && st.WriteInFlight != nil {
			if uerr := s.forgetUnaccountedWrite(); uerr != nil {
				s.log.Error("persisting state failed", "error", uerr)
			}
		}
		if changed {
			s.log.Info("Dynamic ESS switched off", "reason", reason)
		}
	}
	return changed, err
}

// forgetUnaccountedWrite drops the record of a write whose outcome was never
// established. With Dynamic ESS off, nothing this executor wrote is executing
// and there is no write left to account for.
func (s *Service) forgetUnaccountedWrite() error {
	_, err := s.store.Update(func(x *state.State) { x.WriteInFlight = nil })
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
	socSourceDBus     = scheduler.StartSocMeasured
	socSourceSchedule = scheduler.StartSocPredicted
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

// readEssMinimumSoc returns the ESS minimum state of charge, or nil when it
// cannot be established.
func (s *Service) readEssMinimumSoc(ctx context.Context) *float64 {
	v, ok, err := s.victron.ReadEssMinimumSoc(ctx)
	if err != nil {
		s.log.Debug("reading the ESS minimum state of charge failed", "error", err)
		return nil
	}
	if !ok {
		return nil
	}
	return &v
}

// readSelfConsumeGridSetpoint returns the grid setpoint a SELFCONSUME window
// holds, or nil when it cannot be established.
func (s *Service) readSelfConsumeGridSetpoint(ctx context.Context) *float64 {
	v, ok, err := s.victron.ReadSelfConsumeGridSetpoint(ctx)
	if err != nil {
		s.log.Debug("reading the self-consume grid setpoint failed", "error", err)
		return nil
	}
	if !ok {
		return nil
	}
	return &v
}

// noteZeroExchange logs, once per solve, why the zero-exchange flags in a
// schedule are not used for a plan, and how many flagged steps were declined. A declined step
// means the optimiser and this executor disagree about which steps may
// self-consume; with a correct optimiser it does not happen.
func (s *Service) noteZeroExchange(sch mimirheim.Schedule, plan scheduler.Plan) {
	key := fmt.Sprintf("%s|%s|%d", sch.SolveTime.Format(time.RFC3339Nano), plan.ZeroExchangeDisabledReason, plan.ZeroExchangeDeclinedSteps)
	if key == s.lastZeroExchangeNote {
		return
	}
	s.lastZeroExchangeNote = key
	if plan.ZeroExchangeDisabledReason != "" {
		s.log.Warn("the schedule flags steps for zero exchange, but this plan does not use them",
			"reason", plan.ZeroExchangeDisabledReason,
			"solve_time_utc", sch.SolveTime.Format(time.RFC3339))
	}
	if plan.ZeroExchangeDeclinedSteps > 0 {
		reasons := map[string]int{}
		for _, st := range plan.Steps {
			if st.ZeroExchangeDeclined != "" && st.ZeroExchangeDeclined != scheduler.DeclinedGated {
				reasons[st.ZeroExchangeDeclined]++
			}
		}
		s.log.Warn("steps the optimiser flagged for zero exchange are written as targetsoc; the optimiser and this executor disagree about where the battery may self-consume",
			"declined_steps", plan.ZeroExchangeDeclinedSteps,
			"care_hold", reasons[scheduler.DeclinedCareHold],
			"top_hold", reasons[scheduler.DeclinedTopHold],
			"demoted", reasons[scheduler.DeclinedDemoted],
			"solve_time_utc", sch.SolveTime.Format(time.RFC3339))
	}
}

// warnBelowActiveSocLimit warns when the plan aims below the minimum state of
// charge the ESS is enforcing.
//
// venus-dynamicess will not discharge below max(target soc, active soc
// limit), so such a window silently does less than the optimiser planned.
// This is a warning, not a rejection: the limit is owned by ESS and
// BatteryLife, and respecting it is correct behaviour. A SELFCONSUME window
// has no target the controller follows, so it is skipped.
// socLimitWarnTolerance is how far below the ESS floor a target may be before
// warnBelowActiveSocLimit warns, in percent.
const socLimitWarnTolerance = 0.01

func (s *Service) warnBelowActiveSocLimit(plan scheduler.Plan, essMinSoc *float64) {
	if essMinSoc == nil {
		return
	}
	limit := *essMinSoc
	for _, slot := range plan.Slots {
		if slot.Strategy == victron.StrategySelfConsume {
			continue
		}
		// The tolerance absorbs floating-point noise: a target computed
		// as 39.999999999999986 against a floor of 40 is the floor.
		if slot.TargetSoc < limit-socLimitWarnTolerance {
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
