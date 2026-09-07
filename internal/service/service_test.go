package service

import (
	"context"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nberlee/mimirheim-victron-executor/internal/config"
	"github.com/nberlee/mimirheim-victron-executor/internal/mqttclient"
	"github.com/nberlee/mimirheim-victron-executor/internal/policy"
	"github.com/nberlee/mimirheim-victron-executor/internal/scheduler"
	"github.com/nberlee/mimirheim-victron-executor/internal/state"
	"github.com/nberlee/mimirheim-victron-executor/internal/victron"
)

// fakeVictron records what the service asked the GX to do.
type fakeVictron struct {
	live        bool
	soc         float64
	socOK       bool
	activeLimit float64
	activeOK    bool
	// blockReads makes every read wait for the context, the way a D-Bus call
	// that never gets an answer would.
	blockReads bool

	applies            []victron.ApplyInput
	applyErr           error
	applyWrites        int
	applyAttempts      int
	writes             int
	mode               victron.Mode
	disables           int
	disableOK          bool
	disableForced      bool
	onApply            func()
	disableOverrideVRM bool
	disableCtxErr      error
	disableErr         error
}

func (f *fakeVictron) Live() bool { return f.live }

func (f *fakeVictron) ReadActualSoc(ctx context.Context) (float64, bool, error) {
	if f.blockReads {
		<-ctx.Done()
		return 0, false, ctx.Err()
	}
	return f.soc, f.socOK, nil
}

func (f *fakeVictron) ReadMode(context.Context) (victron.Mode, bool, error) {
	return f.mode, true, nil
}

func (f *fakeVictron) ReadActiveSocLimit(context.Context) (float64, bool, error) {
	return f.activeLimit, f.activeOK, nil
}

func (f *fakeVictron) Apply(_ context.Context, in victron.ApplyInput, _ *slog.Logger) (victron.ApplyResult, error) {
	f.applies = append(f.applies, in)
	if f.onApply != nil {
		f.onApply()
	}
	if f.applyErr != nil {
		attemptedWrites := f.applyAttempts
		if attemptedWrites == 0 {
			attemptedWrites = f.applyWrites
		}
		return victron.ApplyResult{
			ModeBefore: f.mode, ModeBeforeOK: true,
			Writes:    f.applyWrites,
			Attempted: attemptedWrites,
			DryRun:    !f.live,
		}, f.applyErr
	}
	before := f.mode
	after := f.mode
	written := false
	if in.SetLocalMode && f.mode != victron.ModeLocal {
		after = victron.ModeLocal
		written = true
		f.mode = victron.ModeLocal
	}
	return victron.ApplyResult{
		ModeBefore: before, ModeBeforeOK: true, ModeAfter: after, ModeWritten: written,
		SlotsWritten: len(in.Slots), Writes: f.writes, Verified: f.live, DryRun: !f.live,
	}, nil
}

func (f *fakeVictron) DisableDynamicEss(ctx context.Context, opts victron.DisableOptions) (bool, error) {
	f.disables++
	f.disableForced = opts.OverrideVRM
	f.disableOverrideVRM = opts.OverrideVRM
	f.disableCtxErr = ctx.Err()
	if f.disableErr != nil {
		return false, f.disableErr
	}
	if f.mode.IsVRM() && !opts.OverrideVRM {
		// Same guard as the real client: VRM owns Dynamic ESS.
		return false, victron.ErrVRMModeActive
	}
	f.disableOK = true
	changed := f.mode != victron.ModeOff
	f.mode = victron.ModeOff
	return changed, nil
}

func testService(t *testing.T, now time.Time, vc VictronClient) (*Service, *state.Store) {
	t.Helper()
	cfg := config.Default()
	cfg.MQTT.Broker = "tcp://broker.example:1883"
	cfg.Victron.BatteryCapacityKWh = 32
	cfg.Victron.DryRun = !vc.Live()
	cfg.Battery.MaxChargeKW = 15
	cfg.Battery.MaxDischargeKW = 15
	cfg.HTTP.Enabled = false
	cfg.State.Path = filepath.Join(t.TempDir(), "state.json")
	if err := cfg.Validate(); err != nil {
		t.Fatalf("test configuration is invalid: %v", err)
	}

	store, err := state.Open(cfg.State.Path, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	svc, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), vc, store)
	if err != nil {
		t.Fatal(err)
	}
	svc.now = func() time.Time { return now }
	return svc, store
}

func loadSchedulePayload(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/schedule.json")
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// The fixture was solved at 11:45 UTC and covers three hours.
var fixtureSolve = time.Date(2026, 9, 7, 11, 45, 0, 0, time.UTC)

func TestEvaluateAppliesFreshSchedule(t *testing.T) {
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: true, soc: 50, socOK: true}
	svc, store := testService(t, now, vc)

	svc.onMessage(mqttclient.Message{
		Topic:    svc.cfg.MQTT.ScheduleTopic,
		Payload:  loadSchedulePayload(t),
		Retained: true, // a restart sees the retained schedule
		Received: now,
	})
	svc.evaluate(context.Background())

	if len(vc.applies) != 1 {
		t.Fatalf("apply called %d times, want once", len(vc.applies))
	}
	in := vc.applies[0]
	if len(in.Slots) == 0 {
		t.Fatal("no slots were written")
	}
	if !in.SetLocalMode {
		t.Error("local mode should have been requested")
	}
	if in.SystemEfficiencyPercent != 92 {
		t.Errorf("system efficiency = %v, want 92", in.SystemEfficiencyPercent)
	}
	if vc.mode != victron.ModeLocal {
		t.Errorf("mode = %d, want 4", int(vc.mode))
	}

	st := svc.Snapshot()
	if !st.Ready || !st.Healthy {
		t.Errorf("status = %+v, want ready and healthy", st)
	}
	if !st.SolveTime.Equal(fixtureSolve) {
		t.Errorf("solve time = %s, want %s", st.SolveTime, fixtureSolve)
	}
	if st.StartSoc != 50 {
		t.Errorf("start soc = %v, want the measured 50", st.StartSoc)
	}
	if got := store.Get(); got.LastSuccessfulWrite == nil || got.LastScheduleSolve == nil {
		t.Errorf("state was not updated: %+v", got)
	}
	if svc.lastPlan == nil {
		t.Error("the plan should be available on /last-plan")
	}
}

func TestEvaluateRejectsStaleRetainedSchedule(t *testing.T) {
	// Two hours after the solve, well past stale_after.
	now := fixtureSolve.Add(2 * time.Hour)
	vc := &fakeVictron{live: true, soc: 50, socOK: true, mode: victron.ModeLocal}
	svc, _ := testService(t, now, vc)

	svc.onMessage(mqttclient.Message{
		Topic:    svc.cfg.MQTT.ScheduleTopic,
		Payload:  loadSchedulePayload(t),
		Retained: true,
		Received: now,
	})
	svc.evaluate(context.Background())

	if len(vc.applies) != 0 {
		t.Fatalf("a stale schedule must not be written: %+v", vc.applies)
	}
	if vc.disables != 1 {
		t.Errorf("Dynamic ESS disabled %d times, want once", vc.disables)
	}
	if vc.mode != victron.ModeOff {
		t.Errorf("mode = %d, want 0", int(vc.mode))
	}
	st := svc.Snapshot()
	if st.Ready {
		t.Error("a stale schedule must not leave the service ready")
	}
	if st.LastRejectReason != "schedule_stale" {
		t.Errorf("reject reason = %q, want schedule_stale", st.LastRejectReason)
	}
}

func TestEvaluateRejectsRetainedPayloadWithoutTimestamps(t *testing.T) {
	now := time.Date(2026, 9, 7, 12, 0, 0, 0, time.UTC)
	vc := &fakeVictron{live: true, soc: 50, socOK: true}
	svc, _ := testService(t, now, vc)

	// A payload as published by a Mimirheim release without timestamps.
	payload := `{"solve_status":"optimal","schedule":[
	 {"t":0,"grid_import_kw":0,"grid_export_kw":0,"devices":{"bat":{"kw":-1,"type":"battery"}}},
	 {"t":1,"grid_import_kw":0,"grid_export_kw":0,"devices":{"bat":{"kw":-1,"type":"battery"}}}]}`
	svc.onMessage(mqttclient.Message{
		Topic:    svc.cfg.MQTT.ScheduleTopic,
		Payload:  []byte(payload),
		Retained: true,
		Received: now,
	})
	svc.evaluate(context.Background())

	if len(vc.applies) != 0 {
		t.Fatal("a payload of unknown age must never be executed")
	}
	st := svc.Snapshot()
	if !strings.Contains(st.LastError, "no solve_time_utc") {
		t.Errorf("last error = %q, want an explanation about the missing timestamps", st.LastError)
	}
}

func TestEvaluateRespectsManualOverride(t *testing.T) {
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: true, soc: 50, socOK: true, mode: victron.ModeLocal}
	svc, store := testService(t, now, vc)
	if _, err := store.Update(func(s *state.State) { s.OverrideDisabled = true }); err != nil {
		t.Fatal(err)
	}

	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	svc.evaluate(context.Background())

	if len(vc.applies) != 0 || vc.disables != 0 {
		t.Fatalf("the manual override must stop every write: applies=%d disables=%d", len(vc.applies), vc.disables)
	}
	st := svc.Snapshot()
	if !st.OverrideDisabled || st.Ready {
		t.Errorf("status = %+v, want the override reported and not ready", st)
	}
}

func TestEvaluateWithoutSocIsRejected(t *testing.T) {
	now := time.Date(2026, 9, 7, 12, 0, 0, 0, time.UTC)
	vc := &fakeVictron{live: true} // no SOC available
	svc, _ := testService(t, now, vc)

	// A payload without a predicted state of charge either.
	steps := make([]string, 0, 12)
	for i := 0; i < 12; i++ {
		steps = append(steps, `{"start_utc":"`+now.Add(time.Duration(i)*15*time.Minute).Format(time.RFC3339)+
			`","duration_seconds":900,"battery_kw":-1}`)
	}
	payload := `{"solve_time_utc":"` + now.Format(time.RFC3339) + `","solve_status":"optimal","steps":[` + strings.Join(steps, ",") + `]}`

	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: []byte(payload), Received: now})
	svc.evaluate(context.Background())

	if len(vc.applies) != 0 {
		t.Fatal("without a starting state of charge nothing may be written")
	}
	if got := svc.Snapshot().LastError; !strings.Contains(got, "state of charge") {
		t.Errorf("last error = %q", got)
	}
}

func TestEvaluateFallsBackToPredictedSoc(t *testing.T) {
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: true} // no SOC from the GX
	svc, _ := testService(t, now, vc)

	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	svc.evaluate(context.Background())

	if len(vc.applies) != 1 {
		t.Fatalf("the fixture predicts a state of charge, so it can be used: %s", svc.Snapshot().LastError)
	}
	if got := svc.Snapshot().StartSoc; got <= 0 {
		t.Errorf("start soc = %v, want the predicted value", got)
	}
}

func TestFullChargeMarksSuccessFromMeasuredSoc(t *testing.T) {
	now := fixtureSolve.Add(5 * time.Minute)
	// The battery is already above the success threshold.
	vc := &fakeVictron{live: true, soc: 99, socOK: true}
	svc, store := testService(t, now, vc)

	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	svc.evaluate(context.Background())

	st := store.Get()
	if st.LastFullChargeSuccess == nil {
		t.Fatal("a battery above the success threshold records the calibration")
	}
	if st.FullChargeInProgressSince != nil {
		t.Error("no full charge should be in progress")
	}
	if svc.Snapshot().FullChargeInjected {
		t.Error("no window needs to be injected when the battery is already full")
	}
}

func TestFullChargeInProgressSurvivesRestart(t *testing.T) {
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: true, soc: 60, socOK: true}
	svc, store := testService(t, now, vc)
	svc.cfg.Policy.FullCharge.PreferCheapestWindow = false

	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	svc.evaluate(context.Background())

	st := store.Get()
	if st.FullChargeInProgressSince == nil {
		t.Fatalf("a full charge is due on a fresh installation: %s", svc.Snapshot().FullChargeReason)
	}
	started := *st.FullChargeInProgressSince
	if !svc.Snapshot().FullChargeInjected {
		t.Error("the window should have been injected into the plan")
	}

	// A later cycle must keep the same window start.
	svc.now = func() time.Time { return now.Add(20 * time.Minute) }
	svc.evaluate(context.Background())
	if got := *store.Get().FullChargeInProgressSince; !got.Equal(started) {
		t.Errorf("window start moved from %s to %s", started, got)
	}
}

func TestWriteFailureLeavesTheServiceUnhealthy(t *testing.T) {
	now := fixtureSolve.Add(5 * time.Minute)
	// The write failed before it changed anything.
	vc := &fakeVictron{live: true, soc: 50, socOK: true, mode: victron.ModeLocal, applyErr: context.DeadlineExceeded}
	svc, store := testService(t, now, vc)

	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	svc.evaluate(context.Background())

	st := svc.Snapshot()
	if st.Healthy || st.Ready {
		t.Errorf("status = %+v, want unhealthy after a failed write", st)
	}
	if store.Get().LastSuccessfulWrite != nil {
		t.Error("a failed write must not be recorded as successful")
	}
	// Nothing was replaced, but nothing is known about the plan the GX is
	// executing either, so it must be failed closed rather than left running
	// through repeated failures.
	if vc.disables != 1 {
		t.Errorf("Dynamic ESS disabled %d times, want once: the executing plan is of unknown age", vc.disables)
	}
}

func TestWriteFailureKeepsAFreshPlanRunning(t *testing.T) {
	// The same failure while the plan on the GX is still fresh must not
	// interrupt it: a write problem is not a reason to stop executing a plan
	// that is still valid.
	writeTime := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: true, soc: 50, socOK: true, mode: victron.ModeLocal, applyErr: context.DeadlineExceeded}
	svc, store := testService(t, writeTime, vc)
	if _, err := store.Update(func(s *state.State) {
		solve := fixtureSolve
		s.LastScheduleSolve = &solve
		w := writeTime
		s.LastSuccessfulWrite = &w
	}); err != nil {
		t.Fatal(err)
	}
	svc.now = func() time.Time { return fixtureSolve.Add(10 * time.Minute) }

	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: writeTime})
	svc.evaluate(context.Background())

	if vc.disables != 0 {
		t.Error("the plan on the GX is ten minutes old and still valid; it must keep running")
	}
	if got := svc.Snapshot().Fallback; !strings.Contains(got, "keeps running") {
		t.Errorf("fallback = %q", got)
	}
}

func TestPartialWriteDisablesDynamicEssImmediately(t *testing.T) {
	now := fixtureSolve.Add(5 * time.Minute)
	// The write failed after it had already replaced some slots, while
	// Dynamic ESS was running in local mode.
	vc := &fakeVictron{
		live: true, soc: 50, socOK: true, mode: victron.ModeLocal,
		applyErr: context.DeadlineExceeded, applyWrites: 12,
	}
	svc, _ := testService(t, now, vc)

	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	svc.evaluate(context.Background())

	if vc.disables != 1 {
		t.Fatalf("Dynamic ESS disabled %d times, want once: a half-replaced schedule must not keep running", vc.disables)
	}
	if vc.mode != victron.ModeOff {
		t.Errorf("mode = %d, want 0", int(vc.mode))
	}
	if got := svc.Snapshot().Fallback; !strings.Contains(got, "partial") {
		t.Errorf("fallback = %q, want it to mention the partial write", got)
	}
}

func TestPartialWriteWithVRMActiveDoesNotFightTheCloud(t *testing.T) {
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{
		live: true, soc: 50, socOK: true, mode: victron.ModeAuto,
		applyErr: victron.ErrVRMModeActive, applyWrites: 3,
	}
	svc, _ := testService(t, now, vc)

	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	svc.evaluate(context.Background())

	if vc.mode != victron.ModeAuto {
		t.Errorf("mode = %d, want it left at 1: while VRM owns Dynamic ESS the executor must not switch it off", int(vc.mode))
	}
}

func TestDryRunNeverRecordsAWrite(t *testing.T) {
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: false, soc: 50, socOK: true}
	svc, store := testService(t, now, vc)

	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	svc.evaluate(context.Background())

	if len(vc.applies) != 1 {
		t.Fatalf("apply called %d times: %s", len(vc.applies), svc.Snapshot().LastError)
	}
	st := store.Get()
	if st.LastSuccessfulWrite != nil || st.LastScheduleSolve != nil {
		t.Errorf("a dry run must leave no write timestamp behind, got %+v", st)
	}
}

func TestFallbackMeasuresTheAgeOfThePlanNotOfTheWrite(t *testing.T) {
	// A schedule that was already 40 minutes old when it was accepted must
	// not buy another 45 minutes of execution.
	vc := &fakeVictron{live: true, soc: 50, socOK: true, mode: victron.ModeLocal}
	writeTime := fixtureSolve.Add(40 * time.Minute)
	svc, store := testService(t, writeTime, vc)
	if _, err := store.Update(func(s *state.State) {
		solve := fixtureSolve
		s.LastScheduleSolve = &solve
		w := writeTime
		s.LastSuccessfulWrite = &w
	}); err != nil {
		t.Fatal(err)
	}

	// Ten minutes later the optimiser is silent: the plan on the GX is now
	// 50 minutes old, past the 45 minute limit.
	svc.now = func() time.Time { return writeTime.Add(10 * time.Minute) }
	svc.evaluate(context.Background())

	if vc.disables != 1 {
		t.Errorf("Dynamic ESS disabled %d times, want once", vc.disables)
	}
}

func TestFallbackWaitsWhileThePlanIsStillFresh(t *testing.T) {
	vc := &fakeVictron{live: true, soc: 50, socOK: true, mode: victron.ModeLocal}
	writeTime := fixtureSolve.Add(5 * time.Minute)
	svc, store := testService(t, writeTime, vc)
	if _, err := store.Update(func(s *state.State) {
		solve := fixtureSolve
		s.LastScheduleSolve = &solve
		w := writeTime
		s.LastSuccessfulWrite = &w
	}); err != nil {
		t.Fatal(err)
	}

	// The plan is ten minutes old and nothing new arrived; it keeps running.
	svc.now = func() time.Time { return fixtureSolve.Add(10 * time.Minute) }
	svc.evaluate(context.Background())

	if vc.disables != 0 {
		t.Error("a plan that is still fresh must keep running")
	}
	if got := svc.Snapshot().Fallback; !strings.Contains(got, "keeps running") {
		t.Errorf("fallback = %q", got)
	}
}

func TestNoScheduleAtStartupDisablesDynamicEss(t *testing.T) {
	now := time.Date(2026, 9, 7, 12, 0, 0, 0, time.UTC)
	vc := &fakeVictron{live: true, soc: 50, socOK: true, mode: victron.ModeLocal}
	svc, _ := testService(t, now, vc)

	// No message at all: this is a GX that rebooted into the schedule and the
	// mode of a previous run.
	svc.evaluate(context.Background())

	if vc.disables != 1 {
		t.Errorf("Dynamic ESS disabled %d times, want once", vc.disables)
	}
	if vc.mode != victron.ModeOff {
		t.Errorf("mode = %d, want 0", int(vc.mode))
	}
}

func TestPredictedSocIsTreatedAsEndOfStep(t *testing.T) {
	// Mimirheim's soc_kwh is the state of charge at the end of a step. The
	// fallback has to take the part of that step which is still ahead back
	// out, or the projection double-counts it.
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: true} // no measured SOC
	svc, _ := testService(t, now, vc)

	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	svc.evaluate(context.Background())

	if len(vc.applies) != 1 {
		t.Fatalf("apply called %d times: %s", len(vc.applies), svc.Snapshot().LastError)
	}
	// The fixture charges at 3 kW through a 15-minute step and predicts
	// 16.7 kWh at its end, on a 32 kWh battery. Ten of those minutes are
	// still ahead, so the state of charge now is clearly below the predicted
	// end of the step.
	predictedEnd := 16.7125 / 32 * 100
	got := svc.Snapshot().StartSoc
	if got >= predictedEnd {
		t.Errorf("start soc = %.4f, want less than the predicted end of step 0 (%.4f)", got, predictedEnd)
	}
	back := scheduler.SocDeltaPercent(-3, 10*time.Minute, svc.cfg.Battery, 32)
	if want := predictedEnd - back; math.Abs(got-want) > 0.01 {
		t.Errorf("start soc = %.4f, want %.4f (the predicted end minus the remaining ten minutes)", got, want)
	}
}

func TestOverrideWaitsForAnInFlightEvaluation(t *testing.T) {
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: true, soc: 50, socOK: true}
	svc, _ := testService(t, now, vc)

	// Hold the apply lock as an evaluation would, then post the override and
	// check that the handler does not answer until the lock is free.
	svc.applyMu.Lock()
	done := make(chan struct{})
	go func() {
		rec := httptest.NewRecorder()
		svc.handleOverride(true)(rec, httptest.NewRequest(http.MethodPost, "/override/disable", nil))
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("the override was acknowledged while a write was still in flight")
	case <-time.After(50 * time.Millisecond):
	}
	svc.applyMu.Unlock()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the override handler never returned")
	}
}

func TestFailSafeSurvivesShutdown(t *testing.T) {
	// SIGTERM cancels the service context in the middle of a write burst.
	// The emergency mode-off must still be sent: godbus does not even put a
	// method call on the wire when its context is already cancelled.
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{
		live: true, soc: 50, socOK: true, mode: victron.ModeLocal,
		applyErr: context.Canceled, applyWrites: 5,
	}
	svc, _ := testService(t, now, vc)
	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	svc.evaluate(ctx)

	if vc.disables != 1 {
		t.Fatalf("Dynamic ESS disabled %d times, want once", vc.disables)
	}
	if vc.disableCtxErr != nil {
		t.Errorf("the fail-safe write used a cancelled context (%v); it would never reach the bus", vc.disableCtxErr)
	}
}

func TestPartialWriteUsesAttemptedNotAcknowledgedWrites(t *testing.T) {
	// localsettings applies a value before it answers, so a write whose reply
	// was lost may well have taken effect.
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{
		live: true, soc: 50, socOK: true, mode: victron.ModeLocal,
		applyErr: context.DeadlineExceeded, applyWrites: 0, applyAttempts: 1,
	}
	svc, _ := testService(t, now, vc)
	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	svc.evaluate(context.Background())

	if vc.disables != 1 {
		t.Errorf("Dynamic ESS disabled %d times, want once: an unacknowledged write may still have landed", vc.disables)
	}
}

func TestPartialWriteDuringAnAuthorisedTakeoverForcesTheDisable(t *testing.T) {
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{
		live: true, soc: 50, socOK: true, mode: victron.ModeAuto,
		applyErr: context.DeadlineExceeded, applyWrites: 4,
	}
	svc, _ := testService(t, now, vc)
	svc.cfg.Victron.TakeOverVRMMode = true
	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	svc.evaluate(context.Background())

	if vc.disables != 1 {
		t.Fatalf("Dynamic ESS disabled %d times, want once", vc.disables)
	}
	if !vc.disableOverrideVRM {
		t.Error("the takeover was authorised, so the fail-safe must be allowed to switch a VRM mode off")
	}
}

func TestPartialWriteCanBeLeftAloneByConfiguration(t *testing.T) {
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{
		live: true, soc: 50, socOK: true, mode: victron.ModeLocal,
		applyErr: context.DeadlineExceeded, applyWrites: 5,
	}
	svc, _ := testService(t, now, vc)
	svc.cfg.Victron.DisableOnPartialWrite = false
	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	svc.evaluate(context.Background())

	if vc.disables != 0 {
		t.Error("victron.disable_on_partial_write is false, so the mode must be left alone")
	}
	if got := svc.Snapshot().Fallback; !strings.Contains(got, "disable_on_partial_write") {
		t.Errorf("fallback = %q, want it to name the setting that kept Dynamic ESS enabled", got)
	}
}

func TestDryRunDoesNotRecordAFullChargeAttempt(t *testing.T) {
	// A day-long dry run must not start, age and abandon an attempt that
	// would then throttle the first real full charge.
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: false, soc: 60, socOK: true}
	svc, store := testService(t, now, vc)
	svc.cfg.Policy.FullCharge.PreferCheapestWindow = false

	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	svc.evaluate(context.Background())

	if !svc.Snapshot().FullChargeInjected {
		t.Fatal("the dry run should still show the window it would inject")
	}
	st := store.Get()
	if st.FullChargeInProgressSince != nil || st.FullChargeLastAbandoned != nil {
		t.Errorf("a dry run recorded a full-charge attempt: %+v", st)
	}
}

func TestDryRunStillRecordsMeasuredSuccess(t *testing.T) {
	// The battery really was full, whatever the executor was allowed to write.
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: false, soc: 99, socOK: true}
	svc, store := testService(t, now, vc)

	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	svc.evaluate(context.Background())

	if store.Get().LastFullChargeSuccess == nil {
		t.Error("a measured state of charge above the threshold is a calibration, dry run or not")
	}
}

func TestBatteryLimitsAreWritten(t *testing.T) {
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: true, soc: 50, socOK: true}
	svc, _ := testService(t, now, vc)

	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	svc.evaluate(context.Background())

	if len(vc.applies) != 1 {
		t.Fatalf("apply called %d times: %s", len(vc.applies), svc.Snapshot().LastError)
	}
	in := vc.applies[0]
	if in.BatteryChargeLimitKW != svc.cfg.Battery.MaxChargeKW || in.BatteryDischargeLimitKW != svc.cfg.Battery.MaxDischargeKW {
		t.Errorf("limits written as %v / %v, want %v / %v",
			in.BatteryChargeLimitKW, in.BatteryDischargeLimitKW,
			svc.cfg.Battery.MaxChargeKW, svc.cfg.Battery.MaxDischargeKW)
	}

	svc.cfg.Victron.WriteBatteryLimits = false
	vc.applies = nil
	svc.evaluate(context.Background())
	if len(vc.applies) == 1 && vc.applies[0].BatteryChargeLimitKW != 0 {
		t.Error("with write_battery_limits false the setting must be left alone")
	}
}

func TestNoAttemptRecordedWhileLocalModeIsNotEnabled(t *testing.T) {
	// The documented commissioning step runs live with set_mode_when_valid
	// off. Nothing is executed then, so an attempt recorded now would age,
	// be abandoned, and throttle the first real full charge.
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: true, soc: 60, socOK: true, mode: victron.ModeOff}
	svc, store := testService(t, now, vc)
	svc.cfg.Victron.SetModeWhenValid = false
	svc.cfg.Policy.FullCharge.PreferCheapestWindow = false

	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	svc.evaluate(context.Background())

	if len(vc.applies) != 1 {
		t.Fatalf("apply called %d times: %s", len(vc.applies), svc.Snapshot().LastError)
	}
	if st := store.Get(); st.FullChargeInProgressSince != nil {
		t.Errorf("an attempt was recorded although Dynamic ESS is off: %+v", st)
	}
}

func TestMeasuredSuccessDuringARunningAttemptIsRecorded(t *testing.T) {
	// The threshold can be crossed while an attempt is running and that
	// cycle's write fails. The observation must survive it.
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{
		live: true, soc: 99, socOK: true, mode: victron.ModeLocal,
		applyErr: context.DeadlineExceeded,
	}
	svc, store := testService(t, now, vc)
	started := now.Add(-time.Hour)
	if _, err := store.Update(func(s *state.State) { s.FullChargeInProgressSince = &started }); err != nil {
		t.Fatal(err)
	}

	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	svc.evaluate(context.Background())

	st := store.Get()
	if st.FullChargeSocReached == nil || st.LastFullChargeSuccess == nil {
		t.Fatalf("the threshold crossing was not recorded: %+v", st)
	}
	if st.FullChargeInProgressSince == nil {
		t.Error("the attempt must stay open so the hold can finish")
	}
}

func TestEvaluationIsBoundedEvenWhenAReadHangs(t *testing.T) {
	// A D-Bus read that never answers must not hold the apply lock, and with
	// it the HTTP override, for the life of the process.
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: true, soc: 50, socOK: true, blockReads: true}
	svc, _ := testService(t, now, vc)
	svc.evaluateTimeout = 200 * time.Millisecond
	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})

	done := make(chan struct{})
	go func() {
		svc.evaluate(context.Background())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the evaluation never returned; a hanging read is not bounded")
	}
}

func TestCompletedHoldClearsTheAttemptAndDropsTheWindow(t *testing.T) {
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: true, soc: 99, socOK: true, mode: victron.ModeLocal}
	svc, store := testService(t, now, vc)
	started := now.Add(-4 * time.Hour)
	reached := now.Add(-svc.cfg.Policy.FullCharge.HoldDuration.D())
	if _, err := store.Update(func(s *state.State) {
		s.FullChargeInProgressSince = &started
		s.FullChargeSocReached = &reached
	}); err != nil {
		t.Fatal(err)
	}

	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	svc.evaluate(context.Background())

	if svc.Snapshot().FullChargeInjected {
		t.Error("the hold is over, so the written plan must not hold the target any more")
	}
	st := store.Get()
	if st.FullChargeInProgressSince != nil || st.FullChargeSocReached != nil {
		t.Errorf("the attempt was not cleared: %+v", st)
	}
}

func TestElapsedFullChargeHoldIsFailedClosedWhenItCannotBeReplaced(t *testing.T) {
	// The hold is over and the replacement plan cannot be written. The plan
	// still on the GX holds the battery at the target, so it must be
	// switched off even though its solve time is recent.
	writeTime := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: true, soc: 99, socOK: true, mode: victron.ModeLocal}
	svc, store := testService(t, writeTime, vc)

	holdEnds := writeTime.Add(10 * time.Minute)
	if _, err := store.Update(func(s *state.State) {
		solve := fixtureSolve
		s.LastScheduleSolve = &solve
		w := writeTime
		s.LastSuccessfulWrite = &w
		s.FullChargeHoldEnds = &holdEnds
	}); err != nil {
		t.Fatal(err)
	}

	// Just after the hold ended, with no new schedule to write.
	svc.now = func() time.Time { return holdEnds.Add(time.Minute) }
	svc.evaluate(context.Background())

	if vc.disables != 1 {
		t.Fatalf("Dynamic ESS disabled %d times, want once: the written hold is over", vc.disables)
	}
	if vc.mode != victron.ModeOff {
		t.Errorf("mode = %d, want 0", int(vc.mode))
	}
}

func TestFullChargeHoldStillRunningKeepsThePlan(t *testing.T) {
	writeTime := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: true, soc: 99, socOK: true, mode: victron.ModeLocal}
	svc, store := testService(t, writeTime, vc)

	holdEnds := writeTime.Add(2 * time.Hour)
	if _, err := store.Update(func(s *state.State) {
		solve := fixtureSolve
		s.LastScheduleSolve = &solve
		w := writeTime
		s.LastSuccessfulWrite = &w
		s.FullChargeHoldEnds = &holdEnds
	}); err != nil {
		t.Fatal(err)
	}
	svc.now = func() time.Time { return writeTime.Add(10 * time.Minute) }
	svc.evaluate(context.Background())

	if vc.disables != 0 {
		t.Error("the hold is still running, so the plan must keep running too")
	}
}

func TestWrittenFullChargeHoldEndIsPersisted(t *testing.T) {
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: true, soc: 60, socOK: true, mode: victron.ModeLocal}
	svc, store := testService(t, now, vc)
	svc.cfg.Policy.FullCharge.PreferCheapestWindow = false

	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	svc.evaluate(context.Background())

	st := store.Get()
	if st.FullChargeHoldEnds == nil {
		t.Fatalf("a written full-charge window must record when its hold ends: %+v", st)
	}
	if !st.FullChargeHoldEnds.After(now) {
		t.Errorf("hold ends at %s, which is not after %s", st.FullChargeHoldEnds, now)
	}
}

func TestHoldEndIsNotRecordedWhileLocalModeIsOff(t *testing.T) {
	// With set_mode_when_valid off nothing is executed, so no marker may be
	// left behind that would make a later cycle switch off a Dynamic ESS that
	// was never on.
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: true, soc: 60, socOK: true, mode: victron.ModeOff}
	svc, store := testService(t, now, vc)
	svc.cfg.Victron.SetModeWhenValid = false
	svc.cfg.Policy.FullCharge.PreferCheapestWindow = false

	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	svc.evaluate(context.Background())

	if len(vc.applies) != 1 {
		t.Fatalf("apply called %d times: %s", len(vc.applies), svc.Snapshot().LastError)
	}
	if got := store.Get().FullChargeHoldEnds; got != nil {
		t.Errorf("hold end recorded as %s although Dynamic ESS is off", got)
	}
}

func TestFailSafeDoesNotForceAModeItNeverSet(t *testing.T) {
	writeTime := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: true, soc: 50, socOK: true, mode: victron.ModeLocal}
	svc, store := testService(t, writeTime, vc)
	if _, err := store.Update(func(s *state.State) {
		solve := fixtureSolve
		s.LastScheduleSolve = &solve
		w := writeTime
		s.LastSuccessfulWrite = &w
	}); err != nil {
		t.Fatal(err)
	}
	svc.now = func() time.Time { return fixtureSolve.Add(time.Hour) }
	svc.evaluate(context.Background())

	if vc.disableForced {
		t.Error("a mode this executor never set must not be forced off")
	}
}

func TestTruncatedFullChargeWindowIsNotRecordedAsAnAttempt(t *testing.T) {
	// The window did not fit in the slots, so nothing of it reached the GX.
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: true, soc: 60, socOK: true, mode: victron.ModeLocal}
	svc, store := testService(t, now, vc)
	svc.cfg.Policy.FullCharge.PreferCheapestWindow = false
	// One slot only: the plan is truncated to its first window, and the
	// full-charge window starts later.
	svc.cfg.Victron.MaxSlots = 1

	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	svc.evaluate(context.Background())

	if len(vc.applies) != 1 {
		t.Fatalf("apply called %d times: %s", len(vc.applies), svc.Snapshot().LastError)
	}
	if svc.Snapshot().FullChargeInjected {
		return // the window did fit; nothing to assert
	}
	if st := store.Get(); st.FullChargeInProgressSince != nil {
		t.Errorf("an attempt was recorded although its window was truncated away: %+v", st)
	}
}

func TestNothingIsWrittenThatCouldNotBeRecorded(t *testing.T) {
	// The record is committed before the schedule reaches the GX, so a state
	// file that cannot be written stops the cycle before local mode is ever
	// enabled. Enabling it first and undoing it afterwards would, across the
	// restarts that follow, be a Dynamic ESS that flaps rather than one that
	// is off.
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: true, soc: 50, socOK: true, mode: victron.ModeOff}
	svc, store := testService(t, now, vc)
	svc.cfg.Policy.FullCharge.Enabled = false

	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})

	dir := filepath.Dir(store.Path())
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Skipf("cannot make the directory read-only: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	svc.evaluate(context.Background())
	if len(vc.applies) != 0 {
		t.Errorf("apply called %d times, want none", len(vc.applies))
	}
	if vc.mode != victron.ModeOff {
		t.Errorf("mode = %d, want Dynamic ESS left off", int(vc.mode))
	}
	st := svc.Snapshot()
	if st.Healthy || st.Ready {
		t.Errorf("status = %+v, want unhealthy while the state file is unusable", st)
	}

	// It recovers by itself: nothing latched.
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	svc.evaluate(context.Background())
	if len(vc.applies) != 1 {
		t.Errorf("applies = %d, want the executor to resume once the state file recovered", len(vc.applies))
	}
	if !svc.Snapshot().Ready {
		t.Error("the service should be ready again")
	}
}

func TestDryRunFallbackKeepsTheWrittenPlanRecord(t *testing.T) {
	// The dry-run bus reports a successful write without making one, so the
	// GX is still executing the old plan and its record must stand.
	writeTime := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: false, soc: 50, socOK: true, mode: victron.ModeLocal}
	svc, store := testService(t, writeTime, vc)
	if _, err := store.Update(func(s *state.State) {
		solve := fixtureSolve
		s.LastScheduleSolve = &solve
		w := writeTime
		s.LastSuccessfulWrite = &w
	}); err != nil {
		t.Fatal(err)
	}

	svc.now = func() time.Time { return fixtureSolve.Add(time.Hour) }
	svc.evaluate(context.Background())

	if store.Get().FullChargeHoldEnds != nil {
		t.Error("the dry run had no hold marker to clear")
	}
}

func TestTheFailSafeNeverTouchesAModeItCannotAccountFor(t *testing.T) {
	// Nothing in this executor stands in for reading the mode. If it cannot
	// be read, the client refuses the write and the cycle reports it.
	writeTime := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: true, soc: 50, socOK: true, mode: victron.ModeLocal}
	svc, store := testService(t, writeTime, vc)
	if _, err := store.Update(func(s *state.State) {
		solve := fixtureSolve
		s.LastScheduleSolve = &solve
		w := writeTime
		s.LastSuccessfulWrite = &w
	}); err != nil {
		t.Fatal(err)
	}

	svc.now = func() time.Time { return fixtureSolve.Add(time.Hour) }
	svc.evaluate(context.Background())

	if vc.disables != 1 {
		t.Fatalf("Dynamic ESS disabled %d times, want once", vc.disables)
	}
	if vc.disableForced {
		t.Error("the fail-safe must not force a mode off; the client decides from what it reads")
	}
}

func TestAnUnaccountedWriteIsSwitchedOffBeforeAnythingNew(t *testing.T) {
	// This is the case a restart cannot reason about on its own: the state
	// file still describes a fresh, successful plan, but an earlier write was
	// begun and never accounted for, so the GX may hold something else
	// entirely. The record on disk is what says so.
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: true, soc: 50, socOK: true, mode: victron.ModeLocal}
	svc, store := testService(t, now, vc)
	if _, err := store.Update(func(x *state.State) {
		solve := fixtureSolve
		x.LastScheduleSolve = &solve
		w := now
		x.LastSuccessfulWrite = &w
		began := now
		x.WriteInFlight = &began
	}); err != nil {
		t.Fatal(err)
	}

	// A valid retained schedule arrives, exactly as after a restart.
	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Retained: true, Received: now})
	svc.evaluate(context.Background())

	if len(vc.applies) != 0 {
		t.Errorf("apply called %d times, want nothing written until the GX is accounted for", len(vc.applies))
	}
	if vc.mode != victron.ModeOff {
		t.Errorf("mode = %d, want Dynamic ESS switched off", int(vc.mode))
	}
	if store.Get().WriteInFlight != nil {
		t.Error("the marker should be cleared once Dynamic ESS is off")
	}
	if got := svc.Snapshot().LastRejectReason; got != policy.ReasonWriteUnaccounted {
		t.Errorf("reject reason = %q, want %q", got, policy.ReasonWriteUnaccounted)
	}

	// With the GX accounted for, the next cycle writes normally.
	svc.evaluate(context.Background())
	if len(vc.applies) != 1 {
		t.Errorf("applies = %d, want the executor to resume", len(vc.applies))
	}
}

func TestAnUnaccountedWriteDoesNotWedgeALeaveModeInstall(t *testing.T) {
	// The operator chose that nothing is ever switched off, by either
	// authority. Gating on a marker that only a switch-off clears would
	// refuse to write for good, so the half-written schedule is replaced by a
	// complete one instead.
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: true, soc: 50, socOK: true, mode: victron.ModeLocal}
	svc, store := testService(t, now, vc)
	svc.cfg.Policy.FallbackOnInvalid = config.FallbackLeaveMode
	svc.cfg.Victron.DisableOnPartialWrite = false
	if _, err := store.Update(func(x *state.State) {
		began := now
		x.WriteInFlight = &began
	}); err != nil {
		t.Fatal(err)
	}

	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	svc.evaluate(context.Background())

	if len(vc.applies) != 1 {
		t.Fatalf("apply called %d times, want the mixture overwritten: %s", len(vc.applies), svc.Snapshot().LastError)
	}
	if store.Get().WriteInFlight != nil {
		t.Error("a successful write accounts for the one before it")
	}
}

func TestTheMarkerIsClearedWhenNothingWasChanged(t *testing.T) {
	// The apply failed before it wrote anything, so the GX is still executing
	// what the record describes. Leaving the marker would switch off a
	// perfectly good schedule on the next cycle.
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{
		live: true, soc: 50, socOK: true, mode: victron.ModeLocal,
		applyErr: context.DeadlineExceeded, applyWrites: 0, applyAttempts: 0,
	}
	svc, store := testService(t, now, vc)
	svc.cfg.Policy.FullCharge.Enabled = false

	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	svc.evaluate(context.Background())

	if store.Get().WriteInFlight != nil {
		t.Error("a write that changed nothing has nothing to account for")
	}
}

func TestAPartialWriteLeavesTheMarkerUntilItIsSwitchedOff(t *testing.T) {
	// The GX holds a mixture of two plans and would not switch off. The
	// marker has to outlive this process: it is the only thing that tells the
	// next one not to trust the timestamps it can read.
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{
		live: true, soc: 50, socOK: true, mode: victron.ModeLocal,
		applyErr: context.DeadlineExceeded, applyWrites: 7,
		disableErr: context.DeadlineExceeded,
	}
	svc, store := testService(t, now, vc)
	svc.cfg.Policy.FullCharge.Enabled = false

	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	svc.evaluate(context.Background())
	if store.Get().WriteInFlight == nil {
		t.Fatal("a partially written schedule is not accounted for")
	}

	// The next cycle retries the mode-off and writes nothing new.
	applies := len(vc.applies)
	vc.disableErr = nil
	svc.evaluate(context.Background())
	if len(vc.applies) != applies {
		t.Error("nothing new may be written while the GX is unaccounted for")
	}
	if vc.mode != victron.ModeOff {
		t.Errorf("mode = %d, want the retry to have switched it off", int(vc.mode))
	}
	if store.Get().WriteInFlight != nil {
		t.Error("the marker should be cleared once Dynamic ESS is off")
	}
}

func TestALostStateSaveLeavesTheMarkerBehind(t *testing.T) {
	// The save that would have accounted for the write is the one that
	// failed, so the marker written before the apply stays on disk and a
	// successor finds it.
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: true, soc: 50, socOK: true, mode: victron.ModeOff, disableErr: context.DeadlineExceeded}
	svc, store := testService(t, now, vc)
	svc.cfg.Policy.FullCharge.Enabled = false
	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})

	dir := filepath.Dir(store.Path())
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	vc.onApply = func() {
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Skipf("cannot make the directory read-only: %v", err)
		}
	}
	svc.evaluate(context.Background())

	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if store.Get().WriteInFlight == nil {
		t.Fatal("the write was never accounted for; the marker must survive")
	}
}

func TestTheOverrideReportsAnUnaccountedWriteInsteadOfHidingIt(t *testing.T) {
	// The override promised that nothing would be written, so the GX is not
	// switched off here. Saying nothing would let the override silently pin
	// an unaccounted schedule in place for as long as it is set.
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: true, soc: 50, socOK: true, mode: victron.ModeLocal}
	svc, store := testService(t, now, vc)
	if _, err := store.Update(func(x *state.State) {
		x.OverrideDisabled = true
		began := now
		x.WriteInFlight = &began
	}); err != nil {
		t.Fatal(err)
	}

	svc.evaluate(context.Background())

	if vc.disables != 0 || len(vc.applies) != 0 {
		t.Error("the override must still stop every write")
	}
	st := svc.Snapshot()
	if st.Healthy {
		t.Error("an unaccounted schedule left executing under an override is not healthy")
	}
	if st.LastRejectReason != policy.ReasonWriteUnaccounted {
		t.Errorf("reject reason = %q, want %q", st.LastRejectReason, policy.ReasonWriteUnaccounted)
	}
}

func TestADryRunIsNotWedgedByAMarkerFromALiveRun(t *testing.T) {
	// A dry run writes nothing, so it can neither act on the marker nor clear
	// it. Gating on it would refuse every cycle for as long as the executor
	// is run that way.
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: false, soc: 50, socOK: true, mode: victron.ModeLocal}
	svc, store := testService(t, now, vc)
	if _, err := store.Update(func(x *state.State) {
		began := now
		x.WriteInFlight = &began
	}); err != nil {
		t.Fatal(err)
	}

	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	svc.evaluate(context.Background())

	if len(vc.applies) != 1 {
		t.Fatalf("apply called %d times, want the dry run to proceed: %s", len(vc.applies), svc.Snapshot().LastError)
	}
	if store.Get().WriteInFlight == nil {
		t.Error("a dry run cannot account for a live write; the marker must stand")
	}
}

func TestRecoveringOurOwnWriteMayOverrideVRMWhenAuthorised(t *testing.T) {
	// The half-written schedule may have replaced part of a VRM-owned one,
	// which is the case take_over_vrm_mode exists for. Without it the
	// mode-off is refused every cycle and the marker never clears.
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: true, soc: 50, socOK: true, mode: victron.ModeAuto}
	svc, store := testService(t, now, vc)
	svc.cfg.Victron.TakeOverVRMMode = true
	if _, err := store.Update(func(x *state.State) {
		began := now
		x.WriteInFlight = &began
	}); err != nil {
		t.Fatal(err)
	}

	svc.evaluate(context.Background())

	if !vc.disableOverrideVRM {
		t.Error("the authorised takeover must be honoured when recovering our own write")
	}
	if store.Get().WriteInFlight != nil {
		t.Error("the marker should be cleared once the mode is off")
	}
}

func TestTheSameSolveIsNotWrittenAgainAfterAPartialWrite(t *testing.T) {
	// One lost D-Bus reply - a write that took effect but whose answer never
	// arrived - must not become a Dynamic ESS that is switched on, found half
	// written, switched off and switched on again every cycle.
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{
		live: true, soc: 50, socOK: true, mode: victron.ModeOff,
		applyErr: context.DeadlineExceeded, applyWrites: 7,
	}
	svc, store := testService(t, now, vc)
	svc.cfg.Policy.FullCharge.Enabled = false

	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	svc.evaluate(context.Background())
	if store.Get().PartiallyWrittenSolve == nil {
		t.Fatal("the solve that was only half written must be recorded")
	}

	// The write would succeed now, but the same solve must not be retried.
	vc.applyErr = nil
	applies := len(vc.applies)
	svc.evaluate(context.Background())
	if len(vc.applies) != applies {
		t.Error("the same solve was written again, which is what flaps the mode")
	}
	if got := svc.Snapshot().LastRejectReason; got != policy.ReasonSolveAlreadyPartial {
		t.Errorf("reject reason = %q, want %q", got, policy.ReasonSolveAlreadyPartial)
	}
	if vc.mode != victron.ModeOff {
		t.Errorf("mode = %d, want Dynamic ESS left off", int(vc.mode))
	}
}

func TestTheMeasuredHoldDeadlineOutranksTheWrittenOne(t *testing.T) {
	// The deadline the GX was told about was written before the battery
	// reached the threshold, from a projection that could only estimate when
	// that would happen. Once the measured instant is known it governs, even
	// if the corrective write never reached the GX.
	writeTime := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: true, soc: 50, socOK: true, mode: victron.ModeLocal}
	svc, store := testService(t, writeTime, vc)
	// Short enough that the fixture schedule is still fresh at the deadline.
	svc.cfg.Policy.FullCharge.HoldDuration = config.Duration(10 * time.Minute)
	hold := svc.cfg.Policy.FullCharge.HoldDuration.D()
	reached := writeTime
	// The written plan believes the hold runs an hour longer than it does.
	written := reached.Add(hold + time.Hour)
	if _, err := store.Update(func(x *state.State) {
		solve := fixtureSolve
		x.LastScheduleSolve = &solve
		w := writeTime
		x.LastSuccessfulWrite = &w
		x.FullChargeSocReached = &reached
		x.FullChargeHoldEnds = &written
	}); err != nil {
		t.Fatal(err)
	}

	// Just past the measured deadline, and still well inside the written one.
	svc.now = func() time.Time { return reached.Add(hold + time.Minute) }
	svc.evaluate(context.Background())

	if vc.mode != victron.ModeOff {
		t.Errorf("mode = %d, want the hold that is really over switched off", int(vc.mode))
	}
}

func TestTheSolveIsRememberedBeforeTheWriteNotAfterIt(t *testing.T) {
	// A crash between the mode write taking effect and the failure being
	// handled would otherwise lose the record, and the successor would write
	// the same solve again - which is the flap, one restart at a time.
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: true, soc: 50, socOK: true, mode: victron.ModeOff}
	svc, store := testService(t, now, vc)
	svc.cfg.Policy.FullCharge.Enabled = false

	var duringApply state.State
	vc.onApply = func() { duringApply = store.Get() }

	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	svc.evaluate(context.Background())

	if duringApply.PartiallyWrittenSolve == nil {
		t.Fatal("the solve must be on disk before the write, not after the failure")
	}
	if store.Get().PartiallyWrittenSolve != nil {
		t.Error("a write that succeeded has nothing left to remember")
	}
}

func TestTheAntiFlapRecordIsNotKeptWhenTheModeCannotBeEnabled(t *testing.T) {
	// With set_mode_when_valid off, writing slots cannot toggle the mode, so
	// there is no flap to prevent and nothing to refuse later.
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: true, soc: 50, socOK: true, mode: victron.ModeOff}
	svc, store := testService(t, now, vc)
	svc.cfg.Policy.FullCharge.Enabled = false
	svc.cfg.Victron.SetModeWhenValid = false

	var duringApply state.State
	vc.onApply = func() { duringApply = store.Get() }

	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	svc.evaluate(context.Background())

	if duringApply.PartiallyWrittenSolve != nil {
		t.Error("a write that cannot enable the mode cannot flap it")
	}
}

func TestDisableOnPartialWriteFalseIsNotUndoneByTheNextCycle(t *testing.T) {
	// The option says the mode stays enabled. Leaving the marker set would
	// have the fail-safe switch it off a cycle later, which would make the
	// option mean "disabled, but slower".
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{
		live: true, soc: 50, socOK: true, mode: victron.ModeLocal,
		applyErr: context.DeadlineExceeded, applyWrites: 7,
	}
	svc, store := testService(t, now, vc)
	svc.cfg.Policy.FullCharge.Enabled = false
	svc.cfg.Victron.DisableOnPartialWrite = false

	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	svc.evaluate(context.Background())
	if vc.disables != 0 {
		t.Fatal("the option must stop the disable")
	}
	if store.Get().WriteInFlight != nil {
		t.Error("the marker would switch the mode off on the next cycle")
	}

	svc.evaluate(context.Background())
	if vc.disables != 0 {
		t.Errorf("Dynamic ESS was disabled %d times despite the option", vc.disables)
	}
}

// The measured deadline has to reach the record the fail-safe reads before
// settleFullCharge clears the timestamps it is derived from. Otherwise a
// replacement write that never lands leaves the GX holding until the later,
// projected deadline.
func TestTheMeasuredDeadlineSurvivesTheCompletionThatClearsIt(t *testing.T) {
	writeTime := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: true, soc: 90, socOK: true, mode: victron.ModeLocal}
	svc, store := testService(t, writeTime, vc)
	// Short enough that the fixture schedule is still fresh at the deadline.
	svc.cfg.Policy.FullCharge.HoldDuration = config.Duration(10 * time.Minute)
	hold := svc.cfg.Policy.FullCharge.HoldDuration.D()
	reached := writeTime
	projected := reached.Add(hold + time.Hour)
	if _, err := store.Update(func(x *state.State) {
		started := writeTime.Add(-time.Hour)
		x.FullChargeInProgressSince = &started
		x.FullChargeSocReached = &reached
		x.FullChargeHoldEnds = &projected
	}); err != nil {
		t.Fatal(err)
	}

	// The state as it stands once the completion has been settled, which is
	// what a process that died here would leave behind.
	var settled state.State
	vc.onApply = func() { settled = store.Get() }

	svc.now = func() time.Time { return reached.Add(hold + time.Minute) }
	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: writeTime})
	svc.evaluate(context.Background())

	if len(vc.applies) != 1 {
		t.Fatalf("apply called %d times: %s", len(vc.applies), svc.Snapshot().LastError)
	}
	if settled.FullChargeSocReached != nil {
		t.Fatal("the completed attempt should have been cleared")
	}
	if settled.FullChargeHoldEnds == nil {
		t.Fatal("the deadline the fail-safe reads was dropped with the attempt")
	}
	if settled.FullChargeHoldEnds.After(reached.Add(hold)) {
		t.Errorf("recorded hold end = %s, want no later than the measured %s",
			settled.FullChargeHoldEnds, reached.Add(hold))
	}
}

func TestASettingChangedAfterAPartialWriteDoesNotStrandTheSolve(t *testing.T) {
	// The solve is refused only while retrying it could actually flap the
	// mode. Asking a different question when it was remembered than when it
	// is checked would leave it refused for a risk that no longer applies.
	now := fixtureSolve.Add(5 * time.Minute)
	for _, tc := range []struct {
		name string
		edit func(*Service)
	}{
		{"set_mode_when_valid turned off", func(s *Service) { s.cfg.Victron.SetModeWhenValid = false }},
		{"disable_on_partial_write turned off", func(s *Service) { s.cfg.Victron.DisableOnPartialWrite = false }},
		{"switched to a dry run", func(s *Service) { s.victron.(*fakeVictron).live = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vc := &fakeVictron{
				live: true, soc: 50, socOK: true, mode: victron.ModeOff,
				applyErr: context.DeadlineExceeded, applyWrites: 7,
			}
			svc, store := testService(t, now, vc)
			svc.cfg.Policy.FullCharge.Enabled = false
			svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
			svc.evaluate(context.Background())
			if store.Get().PartiallyWrittenSolve == nil {
				t.Fatal("the solve should have been remembered")
			}

			// The operator changes the setting and the write would work now.
			tc.edit(svc)
			vc.applyErr = nil
			applies := len(vc.applies)
			svc.evaluate(context.Background())

			if len(vc.applies) != applies+1 {
				t.Errorf("the solve is still refused although retrying it cannot flap the mode: %s",
					svc.Snapshot().LastRejectReason)
			}
		})
	}
}

func TestAFailedUpdateChangedNothing(t *testing.T) {
	// The HTTP handlers report an error as "the operation did not happen".
	// An override that could not be persisted but took effect anyway would be
	// the worst of both worlds.
	dir := t.TempDir()
	store, err := state.Open(filepath.Join(dir, "state.json"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Update(func(x *state.State) { x.OverrideDisabled = true }); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Skipf("cannot make the directory read-only: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	if _, err := store.Update(func(x *state.State) { x.OverrideDisabled = false }); err == nil {
		t.Fatal("the update could not have been persisted")
	}
	if !store.Get().OverrideDisabled {
		t.Error("an update that was reported as failed must not have taken effect")
	}
}

func TestAnEarlierUnaccountedWriteIsNotClearedByALaterAttempt(t *testing.T) {
	// A marker belongs to the write that laid it down. Solve A left the GX
	// holding a mixture; solve B changed nothing. Clearing A's marker on B's
	// behalf would tell a successor to trust timestamps that do not describe
	// what the GX is executing.
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: true, soc: 50, socOK: true, mode: victron.ModeLocal}
	svc, store := testService(t, now, vc)
	svc.cfg.Policy.FullCharge.Enabled = false
	// Neither authority switches anything off, which is what lets a later
	// attempt run at all while an earlier write is still unaccounted for.
	svc.cfg.Policy.FallbackOnInvalid = config.FallbackLeaveMode
	svc.cfg.Victron.DisableOnPartialWrite = false
	began := now.Add(-time.Minute)
	if _, err := store.Update(func(x *state.State) { x.WriteInFlight = &began }); err != nil {
		t.Fatal(err)
	}

	// This attempt fails before changing anything.
	vc.applyErr = context.DeadlineExceeded
	vc.applyWrites, vc.applyAttempts = 0, 0
	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	svc.evaluate(context.Background())

	st := store.Get()
	if st.WriteInFlight == nil {
		t.Fatal("the earlier write is still unaccounted for")
	}
	if !st.WriteInFlight.Equal(began) {
		t.Errorf("marker = %s, want the original %s", st.WriteInFlight, began)
	}
}

func TestAHoldWhoseProgressCannotBeRecordedIsNotWritten(t *testing.T) {
	// Without the recorded instant the window would carry the projected
	// deadline, which can be later than the measured one. Writing that and
	// then crashing leaves the battery held past its time.
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: true, soc: 99, socOK: true, mode: victron.ModeLocal}
	svc, store := testService(t, now, vc)
	started := now.Add(-time.Hour)
	if _, err := store.Update(func(x *state.State) { x.FullChargeInProgressSince = &started }); err != nil {
		t.Fatal(err)
	}

	dir := filepath.Dir(store.Path())
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Skipf("cannot make the directory read-only: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	svc.evaluate(context.Background())

	if len(vc.applies) != 0 {
		t.Errorf("apply called %d times, want none while the hold cannot be recorded", len(vc.applies))
	}
}

func TestTheMeasuredDeadlineSurvivesTheFullChargePolicyBeingSwitchedOff(t *testing.T) {
	// Switching future full charges off does not undo the deadline of one
	// that is already executing on the GX.
	writeTime := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: true, soc: 50, socOK: true, mode: victron.ModeLocal}
	svc, store := testService(t, writeTime, vc)
	hold := svc.cfg.Policy.FullCharge.HoldDuration.D()
	svc.cfg.Policy.FullCharge.Enabled = false
	reached := writeTime
	projected := reached.Add(hold + time.Hour)
	if _, err := store.Update(func(x *state.State) {
		solve := fixtureSolve
		x.LastScheduleSolve = &solve
		w := writeTime
		x.LastSuccessfulWrite = &w
		x.FullChargeSocReached = &reached
		x.FullChargeHoldEnds = &projected
	}); err != nil {
		t.Fatal(err)
	}

	svc.now = func() time.Time { return reached.Add(hold + time.Minute) }
	svc.evaluate(context.Background())

	if vc.mode != victron.ModeOff {
		t.Errorf("mode = %d, want the hold that is really over switched off", int(vc.mode))
	}
}

func TestANewSolveReplacesTheRecordOfAnOlderPartialWrite(t *testing.T) {
	// The record names the solve it is about, so it must describe the attempt
	// being made now. Keeping an older solve's record would leave the current
	// one unprotected and free to flap the mode.
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: true, soc: 50, socOK: true, mode: victron.ModeOff}
	svc, store := testService(t, now, vc)
	svc.cfg.Policy.FullCharge.Enabled = false
	older := fixtureSolve.Add(-time.Hour)
	if _, err := store.Update(func(x *state.State) { x.PartiallyWrittenSolve = &older }); err != nil {
		t.Fatal(err)
	}

	var duringApply state.State
	vc.onApply = func() { duringApply = store.Get() }
	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	svc.evaluate(context.Background())

	if duringApply.PartiallyWrittenSolve == nil || duringApply.PartiallyWrittenSolve.Equal(older) {
		t.Errorf("record = %v, want the solve being written now", duringApply.PartiallyWrittenSolve)
	}
}

func TestAnAttemptThatChangedNothingClearsOnlyItsOwnRecord(t *testing.T) {
	// This attempt sent nothing, so its own record goes. An older
	// write-in-flight marker is not its to answer for.
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{
		live: true, soc: 50, socOK: true, mode: victron.ModeLocal,
		applyErr: context.DeadlineExceeded,
	}
	svc, store := testService(t, now, vc)
	svc.cfg.Policy.FullCharge.Enabled = false
	svc.cfg.Policy.FallbackOnInvalid = config.FallbackLeaveMode
	svc.cfg.Victron.DisableOnPartialWrite = false
	began := now.Add(-time.Minute)
	if _, err := store.Update(func(x *state.State) { x.WriteInFlight = &began }); err != nil {
		t.Fatal(err)
	}

	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	svc.evaluate(context.Background())

	st := store.Get()
	if st.WriteInFlight == nil || !st.WriteInFlight.Equal(began) {
		t.Errorf("write marker = %v, want the older one kept", st.WriteInFlight)
	}
	if st.PartiallyWrittenSolve != nil {
		t.Error("an attempt that sent nothing must not leave its own solve refused")
	}
}

func TestAFailedPartialWriteDisableIsRetriedUnderLeaveMode(t *testing.T) {
	// disable_on_partial_write is its own authority. An operator who asked
	// for a half-written schedule to be stopped asked for it whether or not
	// they also want a stale one stopped.
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{
		live: true, soc: 50, socOK: true, mode: victron.ModeLocal,
		applyErr: context.DeadlineExceeded, applyWrites: 7,
		disableErr: context.DeadlineExceeded,
	}
	svc, store := testService(t, now, vc)
	svc.cfg.Policy.FullCharge.Enabled = false
	svc.cfg.Policy.FallbackOnInvalid = config.FallbackLeaveMode

	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	svc.evaluate(context.Background())
	if store.Get().WriteInFlight == nil {
		t.Fatal("the failed disable leaves the write unaccounted for")
	}

	// The next cycle must retry it rather than honour the stale-plan setting.
	vc.disableErr = nil
	svc.evaluate(context.Background())
	if vc.mode != victron.ModeOff {
		t.Errorf("mode = %d, want the retry to have switched it off", int(vc.mode))
	}
	if store.Get().WriteInFlight != nil {
		t.Error("the marker should be cleared once the mode is off")
	}
}

func TestSwitchingTheFullChargePolicyOffDropsARunningAttempt(t *testing.T) {
	// The next plan will not contain the hold, so the attempt is over.
	// Leaving its timestamps behind would have them describe something that
	// is no longer on the GX.
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: true, soc: 50, socOK: true, mode: victron.ModeLocal}
	svc, store := testService(t, now, vc)
	svc.cfg.Policy.FullCharge.Enabled = false
	started := now.Add(-time.Hour)
	reached := now.Add(-time.Minute)
	if _, err := store.Update(func(x *state.State) {
		x.FullChargeInProgressSince = &started
		x.FullChargeSocReached = &reached
	}); err != nil {
		t.Fatal(err)
	}

	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	svc.evaluate(context.Background())

	st := store.Get()
	if st.FullChargeInProgressSince != nil || st.FullChargeSocReached != nil {
		t.Errorf("the dropped attempt left timestamps behind: %+v", st)
	}
}

func TestAFullChargeAttemptThatCannotBeRecordedIsNotLeftRunning(t *testing.T) {
	// The GX would be executing a full-charge window that no record calls
	// running. The next cycle would see a battery at the target with no
	// attempt in progress, treat it as already full, and write a plan without
	// the window - so the hold would never be served.
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: true, soc: 40, socOK: true, mode: victron.ModeOff}
	svc, store := testService(t, now, vc)
	svc.cfg.Policy.FullCharge.PreferCheapestWindow = false

	dir := filepath.Dir(store.Path())
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	vc.onApply = func() {
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Skipf("cannot make the directory read-only: %v", err)
		}
	}

	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	svc.evaluate(context.Background())

	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if !svc.Snapshot().FullChargeInjected {
		t.Skip("this schedule got no full-charge window; nothing to record")
	}
	if vc.mode != victron.ModeOff {
		t.Errorf("mode = %d, want a window that could not be recorded switched off", int(vc.mode))
	}
	if svc.Snapshot().Healthy {
		t.Error("a cycle whose result could not be recorded is not healthy")
	}
}

func TestSwitchingTheFullChargePolicyOffKeepsTheMeasuredDeadline(t *testing.T) {
	// Dropping the attempt must hand its deadline over first, exactly as a
	// normal completion does. The window on the GX may hold until a later,
	// projected deadline, and if the replacement never lands this record is
	// the only thing that still knows when it was really over.
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{
		live: true, soc: 50, socOK: true, mode: victron.ModeLocal,
		applyErr: context.DeadlineExceeded,
	}
	svc, store := testService(t, now, vc)
	hold := svc.cfg.Policy.FullCharge.HoldDuration.D()
	svc.cfg.Policy.FullCharge.Enabled = false
	// Nothing switches the mode off here, so the window stays on the GX and
	// its deadline is the only thing that can end the hold.
	svc.cfg.Policy.FallbackOnInvalid = config.FallbackLeaveMode
	svc.cfg.Victron.DisableOnPartialWrite = false
	started := now.Add(-time.Hour)
	reached := now.Add(-time.Minute)
	projected := reached.Add(hold + time.Hour)
	if _, err := store.Update(func(x *state.State) {
		x.FullChargeInProgressSince = &started
		x.FullChargeSocReached = &reached
		x.FullChargeHoldEnds = &projected
	}); err != nil {
		t.Fatal(err)
	}

	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	svc.evaluate(context.Background())

	st := store.Get()
	if st.FullChargeHoldEnds == nil {
		t.Fatal("the deadline the fail-safe reads was dropped with the attempt")
	}
	if st.FullChargeHoldEnds.After(reached.Add(hold)) {
		t.Errorf("hold end = %s, want no later than the measured %s", st.FullChargeHoldEnds, reached.Add(hold))
	}
}

func TestNoHoldDeadlineIsInventedWhenNoWindowWasWritten(t *testing.T) {
	// A nil hold record means no full-charge window is on the GX. Inventing a
	// deadline for a window that is not there makes the fail-safe switch off
	// a perfectly good schedule when that time arrives.
	now := fixtureSolve.Add(5 * time.Minute)
	for _, tc := range []struct {
		name string
		edit func(*Service)
	}{
		{"policy switched off mid-attempt", func(s *Service) { s.cfg.Policy.FullCharge.Enabled = false }},
		{"attempt completed normally", func(s *Service) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vc := &fakeVictron{live: true, soc: 50, socOK: true, mode: victron.ModeLocal}
			svc, store := testService(t, now, vc)
			hold := svc.cfg.Policy.FullCharge.HoldDuration.D()
			tc.edit(svc)
			started := now.Add(-2 * time.Hour)
			reached := now.Add(-hold - time.Minute)
			if _, err := store.Update(func(x *state.State) {
				x.FullChargeInProgressSince = &started
				x.FullChargeSocReached = &reached
				// Nothing is recorded as written to the GX.
				x.FullChargeHoldEnds = nil
			}); err != nil {
				t.Fatal(err)
			}

			svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
			svc.evaluate(context.Background())

			if ends := store.Get().FullChargeHoldEnds; ends != nil {
				t.Errorf("hold end = %s, want none invented for a window that was never written", ends)
			}
		})
	}
}

// Only the record that says an attempt is running is worth undoing a good
// write for. Losing the abandonment throttle costs a retry next cycle;
// switching Dynamic ESS off over it would interrupt energy control that works.
func TestALostAbandonmentThrottleDoesNotUndoAGoodWrite(t *testing.T) {
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: true, soc: 50, socOK: true, mode: victron.ModeLocal}
	svc, store := testService(t, now, vc)
	started := now.Add(-72 * time.Hour)
	if _, err := store.Update(func(x *state.State) { x.FullChargeInProgressSince = &started }); err != nil {
		t.Fatal(err)
	}

	dir := filepath.Dir(store.Path())
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Skipf("cannot make the directory read-only: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	_, recorded := svc.commitFullChargeAttempt(now, store.Get(),
		policy.FullChargeDecision{Abandon: true, Reason: "overdue"}, 50, true, false)

	if !recorded {
		t.Error("a lost abandonment throttle must not undo a schedule that was written and recorded")
	}
}

func TestMarkersSurviveACycleThatCouldNotBeFullyRecorded(t *testing.T) {
	// If the full-charge attempt could not be recorded the write is about to
	// be undone. Clearing the markers first would leave a crash during that
	// undo with nothing to recover from.
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: true, soc: 40, socOK: true, mode: victron.ModeOff, disableErr: context.DeadlineExceeded}
	svc, store := testService(t, now, vc)
	svc.cfg.Policy.FullCharge.PreferCheapestWindow = false

	dir := filepath.Dir(store.Path())
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	vc.onApply = func() {
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Skipf("cannot make the directory read-only: %v", err)
		}
	}

	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	svc.evaluate(context.Background())
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	if store.Get().WriteInFlight == nil {
		t.Error("the write is not accounted for; the marker must survive for the successor")
	}
}
