package scheduler

import (
	"math"
	"reflect"
	"strings"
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

// TestIdleWindowsTargetTheOptimisersPredictedSoc is the behaviour that makes a
// balance charge planned by Mimirheim actually reach the top.
//
// The optimiser holds the battery at 100% by planning steps with no battery
// power in them, which land here as idle windows. Targeting the projection's
// own running SOC in those windows would write whatever the accumulated
// efficiency error says - a couple of points short - and a pack held at 97%
// never balances its cells, which is the whole purpose of the hold.
func TestIdleWindowsTargetTheOptimisersPredictedSoc(t *testing.T) {
	opt := baseOptions()
	// Close enough to the top that the projection and the optimiser still
	// agree within policy.soc_tolerance_pct, which is the normal case: the
	// last percent or so of difference is accumulated efficiency error.
	opt.StartSoc = 91.5
	opt.Policy.ClampSoc = true

	sch := steps(30*time.Minute, -5, 0, 0)
	// The optimiser charges to the top in the first step and then holds it.
	for i, kwh := range []float64{32, 32, 32} {
		v := kwh
		sch.Steps[i].PredictedSocKWh = &v
	}

	plan, err := Build(sch, opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	for i := 1; i < 3; i++ {
		s := plan.Steps[i]
		if s.Intent != IntentIdle {
			t.Fatalf("step %d intent = %q, want %q", i, s.Intent, IntentIdle)
		}
		if math.Abs(s.SocEnd-100) > 1e-9 {
			t.Errorf("step %d target soc = %.4f%%, want 100%% (the optimiser's own prediction)", i, s.SocEnd)
		}
	}
	if math.Abs(plan.FinalTargetSoc-100) > 1e-9 {
		t.Errorf("final target soc = %.4f%%, want 100%%", plan.FinalTargetSoc)
	}
}

// TestIdleWindowsWithoutAPredictionHoldTheProjection pins the fallback: an
// optimiser that publishes no per-step SOC still gets a flat idle window
// rather than one that drifts with sub-deadband noise.
func TestIdleWindowsWithoutAPredictionHoldTheProjection(t *testing.T) {
	opt := baseOptions()
	opt.StartSoc = 60

	plan, err := Build(steps(30*time.Minute, 0.02, -0.02), opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	for i, s := range plan.Steps {
		if s.Intent != IntentIdle {
			t.Fatalf("step %d intent = %q, want %q", i, s.Intent, IntentIdle)
		}
		if s.SocEnd != 60 {
			t.Errorf("step %d target soc = %v, want the unchanged 60%%", i, s.SocEnd)
		}
	}
}

// TestAHoldIsNotFlattenedIntoItsOwnArrival is the packing half of the same
// guarantee.
//
// The controller ramps linearly from the SOC it measures to TargetSoc across
// the whole window. If the step that climbs to the top were merged into the
// hold that follows, that climb would be stretched over the entire hold: a
// battery entering a two-hour hold at 98% would be walked up to 100% over two
// hours and arrive exactly as the window ends, so it would never dwell at the
// top and the cells would never balance.
func TestAHoldIsNotFlattenedIntoItsOwnArrival(t *testing.T) {
	opt := baseOptions()
	opt.StartSoc = 90
	opt.Policy.ClampSoc = true

	// One charge step that gets close, then two hours of hold at the top.
	sch := steps(15*time.Minute, -12, 0, 0, 0, 0, 0, 0, 0, 0)
	for i := range sch.Steps {
		v := 32.0
		if i == 0 {
			v = 30.0
		}
		sch.Steps[i].PredictedSocKWh = &v
	}

	plan, err := Build(sch, opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}

	// The arrival must be a window of its own, and the hold that follows must
	// span the rest of the plan.
	var arrival, hold *victron.Slot
	for i := range plan.Slots {
		s := &plan.Slots[i]
		if math.Abs(s.TargetSoc-100) > 1e-9 {
			continue
		}
		if arrival == nil {
			arrival = s
			continue
		}
		hold = s
		break
	}
	if arrival == nil || hold == nil {
		t.Fatalf("want an arrival window and a hold window at 100%%, got %d slots: %+v", len(plan.Slots), plan.Slots)
	}
	if arrival.Duration != 15*time.Minute {
		t.Errorf("the arrival window lasts %s, want the single step that climbs (15m)", arrival.Duration)
	}
	// The optimiser planned two hours of zero-power steps; the first of them
	// is spent climbing the last stretch, so the flat dwell is what is left.
	if hold.Duration != 105*time.Minute {
		t.Errorf("the hold lasts %s, want the 1h45m left after the arrival", hold.Duration)
	}
	if !hold.Start.Equal(arrival.End()) {
		t.Errorf("the hold starts at %s, want it to follow the arrival at %s", hold.Start, arrival.End())
	}
}

// TestSelfConsumeDoesNotDiscardAPlannedSoc pins that idle_strategy:
// selfconsume cannot throw away a state of charge the optimiser asked for.
// Upstream clears TargetSoc entirely for a SELFCONSUME window, so applying it
// to a planned hold at the top would let the household load pull the battery
// straight back down.
func TestSelfConsumeDoesNotDiscardAPlannedSoc(t *testing.T) {
	opt := baseOptions()
	opt.StartSoc = 99
	opt.Policy.IdleStrategy = "selfconsume"
	opt.Policy.ClampSoc = true

	sch := steps(30*time.Minute, 0, 0)
	for i := range sch.Steps {
		v := 32.0
		sch.Steps[i].PredictedSocKWh = &v
	}
	plan, err := Build(sch, opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	for i, s := range plan.Slots {
		if s.Strategy != victron.StrategyTargetSoc {
			t.Errorf("slot %d strategy = %q, want %q: the optimiser planned this state of charge",
				i, s.Strategy, victron.StrategyTargetSoc)
		}
	}

	// Without a planned SOC the option still does what it says.
	plain, err := Build(steps(30*time.Minute, 0, 0), opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	for i, s := range plain.Slots {
		if s.Strategy != victron.StrategySelfConsume {
			t.Errorf("slot %d strategy = %q, want %q where the optimiser expressed no opinion",
				i, s.Strategy, victron.StrategySelfConsume)
		}
	}
}

// TestADisagreeingCapacityIsReported covers the one thing the executor can do
// about a battery capacity configured differently here than in the optimiser:
// say so. Taking the optimiser's SOC in idle windows re-anchors the whole
// projection, so a systematic disagreement becomes the target that is written.
func TestADisagreeingCapacityIsReported(t *testing.T) {
	opt := baseOptions()
	opt.StartSoc = 50
	opt.Policy.ClampSoc = true

	// The optimiser models a smaller pack: its "full" is 24 kWh, which this
	// executor reads as 75% of the 32 kWh it was configured with.
	sch := steps(30*time.Minute, 0, 0)
	for i := range sch.Steps {
		v := 24.0
		sch.Steps[i].PredictedSocKWh = &v
	}
	plan, err := Build(sch, opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	found := false
	for _, w := range plan.Warnings {
		if strings.Contains(w.Message, "battery_capacity_kwh") {
			found = true
		}
	}
	if !found {
		t.Errorf("a 25%% disagreement was not reported: %v", plan.Warnings)
	}

	// And it is reported instead of being followed: past the tolerance the
	// measured projection is what the windows are written from, because only
	// one of the two numbers came from the battery.
	for i, s := range plan.Steps {
		if s.SocEnd != 50 {
			t.Errorf("step %d target soc = %.2f%%, want the measured 50%%: the optimiser's number is out of tolerance", i, s.SocEnd)
		}
	}
}

// TestASlowDriftDoesNotAccumulateInsideOneHold pins that the hold tolerance is
// measured from the start of the window and not per step. Steps that each move
// the state of charge by less than the tolerance would otherwise merge without
// limit, and a long enough run of them would be a real climb written as a hold.
func TestASlowDriftDoesNotAccumulateInsideOneHold(t *testing.T) {
	opt := baseOptions()
	opt.StartSoc = 60
	opt.Policy.ClampSoc = true

	// Zero battery power throughout, but the optimiser's own state of charge
	// creeps by 0.08% per step - under the tolerance individually, well over
	// it after eight of them.
	const perStep = 0.08
	sch := steps(15*time.Minute, 0, 0, 0, 0, 0, 0, 0, 0)
	for i := range sch.Steps {
		v := (60 + perStep*float64(i+1)) / 100 * opt.CapacityKWh
		sch.Steps[i].PredictedSocKWh = &v
	}

	plan, err := Build(sch, opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	for i, s := range plan.Slots {
		// Find the step the window starts at, and compare it with the target
		// the window is written with.
		var start float64
		for _, ps := range plan.Steps {
			if !ps.Start.Before(s.Start) {
				start = ps.SocStart
				break
			}
		}
		if got := math.Abs(s.TargetSoc - start); got > socHoldTolerance+1e-9 {
			t.Errorf("slot %d ramps %.3f%% from %.3f%% to %.3f%%, more than the %.2f%% a hold may move",
				i, got, start, s.TargetSoc, socHoldTolerance)
		}
	}
}

// TestATinyShortfallStillGetsItsOwnWindow is the boundary case of the hold
// tolerance.
//
// The controller reaches TargetSoc at the end of a window, so a battery
// entering a two-hour hold at 99.9% is walked to 100% across those two hours
// and arrives as the window closes. It does not treat 99.9% as full, so the
// dwell that balances the cells is zero. At the top of the range the hold has
// to be exactly flat, however small the shortfall looks.
func TestATinyShortfallStillGetsItsOwnWindow(t *testing.T) {
	opt := baseOptions()
	opt.StartSoc = 99.95
	opt.Policy.ClampSoc = true

	// The first step stays where the battery is and always gets a window of
	// its own, so the arrival is on the second step, where only flatness can
	// keep it apart. The shortfall is inside the drift tolerance on purpose.
	sch := steps(30*time.Minute, 0, 0, 0, 0, 0)
	for i := range sch.Steps {
		v := opt.CapacityKWh // 100%
		if i == 0 {
			v = opt.StartSoc / 100 * opt.CapacityKWh
		}
		sch.Steps[i].PredictedSocKWh = &v
	}

	plan, err := Build(sch, opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if len(plan.Slots) < 3 {
		t.Fatalf("the 0.05%% arrival was merged into the hold: %d slot(s), %+v", len(plan.Slots), plan.Slots)
	}
	if plan.Slots[1].Duration != 30*time.Minute {
		t.Errorf("the arrival window lasts %s, want the single step that climbs", plan.Slots[1].Duration)
	}
	if got := plan.Slots[2].Duration; got != 90*time.Minute {
		t.Errorf("the hold lasts %s, want the 1h30m left after the arrival", got)
	}
	for i, s := range plan.Slots[1:] {
		if math.Abs(s.TargetSoc-100) > 1e-9 {
			t.Errorf("slot %d target = %.4f%%, want 100%%", i+1, s.TargetSoc)
		}
	}
}

// TestABelowTheTopASmallDriftStillMerges is the other side: the exact-hold rule
// is confined to the top of the range, so ordinary idle windows do not
// fragment the 48-slot budget over movements nothing depends on.
func TestABelowTheTopASmallDriftStillMerges(t *testing.T) {
	opt := baseOptions()
	opt.StartSoc = 60

	sch := steps(30*time.Minute, 0, 0, 0, 0)
	for i := range sch.Steps {
		v := (60.05 + 0.01*float64(i)) / 100 * opt.CapacityKWh
		sch.Steps[i].PredictedSocKWh = &v
	}
	plan, err := Build(sch, opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	// The first step starts from the measurement and is always a window of
	// its own (see TestAPlannedHoldDoesNotFollowSocJitter). Everything after
	// it drifts by a few hundredths of a percent and must stay one window.
	if len(plan.Slots) != 2 || plan.Slots[1].Duration != 90*time.Minute {
		t.Errorf("a drift of a few hundredths of a percent in mid range split into %d slots: %+v", len(plan.Slots), plan.Slots)
	}
}

// TestAHoldBelowTheTopKeepsItsDwell pins that the rule does not depend on where
// the optimiser chose to hold.
//
// Its care target is its own setting and need not be this executor's
// battery.max_soc, or 100 at all: a pack whose reported SOC never reaches 100
// is held at 99 instead. A shortfall of a twentieth of a percent entering that
// hold is smaller than the drift tolerance, and if it were absorbed the
// controller would spend the whole window climbing to 99 and dwell for none
// of it.
func TestAHoldBelowTheTopKeepsItsDwell(t *testing.T) {
	opt := baseOptions()
	opt.StartSoc = 98.95
	opt.Battery.MaxSoc = 100 // the executor's ceiling, well above the hold
	opt.Policy.ClampSoc = true

	// The optimiser holds at 99%, not at the top of the range. The first
	// step stays where the battery is and always gets a window of its own,
	// so the arrival is on the second step, where only flatness can keep it
	// apart.
	sch := steps(30*time.Minute, 0, 0, 0, 0, 0)
	for i := range sch.Steps {
		v := 99.0 / 100 * opt.CapacityKWh
		if i == 0 {
			v = opt.StartSoc / 100 * opt.CapacityKWh
		}
		sch.Steps[i].PredictedSocKWh = &v
	}

	plan, err := Build(sch, opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if len(plan.Slots) < 3 {
		t.Fatalf("the 0.05%% arrival was absorbed into the hold: %d slot(s), %+v", len(plan.Slots), plan.Slots)
	}
	if plan.Slots[1].Duration != 30*time.Minute {
		t.Errorf("the arrival window lasts %s, want the single step that climbs", plan.Slots[1].Duration)
	}
	if got := plan.Slots[2].Duration; got != 90*time.Minute {
		t.Errorf("the hold lasts %s, want the 1h30m left after the arrival", got)
	}
	for i, s := range plan.Slots[1:] {
		if math.Abs(s.TargetSoc-99) > 1e-9 {
			t.Errorf("slot %d target = %.4f%%, want the 99%% the optimiser planned", i+1, s.TargetSoc)
		}
	}
}

// TestADriftingCareHoldStillKeepsItsDwell is the case flatness alone cannot
// see.
//
// The optimiser constrains a care hold as "at or above the target", not as
// equality, so a small surplus can keep trickling into the battery all the way
// through it. Every step then moves a little, none is flat, and the whole
// window - arrival included - is inside the drift tolerance. Merged, the
// controller would ramp from below the target and cross it partway through,
// losing that much of the dwell. The optimiser says outright which steps it
// held, and that is what separates them.
func TestADriftingCareHoldStillKeepsItsDwell(t *testing.T) {
	const target = 99.0
	opt := baseOptions()
	opt.StartSoc = 98.97
	opt.Policy.ClampSoc = true

	// Sub-deadband power throughout, so every step is idle, and a predicted
	// SOC that arrives at the target and then creeps past it.
	//
	// The first step sits just below the hold and is not part of it: the
	// first step always gets a window of its own, so the arrival is put on
	// the second one, where only the care marks can keep it apart.
	sch := steps(15*time.Minute, 0.01, 0.01, 0.01, 0.01, 0.01, 0.01, 0.01, 0.01, 0.01, 0.01)
	targetKWh := target / 100 * opt.CapacityKWh
	for i := range sch.Steps {
		pct := opt.StartSoc
		if i > 0 {
			pct = target + 0.01*float64(i-1)
			// Every later step is inside the hold the optimiser enforced,
			// the second one being the step it arrives on.
			kwh := targetKWh
			sch.Steps[i].CareTargetKWh = &kwh
		}
		v := pct / 100 * opt.CapacityKWh
		sch.Steps[i].PredictedSocKWh = &v
	}

	plan, err := Build(sch, opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if len(plan.Slots) < 3 {
		t.Fatalf("the arrival was absorbed into the drifting hold: %d slot(s), %+v", len(plan.Slots), plan.Slots)
	}
	if plan.Slots[1].Duration != 15*time.Minute {
		t.Errorf("the arrival window lasts %s, want the single step that climbs to the target", plan.Slots[1].Duration)
	}
	// Every window after the arrival must already start at or above the
	// target, so the controller never spends one of them climbing to it.
	for i, s := range plan.Slots[2:] {
		var start float64
		for _, ps := range plan.Steps {
			if !ps.Start.Before(s.Start) {
				start = ps.SocStart
				break
			}
		}
		if start < target-1e-9 {
			t.Errorf("slot %d starts at %.4f%%, below the %.1f%% the optimiser held", i+2, start, target)
		}
	}
}

// TestNoCareMetadataFallsBackToFlatness pins that a payload whose battery-care
// policy is off or not due - where every step carries no care target at all -
// still gets the ordinary treatment rather than an empty hold.
func TestNoCareMetadataFallsBackToFlatness(t *testing.T) {
	opt := baseOptions()
	opt.StartSoc = 99.95
	opt.Policy.ClampSoc = true

	// The first step holds where the battery is and always gets a window of
	// its own, so the arrival is on the second step, where only flatness can
	// keep it apart.
	sch := steps(30*time.Minute, 0, 0, 0, 0, 0)
	for i := range sch.Steps {
		v := opt.CapacityKWh
		if i == 0 {
			v = opt.StartSoc / 100 * opt.CapacityKWh
		}
		sch.Steps[i].PredictedSocKWh = &v
	}
	plan, err := Build(sch, opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	for _, s := range plan.Steps {
		if s.CareDwell {
			t.Error("a step was marked as a care dwell although the payload declares no hold")
		}
	}
	if len(plan.Slots) < 3 || plan.Slots[1].Duration != 30*time.Minute {
		t.Errorf("the flatness rule stopped separating the arrival: %+v", plan.Slots)
	}
}

// TestAZeroLengthTouchKeepsItsBoundary covers the hold that has no dwell.
//
// Upstream calls it a touch: the target must be reached by the end of one
// particular step and nothing is held afterwards. There is no dwell to mark,
// so the constrained step has to keep its own window - merged into the next
// one, the controller would ramp across both and reach the target somewhere in
// the middle of the second instead of at the end of the first.
func TestAZeroLengthTouchKeepsItsBoundary(t *testing.T) {
	const target = 99.0
	opt := baseOptions()
	opt.StartSoc = 98.97
	opt.Policy.ClampSoc = true

	// The first step stays where the battery is and always gets a window of
	// its own, so the touch is on the second step, where only the care mark
	// can keep it apart.
	sch := steps(15*time.Minute, 0.01, 0.01, 0.01, 0.01, 0.01)
	targetKWh := target / 100 * opt.CapacityKWh
	for i := range sch.Steps {
		pct := opt.StartSoc
		if i > 0 {
			pct = target + 0.01*float64(i-1)
		}
		v := pct / 100 * opt.CapacityKWh
		sch.Steps[i].PredictedSocKWh = &v
	}
	// enforced_hold_steps 0: only the touch step is constrained.
	sch.Steps[1].CareTargetKWh = &targetKWh

	plan, err := Build(sch, opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if len(plan.Slots) < 3 || plan.Slots[1].Duration != 15*time.Minute {
		t.Fatalf("the touch was merged with what follows: %+v", plan.Slots)
	}
	if plan.Slots[1].TargetSoc < target-1e-9 {
		t.Errorf("the touch window targets %.4f%%, below the %.1f%% it was constrained to",
			plan.Slots[1].TargetSoc, target)
	}
}

// TestClampKeysSeparateTheTwoLimits: a step clamped at the maximum and the
// same step clamped at the minimum are different conditions, so a later
// cycle of the same solve that hits the other limit is reported again.
func TestClampKeysSeparateTheTwoLimits(t *testing.T) {
	clampKey := func(startSoc float64, kw float64) string {
		t.Helper()
		opt := baseOptions()
		opt.StartSoc = startSoc
		opt.Policy.ClampSoc = true
		plan, err := Build(steps(time.Hour, kw, kw), opt)
		if err != nil {
			t.Fatalf("build: %v", err)
		}
		for _, w := range plan.Warnings {
			if strings.HasPrefix(w.Message, "clamped target soc at "+testNow.UTC().Format(time.RFC3339)) {
				return w.Key
			}
		}
		t.Fatalf("no clamp warning for the first step: %v", plan.Warnings)
		return ""
	}
	opt := baseOptions()
	up := clampKey(opt.Battery.MaxSoc-5, -15)
	down := clampKey(opt.Battery.MinSoc+5, 15)
	if up == down {
		t.Errorf("both clamps have key %q", up)
	}
}

// TestAPlannedHoldDoesNotFollowSocJitter pins that the window boundaries of
// a planned hold do not depend on the measured state of charge.
//
// The first step is the only one that starts from the measurement, and the
// optimiser's prediction for it is often the very reading it was solved from.
// A hundredth of a percent of telemetry jitter used to flip it between exactly
// flat (merged into the hold behind it) and not (a window of its own), so the
// number of windows changed every minute, every later slot moved up or down
// one index, and the GX was rewritten in full each time. The same flip
// happened at the edge of the drift tolerance, and before the hold had
// started as well as during it. Crossing the re-anchor limit itself is a
// documented exception; see keepApart.
func TestAPlannedHoldDoesNotFollowSocJitter(t *testing.T) {
	for _, tc := range []struct {
		name string
		now  time.Time
	}{
		{"in progress", testNow.Add(5 * time.Minute)},
		{"about to start", testNow.Add(-5 * time.Minute)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opt := baseOptions()
			opt.Now = tc.now
			limit := reanchorLimit(opt)

			// An hour of planned hold at 86.55%, stored the way the
			// optimiser publishes it, then a charge and a hold at a new level.
			sch := steps(15*time.Minute, 0, 0, 0, 0, -4, 0, 0)
			hold := float64(float32(86.55)) / 100 * opt.CapacityKWh
			for i := range sch.Steps {
				v := hold
				if i >= 4 {
					v = hold + float64(i-3)*0.9
				}
				sch.Steps[i].PredictedSocKWh = &v
			}
			predicted, ok := sch.Steps[0].PredictedSocPercent(opt.CapacityKWh)
			if !ok {
				t.Fatal("the hold has no predicted state of charge")
			}

			// Exactly the prediction, a telemetry step either side, both
			// sides of the drift tolerance, and just inside the re-anchor
			// limit.
			var want []victron.Slot
			for _, soc := range []float64{
				predicted, predicted - 0.01, predicted + 0.01, 86.54, 86.56,
				predicted - 0.09, predicted - 0.11, predicted - limit + 0.01,
			} {
				opt.StartSoc = soc
				plan, err := Build(sch, opt)
				if err != nil {
					t.Fatalf("build at %.4f%%: %v", soc, err)
				}
				if want == nil {
					want = plan.Slots
					// The first step is its own window, and the rest of
					// the hold is one more.
					if len(want) < 2 || want[0].Duration != 15*time.Minute || want[1].Duration != 45*time.Minute {
						t.Fatalf("want the first step apart from the rest of the hold, got %+v", want)
					}
					continue
				}
				if !reflect.DeepEqual(plan.Slots, want) {
					t.Errorf("measured %.4f%% changed the windows:\n got  %+v\n want %+v", soc, plan.Slots, want)
				}
			}
		})
	}
}

// slotBoundaries is the part of a set of windows that decides which slot
// index each one is written to.
func slotBoundaries(slots []victron.Slot) []string {
	out := make([]string, len(slots))
	for i, s := range slots {
		out[i] = s.Start.UTC().Format(time.RFC3339) + "+" + s.Duration.String()
	}
	return out
}

// TestACareArrivalAfterTheActiveStepKeepsItsWindow pins that the hold after
// the step in progress keeps its arrival apart whether or not the step in
// progress takes its own prediction. When it does not, the battery enters the
// hold below the care target, and merged into the dwell the controller would
// spend the whole hold climbing.
func TestACareArrivalAfterTheActiveStepKeepsItsWindow(t *testing.T) {
	const target = 99.0
	opt := baseOptions()
	opt.Now = testNow.Add(5 * time.Minute)
	opt.Policy.ClampSoc = true

	sch := steps(15*time.Minute, 0.5, 0, 0, 0, 0)
	targetKWh := target / 100 * opt.CapacityKWh
	for i := range sch.Steps {
		v := targetKWh
		sch.Steps[i].PredictedSocKWh = &v
		if i > 0 {
			kwh := targetKWh
			sch.Steps[i].CareTargetKWh = &kwh
		}
	}
	for _, soc := range []float64{99.2, 98.99} {
		opt.StartSoc = soc
		plan, err := Build(sch, opt)
		if err != nil {
			t.Fatalf("build at %.2f%%: %v", soc, err)
		}
		if len(plan.Slots) != 3 || plan.Slots[1].Duration != 15*time.Minute {
			t.Errorf("measured %.2f%%: want the active step, the arrival and the dwell apart, got %+v", soc, plan.Slots)
		}
	}
}

// TestAHoldAfterAZeroExchangeWindowDoesNotFollowSocJitter: a SELFCONSUME
// window carries the measured state of charge forward, so the first planned
// hold behind it starts from the measurement just like a first step does.
func TestAHoldAfterAZeroExchangeWindowDoesNotFollowSocJitter(t *testing.T) {
	opt := zxOptions()

	sch := flag(steps(15*time.Minute, 0, 0, 0, 0), 0)
	for i := range sch.Steps {
		v := 0.5 * opt.CapacityKWh
		sch.Steps[i].PredictedSocKWh = &v
	}

	var want []string
	for _, soc := range []float64{50, 49.99, 50.01} {
		opt.StartSoc = soc
		plan, err := Build(sch, opt)
		if err != nil {
			t.Fatalf("build at %.2f%%: %v", soc, err)
		}
		if plan.ZeroExchangeSteps != 1 {
			t.Fatalf("the first step was not written as zero exchange: %+v", plan.Steps[0])
		}
		got := slotBoundaries(plan.Slots)
		if want == nil {
			want = got
			continue
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("measured %.2f%% moved the windows: got %v, want %v", soc, got, want)
		}
	}
}

// TestAnActiveStepKeepsItsWindowWhetherOrNotItsPredictionIsTaken pins the
// same for the powered step in progress: whether its end point is taken from
// the optimiser follows the measurement, so its window boundary must not.
func TestAnActiveStepKeepsItsWindowWhetherOrNotItsPredictionIsTaken(t *testing.T) {
	opt := baseOptions()
	opt.Now = testNow.Add(5 * time.Minute)

	sch := steps(15*time.Minute, 0.5, 0.5)
	v := 50.5 / 100 * opt.CapacityKWh
	sch.Steps[0].PredictedSocKWh = &v

	var want []string
	for _, soc := range []float64{50.5, 50.49} {
		opt.StartSoc = soc
		plan, err := Build(sch, opt)
		if err != nil {
			t.Fatalf("build at %.2f%%: %v", soc, err)
		}
		if soc == 50.49 && plan.Steps[0].Reanchored {
			t.Error("a prediction that reverses the planned discharge was taken")
		}
		got := slotBoundaries(plan.Slots)
		if want == nil {
			want = got
			continue
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("measured %.2f%% moved the windows: got %v, want %v", soc, got, want)
		}
	}
}

// TestAHoldAfterAPredictionFreeStepDoesNotFollowSocJitter: an idle step
// without a prediction carries the measured state of charge forward, so the
// planned hold behind it must not merge into it on one reading and not on
// the next.
func TestAHoldAfterAPredictionFreeStepDoesNotFollowSocJitter(t *testing.T) {
	opt := baseOptions()
	sch := steps(15*time.Minute, 0, 0, 0, 0)
	for i := 1; i < len(sch.Steps); i++ {
		v := 0.5 * opt.CapacityKWh
		sch.Steps[i].PredictedSocKWh = &v
	}
	var want []string
	for _, soc := range []float64{50, 49.99, 50.01} {
		opt.StartSoc = soc
		plan, err := Build(sch, opt)
		if err != nil {
			t.Fatalf("build at %.2f%%: %v", soc, err)
		}
		got := slotBoundaries(plan.Slots)
		if want == nil {
			want = got
			continue
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("measured %.2f%% moved the windows: got %v, want %v", soc, got, want)
		}
	}
}

// TestTheRunBehindTheActiveStepIsCutTheSameWayEitherWay: whether the step in
// progress takes its prediction follows the measurement, so the run behind it
// must be cut the same way in both cases. Behind a re-anchored step it has
// always been merged on its own first step's power; a step kept apart for a
// rejected prediction gets the same.
func TestTheRunBehindTheActiveStepIsCutTheSameWayEitherWay(t *testing.T) {
	opt := baseOptions()
	opt.Now = testNow.Add(5 * time.Minute)
	opt.Policy.ClampSoc = true

	for _, run := range [][]float64{
		{0.41, 0.59},
		{0.5, 0.59},
		{0.40, 0.56, 0.65, 0.47, 0.65, 0.47},
	} {
		var want []string
		for _, predictedPct := range []float64{49.9, 52} {
			kw := []float64{0.48}
			for i := 0; i < 40; i++ {
				kw = append(kw, run[i%len(run)])
			}
			sch := steps(15*time.Minute, kw...)
			v := predictedPct / 100 * opt.CapacityKWh
			sch.Steps[0].PredictedSocKWh = &v

			plan, err := Build(sch, opt)
			if err != nil {
				t.Fatalf("build: %v", err)
			}
			if taken := predictedPct < 50; plan.Steps[0].Reanchored != taken {
				t.Fatalf("predicted %.1f%%: re-anchored = %v, want %v", predictedPct, plan.Steps[0].Reanchored, taken)
			}
			got := slotBoundaries(plan.Slots)
			if want == nil {
				want = got
				continue
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("run %v: taking the active prediction or not cut it differently:\n taken    %v\n rejected %v", run, want, got)
			}
		}
	}
}

// TestARejectedHoldDoesNotStandInForTheMeasurementTracking: a hold whose
// prediction is not taken keeps the measured state of charge as its target,
// so the first hold behind it that does take its prediction still starts from
// the measurement and is kept apart too.
func TestARejectedHoldDoesNotStandInForTheMeasurementTracking(t *testing.T) {
	opt := baseOptions()
	opt.Policy.SocTolerancePct = 0.05 // the re-anchor limit

	sch := steps(15*time.Minute, 0, 0, 0, 0, 0, 0)
	for i, pct := range []float64{50.12, 50.12, 50, 50, 50, 50} {
		v := pct / 100 * opt.CapacityKWh
		sch.Steps[i].PredictedSocKWh = &v
	}
	var want []string
	for _, soc := range []float64{50, 49.99, 50.01} {
		opt.StartSoc = soc
		plan, err := Build(sch, opt)
		if err != nil {
			t.Fatalf("build at %.2f%%: %v", soc, err)
		}
		got := slotBoundaries(plan.Slots)
		if want == nil {
			want = got
			// The rejected holds merge with each other rather than
			// spending a slot each.
			if len(got) != 3 {
				t.Errorf("want the rejected holds, the first taken one and the rest, got %v", got)
			}
			continue
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("measured %.2f%% moved the windows: got %v, want %v", soc, got, want)
		}
	}
}

// TestATopHoldDeclineDoesNotMoveTheWindowsBehindIt: whether the active step
// self-consumes or is declined as a hold at the top follows the measured
// state of charge. Its own strategy may change with it; the windows behind
// it must not move.
func TestATopHoldDeclineDoesNotMoveTheWindowsBehindIt(t *testing.T) {
	opt := zxOptions()
	opt.Now = testNow.Add(5 * time.Minute)
	opt.Policy.ClampSoc = true

	sch := flag(steps(15*time.Minute, 0, 0, 0, 0), 0)
	for i := range sch.Steps {
		v := 99.89 / 100 * opt.CapacityKWh
		sch.Steps[i].PredictedSocKWh = &v
	}
	var want []string
	for _, soc := range []float64{99.89, 99.90} {
		opt.StartSoc = soc
		plan, err := Build(sch, opt)
		if err != nil {
			t.Fatalf("build at %.2f%%: %v", soc, err)
		}
		if declined := soc >= topHoldPct; (plan.Steps[0].ZeroExchangeDeclined == DeclinedTopHold) != declined {
			t.Fatalf("measured %.2f%%: declined = %q, want declined %v", soc, plan.Steps[0].ZeroExchangeDeclined, declined)
		}
		got := slotBoundaries(plan.Slots)
		if want == nil {
			want = got
			continue
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("measured %.2f%% moved the windows: got %v, want %v", soc, got, want)
		}
	}
}

// TestAPlannedTopHoldIsAnOrdinaryPlannedHold: a flagged hold the optimiser
// itself planned at the top is declined on every reading, so it is kept apart
// like any other planned hold and the windows behind it do not move.
func TestAPlannedTopHoldIsAnOrdinaryPlannedHold(t *testing.T) {
	opt := zxOptions()
	opt.Now = testNow.Add(5 * time.Minute)
	opt.Policy.ClampSoc = true

	sch := flag(steps(15*time.Minute, 0, 0, -2, -2), 0, 1)
	for i := range sch.Steps {
		v := opt.CapacityKWh
		sch.Steps[i].PredictedSocKWh = &v
	}
	var want []string
	for _, soc := range []float64{100, 99.99} {
		opt.StartSoc = soc
		plan, err := Build(sch, opt)
		if err != nil {
			t.Fatalf("build at %.2f%%: %v", soc, err)
		}
		got := slotBoundaries(plan.Slots)
		if want == nil {
			want = got
			continue
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("measured %.2f%% moved the windows: got %v, want %v", soc, got, want)
		}
	}
}

// TestABoundaryKeptApartNeverCostsCoverage: with a tight slot budget, or a
// start the optimiser predicted rather than one that was measured, a planned
// hold is written as one window, as it always was.
func TestABoundaryKeptApartNeverCostsCoverage(t *testing.T) {
	for _, tc := range []struct {
		name   string
		source string
		slots  int
	}{
		{"one slot, measured start", StartSocMeasured, 1},
		{"predicted start", StartSocPredicted, 48},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opt := baseOptions()
			opt.StartSocSource = tc.source
			opt.MaxSlots = tc.slots
			sch := steps(15*time.Minute, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0)
			for i := range sch.Steps {
				v := 0.5 * opt.CapacityKWh
				sch.Steps[i].PredictedSocKWh = &v
			}
			plan, err := Build(sch, opt)
			if err != nil {
				t.Fatalf("build: %v", err)
			}
			if plan.TruncatedSteps != 0 || len(plan.Slots) != 1 || !plan.LastSlotEnd.Equal(testNow.Add(3*time.Hour)) {
				t.Errorf("want the whole hold in one window, got %d slots ending %s, %d steps truncated",
					len(plan.Slots), plan.LastSlotEnd, plan.TruncatedSteps)
			}
		})
	}
}
