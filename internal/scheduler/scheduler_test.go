package scheduler

import (
	"math"
	"testing"
	"time"

	"github.com/nberlee/mimirheim-victron-executor/internal/config"
	"github.com/nberlee/mimirheim-victron-executor/internal/mimirheim"
	"github.com/nberlee/mimirheim-victron-executor/internal/victron"
)

var testNow = time.Date(2026, 9, 7, 12, 0, 0, 0, time.UTC)

// baseOptions is a 32 kWh battery with a 20..100% window and 95% efficiency
// in both directions.
func baseOptions() Options {
	cfg := config.Default()
	cfg.Battery.MaxChargeKW = 15
	cfg.Battery.MaxDischargeKW = 15
	return Options{
		Now:                   testNow,
		StartSoc:              50,
		StartSocSource:        "test",
		CapacityKWh:           32,
		Battery:               cfg.Battery,
		Policy:                cfg.Policy,
		MaxSlots:              48,
		MergePowerToleranceKW: 0.1,
	}
}

// steps builds a schedule of equal-length steps starting at testNow.
func steps(dur time.Duration, kw ...float64) mimirheim.Schedule {
	sch := mimirheim.Schedule{
		SolveTime:   testNow,
		SolveStatus: "optimal",
		StepSeconds: int(dur / time.Second),
		Format:      mimirheim.FormatGenericSteps,
	}
	for i, v := range kw {
		sch.Steps = append(sch.Steps, mimirheim.Step{
			Start:     testNow.Add(time.Duration(i) * dur),
			Duration:  dur,
			BatteryKW: v,
		})
	}
	return sch
}

func TestSocConversionTable(t *testing.T) {
	cases := []struct {
		name       string
		kw         float64
		dur        time.Duration
		startSoc   float64
		wantSocEnd float64
		wantIntent Intent
	}{
		{"charge one hour", -4, time.Hour, 50, 50 + 4*1*0.95/32*100, IntentCharge},
		{"charge quarter hour", -4, 15 * time.Minute, 50, 50 + 4*0.25*0.95/32*100, IntentCharge},
		{"discharge one hour", 4, time.Hour, 80, 80 - 4*1/0.95/32*100, IntentDischargeHouse},
		{"discharge quarter hour", 2, 15 * time.Minute, 80, 80 - 2*0.25/0.95/32*100, IntentDischargeHouse},
		{"idle stays put", 0, time.Hour, 50, 50, IntentIdle},
		{"noise below the deadband is idle", 0.03, time.Hour, 50, 50, IntentIdle},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opt := baseOptions()
			opt.StartSoc = tc.startSoc
			// A two-hour horizon keeps the plan realistic.
			sch := steps(tc.dur, tc.kw, tc.kw)
			plan, err := Build(sch, opt)
			if err != nil {
				t.Fatalf("build: %v", err)
			}
			got := plan.Steps[0].SocEnd
			if math.Abs(got-tc.wantSocEnd) > 1e-9 {
				t.Errorf("soc end = %.10f, want %.10f", got, tc.wantSocEnd)
			}
			if plan.Steps[0].Intent != tc.wantIntent {
				t.Errorf("intent = %q, want %q", plan.Steps[0].Intent, tc.wantIntent)
			}
			if plan.Steps[0].SocStart != tc.startSoc {
				t.Errorf("soc start = %v, want %v", plan.Steps[0].SocStart, tc.startSoc)
			}
		})
	}
}

func TestSocTrajectoryIsCumulative(t *testing.T) {
	opt := baseOptions()
	plan, err := Build(steps(time.Hour, -2, -2, 2), opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	perCharge := 2 * 0.95 / 32 * 100
	perDischarge := 2 / 0.95 / 32 * 100
	want := []float64{50 + perCharge, 50 + 2*perCharge, 50 + 2*perCharge - perDischarge}
	for i, w := range want {
		if math.Abs(plan.Steps[i].SocEnd-w) > 1e-9 {
			t.Errorf("step %d soc end = %.6f, want %.6f", i, plan.Steps[i].SocEnd, w)
		}
	}
	if math.Abs(plan.FinalTargetSoc-want[2]) > 0.01 {
		t.Errorf("final target soc = %.4f, want %.4f", plan.FinalTargetSoc, want[2])
	}
}

func TestInProgressStepUsesOnlyTheRemainingTime(t *testing.T) {
	opt := baseOptions()
	sch := steps(time.Hour, -4, -4)
	// Shift the schedule half an hour into the past.
	for i := range sch.Steps {
		sch.Steps[i].Start = sch.Steps[i].Start.Add(-30 * time.Minute)
	}
	plan, err := Build(sch, opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if !plan.Steps[0].InProgress {
		t.Fatal("the first step contains now and must be marked as in progress")
	}
	want := 50 + 4*0.5*0.95/32*100
	if math.Abs(plan.Steps[0].SocEnd-want) > 1e-9 {
		t.Errorf("soc end = %.6f, want %.6f (only the remaining half hour counts)", plan.Steps[0].SocEnd, want)
	}
	// The window keeps its original start, which venus-dynamicess accepts.
	if !plan.Slots[0].Start.Equal(testNow.Add(-30 * time.Minute)) {
		t.Errorf("slot start = %s, want the original step start", plan.Slots[0].Start)
	}
}

func TestPastStepsAreDropped(t *testing.T) {
	opt := baseOptions()
	sch := steps(time.Hour, -1, -1, -1)
	for i := range sch.Steps {
		sch.Steps[i].Start = sch.Steps[i].Start.Add(-2 * time.Hour)
	}
	plan, err := Build(sch, opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if plan.DroppedPastSteps != 2 {
		t.Errorf("dropped %d past steps, want 2", plan.DroppedPastSteps)
	}
	if len(plan.Steps) != 1 {
		t.Errorf("projected %d steps, want 1", len(plan.Steps))
	}
}

func TestMaxSocEnforcement(t *testing.T) {
	opt := baseOptions()
	opt.StartSoc = 95
	// 15 kW for an hour is far more than the remaining 5%.
	_, err := Build(steps(time.Hour, -15, -15), opt)
	if err == nil {
		t.Fatal("a schedule that overcharges the battery must be rejected")
	}
}

func TestMinSocEnforcement(t *testing.T) {
	opt := baseOptions()
	opt.StartSoc = 25
	_, err := Build(steps(time.Hour, 10, 10), opt)
	if err == nil {
		t.Fatal("a schedule that empties the battery below min_soc must be rejected")
	}
}

func TestSocToleranceAbsorbsSmallOvershoot(t *testing.T) {
	opt := baseOptions()
	opt.StartSoc = 99
	opt.Policy.SocTolerancePct = 2
	// 0.3 kW for 15 minutes is about 0.22%, inside the tolerance.
	if _, err := Build(steps(15*time.Minute, -0.3, -0.3, -0.3, -0.3, -0.3, -0.3, -0.3, -0.3, -0.3), opt); err != nil {
		t.Fatalf("a small overshoot inside the tolerance must be accepted: %v", err)
	}
}

func TestClampSoc(t *testing.T) {
	opt := baseOptions()
	opt.StartSoc = 95
	opt.Policy.ClampSoc = true
	plan, err := Build(steps(time.Hour, -15, -15), opt)
	if err != nil {
		t.Fatalf("build with clamping: %v", err)
	}
	if plan.Steps[0].SocEnd != opt.Battery.MaxSoc {
		t.Errorf("soc end = %v, want it clamped to %v", plan.Steps[0].SocEnd, opt.Battery.MaxSoc)
	}
	if !plan.Steps[0].Clamped {
		t.Error("the step should be marked as clamped")
	}
	if len(plan.Warnings) == 0 {
		t.Error("clamping must produce a warning")
	}
}

func TestWindowMappingTable(t *testing.T) {
	cases := []struct {
		name             string
		kw               float64
		gridExport       float64
		nonBattery       float64
		allowGridCharge  bool
		allowExport      bool
		defaultFeedIn    bool
		idleStrategy     string
		wantStrategy     victron.Strategy
		wantRestrictions victron.Restrictions
		wantFeedIn       bool
		wantIntent       Intent
	}{
		{
			name: "charge with grid charging allowed", kw: -3,
			allowGridCharge: true, allowExport: false,
			wantStrategy: victron.StrategyTargetSoc, wantRestrictions: victron.RestrictBatToGrid,
			wantIntent: IntentCharge,
		},
		{
			name: "charge with grid charging forbidden", kw: -3,
			allowGridCharge: false, allowExport: false,
			wantStrategy:     victron.StrategyTargetSoc,
			wantRestrictions: victron.RestrictBatToGrid | victron.RestrictGridToBat,
			wantIntent:       IntentCharge,
		},
		{
			name: "charge while the pv exports", kw: -3, gridExport: 2, nonBattery: 5,
			allowGridCharge: true, allowExport: false,
			wantStrategy: victron.StrategyTargetSoc, wantRestrictions: victron.RestrictBatToGrid,
			wantFeedIn: true, wantIntent: IntentCharge,
		},
		{
			name: "discharge for the household", kw: 3,
			allowGridCharge: true, allowExport: false,
			wantStrategy: victron.StrategyTargetSoc, wantRestrictions: victron.RestrictBatToGrid,
			wantIntent: IntentDischargeHouse,
		},
		{
			name: "discharge into the grid when trading is allowed", kw: 3, gridExport: 3,
			allowGridCharge: true, allowExport: true,
			wantStrategy: victron.StrategyTargetSoc, wantRestrictions: victron.RestrictNone,
			wantFeedIn: true, wantIntent: IntentExport,
		},
		{
			name: "idle with the self-consume strategy", kw: 0,
			allowGridCharge: true, allowExport: false, idleStrategy: "selfconsume",
			wantStrategy: victron.StrategySelfConsume, wantRestrictions: victron.RestrictBatToGrid,
			wantIntent: IntentIdle,
		},
		{
			name: "idle with feed-in allowed by policy", kw: 0,
			allowGridCharge: true, allowExport: false, defaultFeedIn: true,
			wantStrategy: victron.StrategyTargetSoc, wantRestrictions: victron.RestrictBatToGrid,
			wantFeedIn: true, wantIntent: IntentIdle,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opt := baseOptions()
			opt.Policy.AllowGridCharge = tc.allowGridCharge
			opt.Policy.AllowBatteryExport = tc.allowExport
			opt.Policy.DefaultAllowGridFeedIn = tc.defaultFeedIn
			if tc.idleStrategy != "" {
				opt.Policy.IdleStrategy = tc.idleStrategy
			}
			sch := steps(time.Hour, tc.kw, tc.kw)
			for i := range sch.Steps {
				sch.Steps[i].GridExport = tc.gridExport
				sch.Steps[i].NonBatteryNetKW = tc.nonBattery
				sch.Steps[i].HasDeviceBreakdown = tc.nonBattery != 0
			}
			plan, err := Build(sch, opt)
			if err != nil {
				t.Fatalf("build: %v", err)
			}
			got := plan.Steps[0]
			if got.Intent != tc.wantIntent {
				t.Errorf("intent = %q, want %q", got.Intent, tc.wantIntent)
			}
			if got.Strategy != tc.wantStrategy {
				t.Errorf("strategy = %v, want %v", got.Strategy, tc.wantStrategy)
			}
			if got.Restrictions != tc.wantRestrictions {
				t.Errorf("restrictions = %v, want %v", got.Restrictions, tc.wantRestrictions)
			}
			if got.AllowGridFeedIn != tc.wantFeedIn {
				t.Errorf("allow grid feed in = %t, want %t", got.AllowGridFeedIn, tc.wantFeedIn)
			}
		})
	}
}

func TestPackMergesEqualWindows(t *testing.T) {
	opt := baseOptions()
	plan, err := Build(steps(15*time.Minute, -2, -2, -2, -2, -2, -2, -2, -2, 0, 0), opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if len(plan.Slots) != 2 {
		t.Fatalf("slots = %d, want 2 (one charge run, one idle run): %+v", len(plan.Slots), plan.Slots)
	}
	if plan.Slots[0].Duration != 2*time.Hour {
		t.Errorf("first slot duration = %s, want 2h", plan.Slots[0].Duration)
	}
	if plan.Slots[1].Duration != 30*time.Minute {
		t.Errorf("second slot duration = %s, want 30m", plan.Slots[1].Duration)
	}
	// The merged window must end at the state of charge of its last step.
	if math.Abs(plan.Slots[0].TargetSoc-plan.Steps[7].SocEnd) > 0.01 {
		t.Errorf("merged target soc = %v, want %v", plan.Slots[0].TargetSoc, plan.Steps[7].SocEnd)
	}
}

func TestPackKeepsDifferentPowerApart(t *testing.T) {
	opt := baseOptions()
	plan, err := Build(steps(30*time.Minute, -2, -5, -2, -5), opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if len(plan.Slots) != 4 {
		t.Errorf("slots = %d, want 4: merging different power would flatten the plan", len(plan.Slots))
	}
}

func TestPackTruncatesToTheSlotLimit(t *testing.T) {
	opt := baseOptions()
	opt.MaxSlots = 4
	// Alternating charge and discharge keeps the state of charge feasible
	// while forcing a new window on every step.
	kw := make([]float64, 12)
	for i := range kw {
		if i%2 == 0 {
			kw[i] = -2
		} else {
			kw[i] = 2
		}
	}
	plan, err := Build(steps(30*time.Minute, kw...), opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if len(plan.Slots) != 4 {
		t.Fatalf("slots = %d, want 4", len(plan.Slots))
	}
	if plan.TruncatedSteps != 8 {
		t.Errorf("truncated %d steps, want 8", plan.TruncatedSteps)
	}
	if len(plan.Warnings) == 0 {
		t.Error("truncation must warn")
	}
}

func TestFullChargeInjection(t *testing.T) {
	opt := baseOptions()
	opt.StartSoc = 90
	opt.Battery.MaxChargeKW = 5
	opt.FullCharge = &FullChargeWindow{
		Start:           testNow,
		HoldDuration:    time.Hour,
		TargetSoc:       100,
		AllowGridCharge: true,
		Reason:          "test",
	}
	// A discharge plan that the full charge must override.
	plan, err := Build(steps(30*time.Minute, 3, 3, 3, 3, 3, 3, 3, 3), opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if !plan.FullChargeInjected {
		t.Fatal("the full charge should have been injected")
	}
	if plan.Steps[0].Intent != IntentFullCharge {
		t.Errorf("first step intent = %q, want %q", plan.Steps[0].Intent, IntentFullCharge)
	}
	if plan.Steps[0].BatteryKW != -5 {
		t.Errorf("first step power = %v, want the full charge power -5", plan.Steps[0].BatteryKW)
	}
	// 10% of 32 kWh at 5 kW and 95% efficiency is about 40 minutes, so the
	// target is reached in the second half-hour step.
	var reached int = -1
	for i, s := range plan.Steps {
		if s.SocEnd >= 100 {
			reached = i
			break
		}
	}
	if reached < 0 {
		t.Fatalf("the target was never reached: %+v", plan.Steps)
	}
	// After the hold the schedule must be followed again.
	last := plan.Steps[len(plan.Steps)-1]
	if last.Intent == IntentFullCharge {
		t.Errorf("the last step is still a full charge; the hold should have ended: %+v", plan.Steps)
	}
	// Grid charging is allowed inside the window, so the grid-to-battery
	// restriction must not be set there.
	if plan.Steps[0].Restrictions.Has(victron.RestrictGridToBat) {
		t.Error("the full-charge window forbids grid charging although the policy allows it")
	}
	if !plan.Steps[0].Restrictions.Has(victron.RestrictBatToGrid) {
		t.Error("a full-charge window must never export the battery")
	}
}

func TestFullChargeForbidsGridWhenPolicySaysSo(t *testing.T) {
	opt := baseOptions()
	opt.StartSoc = 90
	opt.FullCharge = &FullChargeWindow{Start: testNow, HoldDuration: time.Hour, TargetSoc: 100}
	plan, err := Build(steps(30*time.Minute, 0, 0, 0, 0, 0, 0), opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if !plan.Steps[0].Restrictions.Has(victron.RestrictGridToBat) {
		t.Error("with full_charge.allow_grid_charge false the grid-to-battery restriction must be set")
	}
}

func TestTargetSocFloor(t *testing.T) {
	opt := baseOptions()
	opt.StartSoc = 0.2
	opt.Battery.MinSoc = 0
	opt.Policy.SocTolerancePct = 0
	plan, err := Build(steps(time.Hour, 0, 0), opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if plan.Slots[0].TargetSoc < minWritableTargetSoc {
		t.Errorf("target soc = %v, want at least %v: venus-dynamicess refuses anything at or below 0.1%%",
			plan.Slots[0].TargetSoc, minWritableTargetSoc)
	}
	if err := victron.ValidateSlot(plan.Slots[0]); err != nil {
		t.Errorf("the generated slot must be writable: %v", err)
	}
}

func TestBuildRejectsExhaustedSchedule(t *testing.T) {
	opt := baseOptions()
	sch := steps(time.Hour, -1, -1)
	for i := range sch.Steps {
		sch.Steps[i].Start = sch.Steps[i].Start.Add(-10 * time.Hour)
	}
	if _, err := Build(sch, opt); err == nil {
		t.Fatal("a schedule that is entirely in the past must be rejected")
	}
}

func TestBuildRejectsBadCapacity(t *testing.T) {
	opt := baseOptions()
	opt.CapacityKWh = 0
	if _, err := Build(steps(time.Hour, -1), opt); err == nil {
		t.Fatal("a zero capacity must be rejected")
	}
}

func TestFullChargeDoesNotRejectTheRestOfThePlan(t *testing.T) {
	// The optimiser planned from a low state of charge and keeps charging
	// after the injected window. Without clamping, that projection would run
	// past 100% and the whole schedule would be rejected, which would mean
	// the full charge could never happen.
	opt := baseOptions()
	opt.StartSoc = 60
	opt.Battery.MaxChargeKW = 10
	opt.Policy.ClampSoc = false
	opt.FullCharge = &FullChargeWindow{
		Start:           testNow,
		HoldDuration:    30 * time.Minute,
		TargetSoc:       100,
		AllowGridCharge: true,
	}
	plan, err := Build(steps(30*time.Minute, -5, -5, -5, -5, -5, -5, -5, -5), opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if !plan.FullChargeInjected {
		t.Fatal("the full charge should have been injected")
	}
	for i, s := range plan.Steps {
		if s.SocEnd > 100 {
			t.Errorf("step %d projects %.2f%%, which is impossible", i, s.SocEnd)
		}
	}
	if len(plan.Warnings) == 0 {
		t.Error("clamping after the full charge should be reported")
	}
}

func TestSmallBatteryExportStillForbidden(t *testing.T) {
	// The export deadband is smaller than the validation tolerance, so a step
	// can be classified as an export without having been rejected. The
	// battery-to-grid restriction must survive that.
	opt := baseOptions()
	opt.Policy.AllowBatteryExport = false
	sch := steps(30*time.Minute, 3, 3, 3, 3)
	for i := range sch.Steps {
		sch.Steps[i].GridExport = 0.1
	}
	plan, err := Build(sch, opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if plan.Steps[0].Intent != IntentExport {
		t.Fatalf("intent = %q, want %q for this step shape", plan.Steps[0].Intent, IntentExport)
	}
	if !plan.Steps[0].Restrictions.Has(victron.RestrictBatToGrid) {
		t.Error("the battery-to-grid restriction must stay set while policy.allow_battery_export is false")
	}
}

func TestFullChargeWindowDoesNotStartOneStepEarly(t *testing.T) {
	// venus-dynamicess windows are start <= t < stop, so a step that ends
	// exactly when the full charge should start does not overlap it and must
	// keep following the optimiser.
	opt := baseOptions()
	opt.StartSoc = 60
	opt.FullCharge = &FullChargeWindow{
		Start:        testNow.Add(time.Hour),
		HoldDuration: 30 * time.Minute,
		TargetSoc:    100,
	}
	plan, err := Build(steps(30*time.Minute, 0, 0, 0, 0, 0, 0, 0, 0), opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	// Steps 0 and 1 end at +30m and +60m; only step 2 onwards may be the
	// full charge.
	if plan.Steps[1].Intent == IntentFullCharge {
		t.Errorf("the step ending exactly at the window start was rewritten as a full charge: %+v", plan.Steps[1])
	}
	if plan.Steps[2].Intent != IntentFullCharge {
		t.Errorf("step 2 intent = %q, want %q", plan.Steps[2].Intent, IntentFullCharge)
	}
}

func TestSocDeltaPercentIsReversible(t *testing.T) {
	// The service undoes one step of the projection to turn Mimirheim's
	// end-of-step prediction into a starting point, so the exported helper
	// has to be the exact same calculation.
	opt := baseOptions()
	for _, kw := range []float64{-4, -0.5, 0, 1.5, 7} {
		want := socDelta(kw, 45*time.Minute, opt)
		got := SocDeltaPercent(kw, 45*time.Minute, opt.Battery, opt.CapacityKWh)
		if math.Abs(got-want) > 1e-12 {
			t.Errorf("SocDeltaPercent(%v) = %v, want %v", kw, got, want)
		}
	}
}

func TestTruncatedFullChargeWindowIsNotReported(t *testing.T) {
	// The full-charge window falls beyond the slots that will be written, so
	// nothing of it reaches the GX. Reporting it as injected would record an
	// attempt that never started, and a hold end that nothing is holding.
	opt := baseOptions()
	opt.StartSoc = 60
	opt.MaxSlots = 2
	opt.FullCharge = &FullChargeWindow{
		Start:        testNow.Add(4 * time.Hour),
		HoldDuration: time.Hour,
		TargetSoc:    100,
	}
	// Alternating power so every step becomes its own window and the tail,
	// including the full-charge window, is truncated away.
	kw := make([]float64, 16)
	for i := range kw {
		if i%2 == 0 {
			kw[i] = -2
		} else {
			kw[i] = 2
		}
	}
	plan, err := Build(steps(30*time.Minute, kw...), opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if len(plan.Slots) != 2 {
		t.Fatalf("slots = %d, want 2", len(plan.Slots))
	}
	if plan.FullChargeInjected {
		t.Error("the full-charge window was truncated away, so it must not be reported as injected")
	}
	if !plan.FullChargeHoldEnds.IsZero() {
		t.Errorf("hold end = %s, want none", plan.FullChargeHoldEnds)
	}
}

func TestFullChargeHoldEndComesFromTheWrittenSlots(t *testing.T) {
	opt := baseOptions()
	opt.StartSoc = 95
	opt.Battery.MaxChargeKW = 10
	opt.FullCharge = &FullChargeWindow{
		Start:        testNow,
		HoldDuration: time.Hour,
		TargetSoc:    100,
	}
	plan, err := Build(steps(30*time.Minute, 0, 0, 0, 0, 0, 0, 0, 0), opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if !plan.FullChargeInjected {
		t.Fatal("the window should have been injected")
	}
	// The reported end must be the end of a slot that is actually written.
	var found bool
	for _, s := range plan.Slots {
		if s.End().Equal(plan.FullChargeHoldEnds) {
			found = true
		}
	}
	if !found {
		t.Errorf("hold end %s does not match the end of any written slot", plan.FullChargeHoldEnds)
	}
}

func TestHoldDoesNotSlideForward(t *testing.T) {
	// Once the threshold has been reached, the hold ends at a fixed instant.
	// Without that, every re-evaluation would grant another full hold and
	// the battery would be held, possibly on grid power, well past the
	// configured time.
	opt := baseOptions()
	opt.StartSoc = 100
	holdUntil := testNow.Add(30 * time.Minute)
	opt.FullCharge = &FullChargeWindow{
		Start:        testNow.Add(-2 * time.Hour),
		HoldDuration: 2 * time.Hour,
		HoldUntil:    holdUntil,
		TargetSoc:    100,
	}
	plan, err := Build(steps(15*time.Minute, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0), opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if !plan.FullChargeInjected {
		t.Fatal("the running hold should still be injected")
	}
	if plan.FullChargeHoldEnds.After(holdUntil) {
		t.Errorf("hold ends at %s, past the fixed end %s", plan.FullChargeHoldEnds, holdUntil)
	}
	for _, s := range plan.Steps {
		if s.Intent == IntentFullCharge && !s.Start.Before(holdUntil) {
			t.Errorf("step at %s is still holding after %s", s.Start, holdUntil)
		}
	}
}

func TestAHoldTopsUpAfterADip(t *testing.T) {
	// The threshold was reached on an earlier cycle and the pack has drifted
	// since. Declaring it arrived would both stop the top-up and overstate
	// the SOC every later step is projected from.
	opt := baseOptions()
	opt.StartSoc = 98
	opt.FullCharge = &FullChargeWindow{
		Start:        testNow.Add(-2 * time.Hour),
		HoldDuration: 2 * time.Hour,
		HoldUntil:    testNow.Add(30 * time.Minute),
		TargetSoc:    100,
	}
	plan, err := Build(steps(15*time.Minute, 0, 0, 0, 0, 0, 0, 0, 0), opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	first := plan.Steps[0]
	if first.Intent != IntentFullCharge {
		t.Fatalf("intent = %v, want the hold to still apply", first.Intent)
	}
	if first.BatteryKW >= 0 {
		t.Errorf("battery = %.3f kW, want the hold to charge back to the target", first.BatteryKW)
	}
	if first.SocEnd > 100 {
		t.Errorf("soc_end = %.2f%%, want it capped at the target", first.SocEnd)
	}
}

func TestTheHoldEndsAtItsInstantNotAtAStepBoundary(t *testing.T) {
	// The deadline falls in the middle of a schedule step. Holding for the
	// whole step would keep the battery at the target - on grid power, if the
	// window allows it - past the configured hold.
	opt := baseOptions()
	opt.StartSoc = 100
	holdUntil := testNow.Add(20 * time.Minute) // inside the second 15m step
	opt.FullCharge = &FullChargeWindow{
		Start:        testNow.Add(-2 * time.Hour),
		HoldDuration: 2 * time.Hour,
		HoldUntil:    holdUntil,
		TargetSoc:    100,
	}
	plan, err := Build(steps(15*time.Minute, 0, 0, 0, 0, 0, 0, 0, 0), opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	for _, s := range plan.Steps {
		if s.Intent == IntentFullCharge && s.End().After(holdUntil) {
			t.Errorf("a hold step runs %s..%s, past the deadline %s", s.Start, s.End(), holdUntil)
		}
	}
	var holdEnd time.Time
	for _, s := range plan.Steps {
		if s.Intent == IntentFullCharge && s.End().After(holdEnd) {
			holdEnd = s.End()
		}
	}
	if !holdEnd.Equal(holdUntil) {
		t.Errorf("the hold ends at %s, want exactly %s", holdEnd, holdUntil)
	}
	if !plan.FullChargeHoldEnds.Equal(holdUntil) {
		t.Errorf("recorded hold end = %s, want %s", plan.FullChargeHoldEnds, holdUntil)
	}
}
