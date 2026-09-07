package policy

import (
	"testing"
	"time"

	"github.com/nberlee/mimirheim-victron-executor/internal/config"
	"github.com/nberlee/mimirheim-victron-executor/internal/mimirheim"
	"github.com/nberlee/mimirheim-victron-executor/internal/state"
)

// pricedSchedule is a 12-hour schedule with a clear cheap window in the
// middle of the night.
func pricedSchedule(cheapAt time.Time) mimirheim.Schedule {
	sch := mimirheim.Schedule{SolveTime: now, SolveStatus: "optimal", StepSeconds: 3600}
	for i := 0; i < 12; i++ {
		start := now.Add(time.Duration(i) * time.Hour)
		price := 0.40
		if !start.Before(cheapAt) && start.Before(cheapAt.Add(4*time.Hour)) {
			price = 0.05
		}
		p := price
		sch.Steps = append(sch.Steps, mimirheim.Step{
			Start:       start,
			Duration:    time.Hour,
			PriceImport: &p,
		})
	}
	return sch
}

func TestFullChargeDisabled(t *testing.T) {
	cfg := testConfig()
	cfg.Policy.FullCharge.Enabled = false
	d := DecideFullCharge(cfg, state.State{}, goodSchedule(), now, 50, true)
	if d.Due || d.Window != nil {
		t.Fatalf("a disabled policy must do nothing: %+v", d)
	}
}

func TestFullChargeNotDue(t *testing.T) {
	cfg := testConfig()
	last := now.Add(-24 * time.Hour)
	d := DecideFullCharge(cfg, state.State{LastFullChargeSuccess: &last}, goodSchedule(), now, 50, true)
	if d.Due || d.Window != nil {
		t.Fatalf("a full charge one day ago with a 14-day interval is not due: %+v", d)
	}
	if want := last.Add(cfg.Policy.FullCharge.Interval.D()); !d.NextDue.Equal(want) {
		t.Errorf("next due = %s, want %s", d.NextDue, want)
	}
}

func TestFullChargeDueWithoutHistory(t *testing.T) {
	cfg := testConfig()
	cfg.Policy.FullCharge.PreferCheapestWindow = false
	d := DecideFullCharge(cfg, state.State{}, goodSchedule(), now, 50, true)
	if !d.Due || d.Window == nil {
		t.Fatalf("without a recorded calibration a full charge is due: %+v", d)
	}
	if !d.Window.Start.Equal(now) {
		t.Errorf("window start = %s, want now", d.Window.Start)
	}
	if d.Window.TargetSoc != cfg.Policy.FullCharge.TargetSoc {
		t.Errorf("target soc = %v", d.Window.TargetSoc)
	}
}

func TestFullChargeDueAfterInterval(t *testing.T) {
	cfg := testConfig()
	cfg.Policy.FullCharge.PreferCheapestWindow = false
	last := now.Add(-15 * 24 * time.Hour)
	d := DecideFullCharge(cfg, state.State{LastFullChargeSuccess: &last}, goodSchedule(), now, 50, true)
	if !d.Due || d.Window == nil {
		t.Fatalf("15 days after the last calibration a full charge is due: %+v", d)
	}
}

func TestFullChargeAlreadyFull(t *testing.T) {
	cfg := testConfig()
	d := DecideFullCharge(cfg, state.State{}, goodSchedule(), now, 99, true)
	if !d.Due {
		t.Fatal("the full charge is due")
	}
	if d.Window != nil {
		t.Fatalf("no window is needed when the battery is already at 99%%: %+v", d.Window)
	}
}

func TestFullChargePicksTheCheapestWindow(t *testing.T) {
	cfg := testConfig()
	cfg.Policy.FullCharge.PreferCheapestWindow = true
	cfg.Policy.FullCharge.HoldDuration = config.Duration(time.Hour)
	cfg.Policy.FullCharge.MaxDelayAfterDue = config.Duration(24 * time.Hour)
	cheap := now.Add(5 * time.Hour)

	d := DecideFullCharge(cfg, state.State{}, pricedSchedule(cheap), now, 80, true)
	if d.Window == nil {
		t.Fatal("a window should have been chosen")
	}
	if !d.Window.Start.Equal(cheap) {
		t.Errorf("window start = %s, want the cheap window at %s (reason %q)", d.Window.Start, cheap, d.Reason)
	}
	if d.Window.Reason != "cheapest window" {
		t.Errorf("reason = %q", d.Window.Reason)
	}
}

func TestFullChargeFallsBackWhenPricesAreMissing(t *testing.T) {
	cfg := testConfig()
	cfg.Policy.FullCharge.PreferCheapestWindow = true
	d := DecideFullCharge(cfg, state.State{}, goodSchedule(), now, 50, true)
	if d.Window == nil {
		t.Fatal("without prices the full charge must still happen")
	}
	if !d.Window.Start.Equal(now) {
		t.Errorf("window start = %s, want now", d.Window.Start)
	}
	if d.Window.Reason != "as soon as possible" {
		t.Errorf("reason = %q, want the immediate fallback", d.Window.Reason)
	}
}

func TestFullChargeInProgressKeepsItsStart(t *testing.T) {
	cfg := testConfig()
	started := now.Add(-30 * time.Minute)
	st := state.State{FullChargeInProgressSince: &started}
	d := DecideFullCharge(cfg, st, pricedSchedule(now.Add(5*time.Hour)), now, 80, true)
	if !d.Running {
		t.Fatal("the full charge is in progress")
	}
	if !d.Window.Start.Equal(started) {
		t.Errorf("window start = %s, want the original %s: the window must not slide", d.Window.Start, started)
	}
}

func TestFullChargeAbandonsAStuckAttempt(t *testing.T) {
	cfg := testConfig()
	started := now.Add(-72 * time.Hour)
	st := state.State{FullChargeInProgressSince: &started}
	d := DecideFullCharge(cfg, st, goodSchedule(), now, 50, true)
	if d.Window != nil {
		t.Fatalf("a three-day-old attempt must be abandoned: %+v", d)
	}
	if d.Reason == "" {
		t.Error("the decision should explain itself")
	}
}

func TestFullChargeForced(t *testing.T) {
	cfg := testConfig()
	cfg.Policy.FullCharge.PreferCheapestWindow = false
	last := now.Add(-time.Hour)
	st := state.State{LastFullChargeSuccess: &last, FullChargeForced: true}
	d := DecideFullCharge(cfg, st, goodSchedule(), now, 50, true)
	if !d.Due || d.Window == nil {
		t.Fatalf("a forced full charge ignores the interval: %+v", d)
	}
}

func TestFullChargeAbandonIsNotRetriedImmediately(t *testing.T) {
	cfg := testConfig()
	cfg.Policy.FullCharge.PreferCheapestWindow = false

	// A running attempt that took far too long is abandoned.
	started := now.Add(-72 * time.Hour)
	d := DecideFullCharge(cfg, state.State{FullChargeInProgressSince: &started}, goodSchedule(), now, 50, true)
	if !d.Abandon {
		t.Fatalf("the attempt should have been abandoned: %+v", d)
	}

	// With that recorded, the next cycles must leave the schedule alone,
	// otherwise a battery that never reports the success SOC would override
	// every optimiser plan forever.
	abandoned := now
	st := state.State{FullChargeLastAbandoned: &abandoned}
	d = DecideFullCharge(cfg, st, goodSchedule(), now.Add(time.Hour), 50, true)
	if d.Window != nil {
		t.Errorf("a new attempt started one hour after giving up: %+v", d.Window)
	}
	if d.NextDue.IsZero() {
		t.Error("the decision should say when it will try again")
	}

	// After the retry delay it tries again.
	d = DecideFullCharge(cfg, st, goodSchedule(), now.Add(5*24*time.Hour), 50, true)
	if d.Window == nil {
		t.Error("the retry delay expired, so a new attempt is due")
	}

	// An operator can always force one.
	st.FullChargeForced = true
	d = DecideFullCharge(cfg, st, goodSchedule(), now.Add(time.Hour), 50, true)
	if d.Window == nil {
		t.Error("a forced full charge must not be blocked by the retry delay")
	}
}

func TestOverdueAttemptWithAFullBatteryCountsAsSuccess(t *testing.T) {
	// The executor may simply not have been running when the battery reached
	// the threshold. That is a calibration, not a failure.
	cfg := testConfig()
	started := now.Add(-72 * time.Hour)
	st := state.State{FullChargeInProgressSince: &started}

	d := DecideFullCharge(cfg, st, goodSchedule(), now, 99, true)
	if d.Abandon {
		t.Fatalf("an overdue attempt with a full battery must not be abandoned: %+v", d)
	}
	if !d.Due || d.Window != nil {
		t.Errorf("decision = %+v, want due with no window so the caller records the success", d)
	}
}

func TestAbandonKeepsAForcedRequest(t *testing.T) {
	cfg := testConfig()
	started := now.Add(-72 * time.Hour)
	st := state.State{FullChargeInProgressSince: &started, FullChargeForced: true}
	d := DecideFullCharge(cfg, st, goodSchedule(), now, 50, true)
	if !d.Abandon {
		t.Fatalf("the attempt is overdue and the battery is not full: %+v", d)
	}
	// The service must not clear the flag, so the next cycle starts a fresh
	// attempt for the operator who asked for it.
	st.FullChargeInProgressSince = nil
	abandoned := now
	st.FullChargeLastAbandoned = &abandoned
	next := DecideFullCharge(cfg, st, goodSchedule(), now.Add(time.Minute), 50, true)
	if next.Window == nil {
		t.Error("a forced request must survive the abandonment and start a new attempt")
	}
}

func TestHoldCompletionStopsInjectingTheWindow(t *testing.T) {
	// The cycle that ends the hold must not write another full-charge window
	// first: if the service then stopped, the GX would keep holding the
	// target for the rest of the written horizon.
	cfg := testConfig()
	started := now.Add(-3 * time.Hour)
	reached := now.Add(-cfg.Policy.FullCharge.HoldDuration.D())
	st := state.State{FullChargeInProgressSince: &started, FullChargeSocReached: &reached}

	d := DecideFullCharge(cfg, st, goodSchedule(), now, 99, true)
	if !d.Complete {
		t.Fatalf("decision = %+v, want the attempt reported as complete", d)
	}
	if d.Window != nil {
		t.Errorf("a window is still being injected after the hold: %+v", d.Window)
	}
}

func TestHoldKeepsInjectingUntilItIsOver(t *testing.T) {
	cfg := testConfig()
	started := now.Add(-2 * time.Hour)
	reached := now.Add(-30 * time.Minute) // the hold is two hours
	st := state.State{FullChargeInProgressSince: &started, FullChargeSocReached: &reached}

	d := DecideFullCharge(cfg, st, goodSchedule(), now, 99, true)
	if d.Complete {
		t.Fatal("the hold is only half over")
	}
	if d.Window == nil {
		t.Fatal("the window must stay in the schedule while the hold runs")
	}
	if !d.Window.Start.Equal(started) {
		t.Errorf("window start = %s, want the original %s", d.Window.Start, started)
	}
}
