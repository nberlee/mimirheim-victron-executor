package scheduler

import (
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/nberlee/mimirheim-victron-executor/internal/config"
	"github.com/nberlee/mimirheim-victron-executor/internal/mimirheim"
	"github.com/nberlee/mimirheim-victron-executor/internal/victron"
)

// topOffOptions is a 50 kWh battery a little below full, with top-off on.
func topOffOptions() Options {
	opt := baseOptions()
	opt.CapacityKWh = 50
	opt.StartSoc = 98.78
	opt.StartSocSource = StartSocMeasured
	opt.Policy.TopOff = config.TopOff{Enabled: true, FromSoc: 97, Lookahead: config.Duration(4 * time.Hour)}
	return opt
}

// topOffSchedule is the shape that kept a battery from ever getting full:
// three idle quarter-hours at the measured state of charge, one quarter-hour
// that charges the rest at a rate the battery cannot take that close to the
// top, a hold at 100% and then a discharge.
func topOffSchedule(opt Options) mimirheim.Schedule {
	sch := steps(15*time.Minute, 0, 0, 0, -2.568, 0, 0, 0, 0, 1.5, 1.5)
	soc := []float64{98.78, 98.78, 98.78, 100, 100, 100, 100, 100, 99.2, 98.4}
	for i := range sch.Steps {
		kwh := soc[i] / 100 * opt.CapacityKWh
		sch.Steps[i].PredictedSocKWh = &kwh
	}
	return sch
}

func TestTopOffChargesStraightThroughToFull(t *testing.T) {
	opt := topOffOptions()
	plan, err := Build(topOffSchedule(opt), opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if plan.TopOffSteps != 4 {
		t.Fatalf("top-off steps = %d, want 4", plan.TopOffSteps)
	}
	if want := testNow.Add(time.Hour); plan.TopOffUntil == nil || !plan.TopOffUntil.Equal(want) {
		t.Fatalf("top-off until = %v, want %v", plan.TopOffUntil, want)
	}
	for i := 0; i < 4; i++ {
		st := plan.Steps[i]
		if !st.TopOff || st.SocEnd != 100 || st.Intent != IntentCharge {
			t.Errorf("step %d = top_off %t, soc end %.2f, intent %s; want a charge to 100", i, st.TopOff, st.SocEnd, st.Intent)
		}
	}
	if plan.Steps[4].TopOff {
		t.Errorf("the hold after the arrival must be left alone")
	}

	// The step in progress has its own quarter-hour window, so the rate the
	// controller computes from the gap is not spread over the whole climb.
	if len(plan.Slots) < 3 {
		t.Fatalf("got %d slots, want at least 3", len(plan.Slots))
	}
	if d := plan.Slots[0].Duration; d != 15*time.Minute {
		t.Errorf("first slot lasts %s, want 15m", d)
	}
	for i := 0; i < 2; i++ {
		if plan.Slots[i].TargetSoc != 100 {
			t.Errorf("slot %d target = %.2f, want 100", i, plan.Slots[i].TargetSoc)
		}
	}
	if s := plan.Slots[1]; !s.Start.Equal(testNow.Add(15*time.Minute)) || s.Duration != 45*time.Minute {
		t.Errorf("second slot = %s for %s, want the rest of the climb", s.Start, s.Duration)
	}
	if s := plan.Slots[2]; !s.Start.Equal(testNow.Add(time.Hour)) {
		t.Errorf("the hold starts at %s, want %s", s.Start, testNow.Add(time.Hour))
	}
}

func TestTopOffInProgressStepStaysShort(t *testing.T) {
	opt := topOffOptions()
	opt.Now = testNow.Add(20 * time.Minute)
	plan, err := Build(topOffSchedule(opt), opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	s := plan.Slots[0]
	if !s.Start.Equal(testNow.Add(15*time.Minute)) || s.Duration != 15*time.Minute || s.TargetSoc != 100 {
		t.Errorf("first slot = %s for %s to %.2f, want the step in progress alone, to 100", s.Start, s.Duration, s.TargetSoc)
	}
}

func TestTopOffLeavesThePlanAlone(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Options, *mimirheim.Schedule)
	}{
		{"disabled", func(o *Options, _ *mimirheim.Schedule) { o.Policy.TopOff.Enabled = false }},
		{"below from_soc", func(o *Options, _ *mimirheim.Schedule) { o.StartSoc = 96.5 }},
		{"start soc is the optimiser's prediction", func(o *Options, _ *mimirheim.Schedule) { o.StartSocSource = StartSocPredicted }},
		{"arrival ends after the lookahead", func(o *Options, _ *mimirheim.Schedule) {
			// The arrival step starts at 0:45 but ends at 1:00.
			o.Policy.TopOff.Lookahead = config.Duration(45 * time.Minute)
		}},
		{"a zero-exchange step comes first, even if gated", func(_ *Options, s *mimirheim.Schedule) {
			on := true
			s.Steps[1].ZeroExchange = &on
		}},
		{"a step without a prediction comes first", func(_ *Options, s *mimirheim.Schedule) { s.Steps[1].PredictedSocKWh = nil }},
		{"the plan stops just below full", func(o *Options, s *mimirheim.Schedule) {
			for i := 3; i < 8; i++ {
				kwh := 0.9995 * o.CapacityKWh
				s.Steps[i].PredictedSocKWh = &kwh
			}
		}},
		{"full and planned full throughout", func(o *Options, s *mimirheim.Schedule) {
			o.StartSoc = 100
			s.Steps[3].BatteryKW = 0
			for i := 0; i < 8; i++ {
				kwh := o.CapacityKWh
				s.Steps[i].PredictedSocKWh = &kwh
			}
		}},
		{"a discharge comes first", func(_ *Options, s *mimirheim.Schedule) { s.Steps[1].BatteryKW = 1 }},
		{"a care hold comes first", func(o *Options, s *mimirheim.Schedule) {
			kwh := 0.9878 * o.CapacityKWh
			s.Steps[1].CareTargetKWh = &kwh
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opt := topOffOptions()
			sch := topOffSchedule(opt)
			tc.mutate(&opt, &sch)
			plan, err := Build(sch, opt)
			if err != nil {
				t.Fatalf("build: %v", err)
			}
			if plan.TopOffSteps != 0 || plan.TopOffUntil != nil {
				t.Fatalf("top-off rewrote %d steps", plan.TopOffSteps)
			}
			for i, st := range plan.Steps {
				if st.TopOff {
					t.Errorf("step %d is marked top-off", i)
				}
			}
			if opt.StartSoc < 100 && math.Abs(plan.Slots[0].TargetSoc-100) < 1e-9 && plan.Steps[0].Intent == IntentIdle {
				t.Errorf("the first idle window was raised to 100")
			}
		})
	}
}

// A shunt that syncs to 100% ahead of the plan must not be sent back down to
// the targets still predicted below full, or the window flips between
// discharging to them and top-off charging back up.
func TestTopOffHoldsAFullBatteryUntilThePlannedArrival(t *testing.T) {
	opt := topOffOptions()
	opt.StartSoc = 100
	plan, err := Build(topOffSchedule(opt), opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if plan.TopOffSteps != 4 {
		t.Fatalf("top-off steps = %d, want 4", plan.TopOffSteps)
	}
	for i := 0; i < 2; i++ {
		if plan.Slots[i].TargetSoc != 100 {
			t.Errorf("slot %d target = %.2f, want 100", i, plan.Slots[i].TargetSoc)
		}
	}
}

// Charging early moves the measured state of charge away from the optimiser's
// predictions for the steps in between. With a tight tolerance the projection
// would reject those steps, or project the planned charge past the maximum,
// before top-off ever saw them.
func TestTopOffSurvivesATightTolerance(t *testing.T) {
	opt := topOffOptions()
	opt.Policy.SocTolerancePct = 0.2
	opt.StartSoc = 99.0
	plan, err := Build(topOffSchedule(opt), opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if plan.TopOffSteps != 4 || plan.Slots[0].TargetSoc != 100 {
		t.Fatalf("top-off steps = %d, first target %.2f; want 4 and 100", plan.TopOffSteps, plan.Slots[0].TargetSoc)
	}
}

// A top-off step in progress has a fixed target, so it carries no re-anchor,
// no catch-up and no warning about a target that moves.
func TestTopOffInProgressStepHasNoReanchorWarnings(t *testing.T) {
	opt := topOffOptions()
	opt.Now = testNow.Add(50 * time.Minute)
	opt.StartSoc = 97.2
	plan, err := Build(topOffSchedule(opt), opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	st := plan.Steps[0]
	if !st.TopOff || st.Reanchored || st.CatchUpKW != 0 {
		t.Errorf("step in progress: top_off %t, reanchored %t, catch-up %.2f", st.TopOff, st.Reanchored, st.CatchUpKW)
	}
	if len(plan.Warnings) != 0 {
		t.Errorf("warnings = %v, want none", plan.Warnings)
	}
}

// Once the steps before the arrival have expired, a battery that is already
// full enters the arrival step itself. Integrated from a measured 100%, the
// rest of its planned charge would project past the maximum and, with a tight
// tolerance, reject the whole plan.
func TestTopOffCoversAFullBatteryInTheArrivalStep(t *testing.T) {
	opt := topOffOptions()
	opt.Now = testNow.Add(50 * time.Minute)
	opt.StartSoc = 100
	opt.Policy.SocTolerancePct = 0.2
	plan, err := Build(topOffSchedule(opt), opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if plan.TopOffSteps != 1 || plan.Slots[0].TargetSoc != 100 {
		t.Fatalf("top-off steps = %d, first target %.2f; want 1 and 100", plan.TopOffSteps, plan.Slots[0].TargetSoc)
	}
}

// TestTopOffDoesNotMoveTheWindowsBehindTheHold: whether top-off applies
// follows the measured state of charge, at from_soc. The climb it writes
// replaces a step in progress that is kept apart anyway, and the hold behind
// it must be cut the same way on both sides, or every later slot moves.
func TestTopOffDoesNotMoveTheWindowsBehindTheHold(t *testing.T) {
	opt := topOffOptions()
	opt.CapacityKWh = 32
	opt.Now = testNow.Add(time.Minute)
	opt.Policy.ClampSoc = true

	sch := steps(15*time.Minute, -4, 0, 0, 0, 0, 1.5, 1.5)
	soc := []float64{100, 100, 100, 100, 100, 99.2, 98.4}
	for i := range sch.Steps {
		kwh := soc[i] / 100 * opt.CapacityKWh
		sch.Steps[i].PredictedSocKWh = &kwh
	}
	var want []string
	for _, start := range []float64{opt.Policy.TopOff.FromSoc - 0.01, opt.Policy.TopOff.FromSoc} {
		opt.StartSoc = start
		plan, err := Build(sch, opt)
		if err != nil {
			t.Fatalf("build at %.2f%%: %v", start, err)
		}
		if topOff := start >= opt.Policy.TopOff.FromSoc; (plan.TopOffSteps > 0) != topOff {
			t.Fatalf("at %.2f%%: top-off steps = %d, want top-off %v", start, plan.TopOffSteps, topOff)
		}
		got := slotBoundaries(plan.Slots)
		if want == nil {
			want = got
			continue
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("at %.2f%% the windows moved: got %v, want %v", start, got, want)
		}
	}
}

// TestTopOffOfAHoldDoesNotMoveTheWindowsBehindIt is the same where top-off
// replaces an idle step: the hold behind it must be cut as it is when the
// replaced step holds and takes its prediction.
func TestTopOffOfAHoldDoesNotMoveTheWindowsBehindIt(t *testing.T) {
	opt := topOffOptions()
	opt.CapacityKWh = 32
	opt.Now = testNow.Add(time.Minute)
	opt.Policy.ClampSoc = true
	opt.Policy.TopOff.FromSoc = 99

	sch := steps(15*time.Minute, 0, 0, 0, 0, 1.5, 1.5)
	soc := []float64{100, 100, 100, 100, 99.2, 98.4}
	for i := range sch.Steps {
		kwh := soc[i] / 100 * opt.CapacityKWh
		sch.Steps[i].PredictedSocKWh = &kwh
	}
	var want []victron.Slot
	for _, start := range []float64{opt.Policy.TopOff.FromSoc - 0.01, opt.Policy.TopOff.FromSoc} {
		opt.StartSoc = start
		plan, err := Build(sch, opt)
		if err != nil {
			t.Fatalf("build at %.2f%%: %v", start, err)
		}
		if topOff := start >= opt.Policy.TopOff.FromSoc; (plan.TopOffSteps > 0) != topOff {
			t.Fatalf("at %.2f%%: top-off steps = %d, want top-off %v", start, plan.TopOffSteps, topOff)
		}
		if want == nil {
			want = plan.Slots
			continue
		}
		if !reflect.DeepEqual(slotBoundaries(plan.Slots), slotBoundaries(want)) {
			t.Errorf("at %.2f%% the windows moved: got %v, want %v", start, slotBoundaries(plan.Slots), slotBoundaries(want))
		}
		for i := range want {
			if plan.Slots[i].TargetSoc != want[i].TargetSoc {
				t.Errorf("at %.2f%% window %d targets %.4f%%, want %.4f%%", start, i, plan.Slots[i].TargetSoc, want[i].TargetSoc)
			}
		}
	}
}

// TestTopOffKeepsTheBoundariesOfTheClimbItReplaces covers climbs of several
// steps on both sides of from_soc: a hold inside the climb that would be kept
// apart without top-off, and an idle step between two charges whose
// prediction is judged on the trajectory it was planned on, not on the full
// battery top-off writes in front of it.
func TestTopOffKeepsTheBoundariesOfTheClimbItReplaces(t *testing.T) {
	for _, tc := range []struct {
		name     string
		kw       []float64
		soc      []float64
		exportAt int
	}{
		{"sub-deadband holds inside the climb", []float64{-4, -0.04, -0.04, 0, 0}, []float64{99.94, 99.97, 100, 100, 100}, -1},
		{"an idle step between two charges", []float64{-0.5, 0, -4, 0, 0}, []float64{97.03125, 97.03125, 100, 100, 100}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opt := topOffOptions()
			opt.CapacityKWh = 32
			opt.Now = testNow.Add(time.Minute)
			opt.Policy.ClampSoc = true

			sch := steps(15*time.Minute, tc.kw...)
			for i := range sch.Steps {
				kwh := tc.soc[i] / 100 * opt.CapacityKWh
				sch.Steps[i].PredictedSocKWh = &kwh
			}
			if tc.exportAt >= 0 {
				sch.Steps[tc.exportAt].GridExport = 1
			}
			var want []string
			for _, start := range []float64{opt.Policy.TopOff.FromSoc - 0.01, opt.Policy.TopOff.FromSoc} {
				opt.StartSoc = start
				plan, err := Build(sch, opt)
				if err != nil {
					t.Fatalf("build at %.2f%%: %v", start, err)
				}
				if topOff := start >= opt.Policy.TopOff.FromSoc; (plan.TopOffSteps > 0) != topOff {
					t.Fatalf("at %.2f%%: top-off steps = %d, want top-off %v", start, plan.TopOffSteps, topOff)
				}
				got := slotBoundaries(plan.Slots)
				if want == nil {
					want = got
					continue
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("at %.2f%% the windows moved: got %v, want %v", start, got, want)
				}
			}
		})
	}
}
