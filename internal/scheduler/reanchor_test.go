package scheduler

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// activeOptions is baseOptions evaluated part-way into the first step, with
// the measured state of charge given.
func activeOptions(into time.Duration, soc float64) Options {
	opt := baseOptions()
	opt.Now = testNow.Add(into)
	opt.StartSoc = soc
	return opt
}

// TestActiveStepTargetIsStable: while the battery tracks the plan, the step
// in progress keeps the optimiser's end point from one evaluation to the
// next, so neither it nor the windows chained from it are rewritten.
//
// 8 kW for 15 minutes on 32 kWh at 95% discharge efficiency is 6.58%: from
// 50% the optimiser predicts 43%. Three minutes in the battery is at 49%,
// four minutes in at 48%; the measured projections are 43.74% and 43.17%.
func TestActiveStepTargetIsStable(t *testing.T) {
	sch := steps(q, 8, 8, -4)
	sch.Steps[0].PredictedSoc = ptr(43)

	a := build(t, sch, activeOptions(3*time.Minute, 49))
	b := build(t, sch, activeOptions(4*time.Minute, 48))

	for _, plan := range []Plan{a, b} {
		st := plan.Steps[0]
		if !st.InProgress || !st.Reanchored || st.SocEnd != 43 {
			t.Fatalf("step in progress: in_progress %t, reanchored %t, soc_end %.2f; want true, true, 43",
				st.InProgress, st.Reanchored, st.SocEnd)
		}
		if plan.Steps[1].Reanchored {
			t.Error("a future step was reanchored")
		}
	}
	if len(a.Slots) != len(b.Slots) {
		t.Fatalf("slot count changed between evaluations: %d vs %d", len(a.Slots), len(b.Slots))
	}
	for i := range a.Slots {
		if a.Slots[i].TargetSoc != b.Slots[i].TargetSoc {
			t.Errorf("slot %d target moved between evaluations: %.4f -> %.4f", i, a.Slots[i].TargetSoc, b.Slots[i].TargetSoc)
		}
	}
	// The two discharge steps have the same power and would otherwise be
	// one window; the re-anchored one keeps its own end.
	if got, want := a.Slots[0].Start.Add(a.Slots[0].Duration), testNow.Add(q); !got.Equal(want) {
		t.Errorf("the re-anchored window ends at %s, want %s", got, want)
	}
}

// TestActiveReanchorBounds: the optimiser's end point is not adopted when it
// is too far from the measured projection, when it would reverse the planned
// direction, or for a zero-exchange step.
func TestActiveReanchorBounds(t *testing.T) {
	t.Run("too far", func(t *testing.T) {
		// Four minutes in, still at 50%: the measured projection is 45.18%,
		// 2.18% from the prediction. The battery lags; keep measuring.
		sch := steps(q, 8, 8)
		sch.Steps[0].PredictedSoc = ptr(43)
		plan := build(t, sch, activeOptions(4*time.Minute, 50))
		if st := plan.Steps[0]; st.Reanchored || st.SocEnd == 43 {
			t.Errorf("adopted a prediction 2.18%% away: soc_end %.2f", st.SocEnd)
		}
	})
	t.Run("reversal", func(t *testing.T) {
		// A discharge step whose predicted end lies above the measured
		// state of charge would ask the controller to charge.
		sch := steps(q, 0.5, 0.5)
		sch.Steps[0].PredictedSoc = ptr(50.5)
		plan := build(t, sch, activeOptions(5*time.Minute, 50))
		if plan.Steps[0].Reanchored {
			t.Errorf("adopted a prediction that reverses a discharge: soc_end %.2f", plan.Steps[0].SocEnd)
		}
	})
	t.Run("zero exchange", func(t *testing.T) {
		sch := flag(steps(q, 1, 1), 0)
		sch.Steps[0].PredictedSoc = ptr(48)
		opt := zxOptions()
		opt.Now = testNow.Add(3 * time.Minute)
		plan := build(t, sch, opt)
		if st := plan.Steps[0]; !st.ZeroExchange || st.Reanchored {
			t.Errorf("zero exchange %t, reanchored %t; want true, false", st.ZeroExchange, st.Reanchored)
		}
	})
	t.Run("without a prediction", func(t *testing.T) {
		plan := build(t, steps(q, 8), activeOptions(4*time.Minute, 48))
		if plan.Steps[0].Reanchored {
			t.Error("reanchored without a prediction")
		}
	})
}

// TestActiveReanchorStillChecksTheSocWindow: the adopted end point goes
// through the same min/max rule as any other target.
//
// min_soc 20, tolerance 2. Measured 21% and 2 kW for the 10 minutes left is
// 1.10%, so the measured projection ends at 19.90%, inside 18%. The
// prediction of 17.95% is within 2% of it and is adopted, which takes the
// step below 18%: rejected, or clamped to 20%.
func TestActiveReanchorStillChecksTheSocWindow(t *testing.T) {
	sch := steps(q, 2)
	sch.Steps[0].PredictedSoc = ptr(17.95)
	opt := activeOptions(5*time.Minute, 21)
	if _, err := Build(sch, opt); err == nil || !strings.Contains(err.Error(), "outside the allowed") {
		t.Fatalf("err = %v, want the soc window rejection", err)
	}
	opt.Policy.ClampSoc = true
	opt.Battery.MaxDischargeKW = 5
	plan := build(t, sch, opt)
	st := plan.Steps[0]
	if !st.Clamped || st.SocEnd != opt.Battery.MinSoc {
		t.Errorf("clamped %t, soc_end %.2f; want true, %.1f", st.Clamped, st.SocEnd, opt.Battery.MinSoc)
	}
	// The catch-up is to the 20% that is written: 1% of 32 kWh in 10
	// minutes is 1.92 kW DC, 1.82 kW AC. Not the 5.56 kW the unclamped
	// prediction would take, and nothing to warn about at a 5 kW limit.
	if st.CatchUpKW < 1.8 || st.CatchUpKW > 1.85 {
		t.Errorf("catch_up_kw = %.3f, want about 1.82", st.CatchUpKW)
	}
	for _, w := range plan.Warnings {
		if strings.Contains(w.Message, "will end short") {
			t.Errorf("warned about a target that is not written: %s", w)
		}
	}
}

// TestActiveDriftIsReportedAtItsOwnLimit: with a soc tolerance above 2, a
// window in progress that disagrees by more than 2 points is not
// re-anchored, and says so, although the idle windows' limit is not reached.
func TestActiveDriftIsReportedAtItsOwnLimit(t *testing.T) {
	sch := steps(q, 8, 8)
	sch.Steps[0].PredictedSoc = ptr(43)
	opt := activeOptions(4*time.Minute, 50) // measured projection 45.18%, 2.18% away
	opt.Policy.SocTolerancePct = 5
	plan := build(t, sch, opt)
	if plan.Steps[0].Reanchored {
		t.Fatal("re-anchored beyond the 2% limit")
	}
	found := false
	for _, w := range plan.Warnings {
		found = found || strings.Contains(w.Message, "window in progress and this executor's projection disagree by 2.18%")
	}
	if !found {
		t.Errorf("no drift warning for the window in progress in %q", plan.Warnings)
	}
}

// TestActiveReanchorReportsAnUnreachableCatchUp: an end point the battery
// cannot reach in the time left at its power limit is reported, and adopted
// anyway: the controller runs at its limit and ends short.
//
// 4 kW with max_discharge_kw 5. Five minutes in at 50%, the measured
// projection is 50 - 4*10/60/0.95/32*100 = 47.81%; the prediction 46% is
// 1.81% away. Reaching it takes 4%, 1.28 kWh in 10 minutes, 7.3 kW on the
// AC side.
func TestActiveReanchorReportsAnUnreachableCatchUp(t *testing.T) {
	sch := steps(q, 4)
	sch.Steps[0].PredictedSoc = ptr(46)
	opt := activeOptions(5*time.Minute, 50)
	opt.Battery.MaxDischargeKW = 5
	plan := build(t, sch, opt)
	st := plan.Steps[0]
	if !st.Reanchored || st.CatchUpKW < 7 || st.CatchUpKW > 7.5 {
		t.Fatalf("reanchored %t, catch_up_kw %.2f; want true, about 7.3", st.Reanchored, st.CatchUpKW)
	}
	found := false
	for _, w := range plan.Warnings {
		found = found || strings.Contains(w.Message, "will end short of the target")
	}
	if !found {
		t.Errorf("no catch-up warning in %q", plan.Warnings)
	}

	// The same gap in the last minutes is not reported.
	opt = activeOptions(11*time.Minute, 48.5)
	opt.Battery.MaxDischargeKW = 5
	plan = build(t, sch, opt)
	for _, w := range plan.Warnings {
		if strings.Contains(w.Message, "will end short") {
			t.Errorf("catch-up reported with %s left: %s", testNow.Add(q).Sub(opt.Now), w)
		}
	}
}

// TestLaterStepsChainFromTheAdoptedEndPoint: the steps after the re-anchored
// one integrate from the optimiser's end point, in both directions. A
// lagging discharge moves the rest of the plan down to the optimiser's
// trajectory; a lagging charge moves it up.
func TestLaterStepsChainFromTheAdoptedEndPoint(t *testing.T) {
	for _, tc := range []struct {
		name      string
		kw        float64
		soc       float64
		predicted float64
	}{
		{"lagging discharge", 8, 49, 43},
		{"lagging charge", -8, 51, 56.5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sch := steps(q, tc.kw, tc.kw)
			sch.Steps[0].PredictedSoc = ptr(tc.predicted)
			opt := activeOptions(3*time.Minute, tc.soc)
			plan := build(t, sch, opt)
			if !plan.Steps[0].Reanchored {
				t.Fatalf("not reanchored: soc_end %.2f", plan.Steps[0].SocEnd)
			}
			want := tc.predicted + socDelta(tc.kw, q, opt)
			if got := plan.Steps[1].SocEnd; abs(got-want) > 1e-9 {
				t.Errorf("next step ends at %.4f, want %.4f", got, want)
			}
		})
	}
}

func abs(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}

// TestCatchUpWarningKeyIsStableAcrossCycles: the plan is rebuilt every
// minute from the same solve, and the power the catch-up needs grows as the
// window runs out. The message changes with it; the key must not, or the
// service would log the warning every cycle.
func TestCatchUpWarningKeyIsStableAcrossCycles(t *testing.T) {
	sch := steps(q, 4)
	sch.Steps[0].PredictedSoc = ptr(46)
	catchUp := func(elapsed time.Duration, soc float64) Warning {
		t.Helper()
		opt := activeOptions(elapsed, soc)
		opt.Battery.MaxDischargeKW = 5
		for _, w := range build(t, sch, opt).Warnings {
			if strings.Contains(w.Message, "will end short") {
				return w
			}
		}
		t.Fatalf("no catch-up warning %s into the window", elapsed)
		return Warning{}
	}
	a, b := catchUp(5*time.Minute, 50), catchUp(6*time.Minute, 49.9)
	if a.Message == b.Message {
		t.Fatalf("the messages should differ, both are %q", a.Message)
	}
	if a.Key == "" || a.Key != b.Key {
		t.Errorf("keys %q and %q, want one non-empty key", a.Key, b.Key)
	}
}

// TestWarningsMarshalAsStrings: /last-plan shows the messages as a list of
// strings, as it did before warnings had keys.
func TestWarningsMarshalAsStrings(t *testing.T) {
	data, err := json.Marshal(Plan{Warnings: []Warning{{Key: "k", Message: "m"}}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"warnings":["m"]`) {
		t.Errorf("plan JSON = %s, want warnings as plain strings", data)
	}
}

// TestCatchUpIsJudgedInBatteryUnits: venus-dynamicess asks for the gap times
// BatteryCapacity over the time left, a battery-side (DC) rate, and caps it at
// the limit this executor writes from max_charge_kw / max_discharge_kw. The
// warning must make the same comparison, not compare the AC equivalent.
//
// 32 kWh, ten minutes left, limits 10 kW.
//   - Discharge 50% -> 44.6%: 5.4% is 10.37 kW at the battery, over the limit,
//     while its AC equivalent (9.85 kW) is under it. It must warn.
//   - Charge 50% -> 55.16%: 5.16% is 9.9 kW at the battery, under the limit,
//     while its AC equivalent (10.42 kW) is over it. It must not warn.
func TestCatchUpIsJudgedInBatteryUnits(t *testing.T) {
	warned := func(kw, predicted float64) bool {
		t.Helper()
		sch := steps(q, kw, kw)
		sch.Steps[0].PredictedSoc = ptr(predicted)
		opt := activeOptions(5*time.Minute, 50)
		opt.Battery.MaxChargeKW, opt.Battery.MaxDischargeKW = 10, 10
		plan := build(t, sch, opt)
		if !plan.Steps[0].Reanchored {
			t.Fatalf("step in progress was not re-anchored to %.2f%%", predicted)
		}
		for _, w := range plan.Warnings {
			if strings.Contains(w.Message, "will end short") {
				return true
			}
		}
		return false
	}
	if !warned(8, 44.6) {
		t.Error("a discharge that needs 10.37 kW at the battery was not reported")
	}
	if warned(-8, 55.16) {
		t.Error("a charge that needs 9.9 kW at the battery was reported as unreachable")
	}
}
