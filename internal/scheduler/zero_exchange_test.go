package scheduler

import (
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nberlee/mimirheim-victron-executor/internal/mimirheim"
	"github.com/nberlee/mimirheim-victron-executor/internal/victron"
)

const q = 15 * time.Minute

func ptr(v float64) *float64 { return &v }

// zxOptions is baseOptions with the ESS floor at battery.min_soc (20%) and
// a selfconsume window holding the grid at 0 W, as on a Multi RS.
func zxOptions() Options {
	opt := baseOptions()
	opt.EssMinSoc = ptr(opt.Battery.MinSoc)
	opt.SelfConsumeGridSetpointW = ptr(0)
	return opt
}

// flag marks the given step indices as zero-exchange steps enforced by the
// battery, and every other step as explicitly not enforced, the way a
// Mimirheim with the capability on publishes them.
func flag(sch mimirheim.Schedule, idx ...int) mimirheim.Schedule {
	on := map[int]bool{}
	for _, i := range idx {
		on[i] = true
	}
	for i := range sch.Steps {
		v := on[i]
		sch.Steps[i].ZeroExchange = &v
	}
	sch.ZeroExchangeCapable = true
	return sch
}

func build(t *testing.T, sch mimirheim.Schedule, opt Options) Plan {
	t.Helper()
	plan, err := Build(sch, opt)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	return plan
}

func strategies(plan Plan) []victron.Strategy {
	out := make([]victron.Strategy, len(plan.Steps))
	for i, s := range plan.Steps {
		out[i] = s.Strategy
	}
	return out
}

const (
	ts = victron.StrategyTargetSoc
	sc = victron.StrategySelfConsume
)

// TestZeroExchangeGatedChangesNothing: when the gate fails, a schedule that
// carries flags converts exactly like the same schedule without them.
func TestZeroExchangeGatedChangesNothing(t *testing.T) {
	opt := zxOptions()
	opt.EssMinSoc = nil
	plain := steps(q, 2, 2, -1, 0, 0, 1.5, -3)
	plain.Steps[3].PredictedSocKWh = ptr(16)
	want := build(t, plain, opt)
	if want.ZeroExchangeDisabledReason != "" {
		t.Errorf("a schedule without flags reports a reason: %q", want.ZeroExchangeDisabledReason)
	}

	flagged := flag(steps(q, 2, 2, -1, 0, 0, 1.5, -3), 1, 2, 3, 4)
	flagged.Steps[3].PredictedSocKWh = ptr(16)
	got := build(t, flagged, opt)

	if !reflect.DeepEqual(got.Slots, want.Slots) {
		t.Errorf("slots differ with the gate closed:\n got  %+v\n want %+v", got.Slots, want.Slots)
	}
	if got.ZeroExchangeSteps != 0 || got.ZeroExchangeDisabledReason == "" {
		t.Errorf("gate closed: %d zero exchange steps, reason %q", got.ZeroExchangeSteps, got.ZeroExchangeDisabledReason)
	}
}

// TestZeroExchangeOnFlaggedStepsOnly: exactly the flagged steps are written
// as SELFCONSUME, and contiguous ones share a window.
func TestZeroExchangeOnFlaggedStepsOnly(t *testing.T) {
	sch := flag(steps(q, 1, -1, 0.5, 2, 1), 1, 2, 3)
	plan := build(t, sch, zxOptions())

	if got, want := strategies(plan), []victron.Strategy{ts, sc, sc, sc, ts}; !reflect.DeepEqual(got, want) {
		t.Fatalf("strategies = %v, want %v", got, want)
	}
	if len(plan.Slots) != 3 {
		t.Fatalf("slots = %d, want 3 (one merged zero-exchange window): %+v", len(plan.Slots), plan.Slots)
	}
	if plan.Slots[1].Strategy != sc || plan.Slots[1].Duration != 3*q {
		t.Errorf("middle slot = %+v, want one 45m selfconsume window", plan.Slots[1])
	}
	if plan.Slots[1].TargetSoc != plan.Steps[3].SocEnd {
		t.Errorf("merged target = %.2f, want the last step's %.2f", plan.Slots[1].TargetSoc, plan.Steps[3].SocEnd)
	}
	if plan.ZeroExchangeSteps != 3 || plan.ZeroExchangeSlots != 1 {
		t.Errorf("counts = %d steps / %d slots, want 3 / 1", plan.ZeroExchangeSteps, plan.ZeroExchangeSlots)
	}
}

// TestZeroExchangeOutranksATinyExport: a flagged step that this executor's
// lower idle threshold classifies as a battery export still self-consumes,
// with feed-in from the policy and the battery-to-grid restriction kept.
func TestZeroExchangeOutranksATinyExport(t *testing.T) {
	opt := zxOptions()
	opt.Policy.IdleThresholdKW = 0.01
	sch := flag(steps(q, 0.5), 0)
	sch.Steps[0].GridExport = 0.04
	sch.Steps[0].HasDeviceBreakdown = true
	sch.Steps[0].NonBatteryNetKW = -0.46

	plan := build(t, sch, opt)
	st := plan.Steps[0]
	if st.Intent != IntentExport {
		t.Fatalf("intent = %s, want export (the premise of this test)", st.Intent)
	}
	if st.Strategy != sc {
		t.Errorf("strategy = %s, want selfconsume", st.Strategy)
	}
	if st.AllowGridFeedIn != opt.Policy.DefaultAllowGridFeedIn {
		t.Errorf("feed-in = %v, want the policy default %v", st.AllowGridFeedIn, opt.Policy.DefaultAllowGridFeedIn)
	}
	if !st.Restrictions.Has(victron.RestrictBatToGrid) {
		t.Errorf("restrictions = %s, want battery-to-grid kept per policy", st.Restrictions)
	}
}

// TestZeroExchangeFeedInFollowsThePolicy: the feed-in of a zero-exchange
// window does not depend on the planned export crossing the idle threshold.
func TestZeroExchangeFeedInFollowsThePolicy(t *testing.T) {
	opt := zxOptions()
	opt.Policy.IdleThresholdKW = 0.01
	sch := flag(steps(q, -1), 0)
	sch.Steps[0].GridExport = 0.04
	plan := build(t, sch, opt)
	if plan.Steps[0].AllowGridFeedIn {
		t.Error("feed-in allowed on a zero-exchange window with default_allow_grid_feed_in false")
	}
}

// TestZeroExchangeProtectedSteps: care holds and holds at the top never
// self-consume, and are TARGETSOC even when idle_strategy would pick
// selfconsume for them.
func TestZeroExchangeProtectedSteps(t *testing.T) {
	for _, idle := range []string{"targetsoc", "selfconsume"} {
		t.Run("care hold/"+idle, func(t *testing.T) {
			opt := zxOptions()
			opt.Policy.IdleStrategy = idle
			sch := flag(steps(q, 0), 0)
			sch.Steps[0].CareTargetKWh = ptr(32)
			plan := build(t, sch, opt)
			assertDeclined(t, plan.Steps[0], DeclinedCareHold)
		})
		t.Run("top hold entered low/"+idle, func(t *testing.T) {
			opt := zxOptions()
			opt.Policy.IdleStrategy = idle
			opt.StartSoc = 99
			sch := flag(steps(q, 0), 0)
			sch.Steps[0].PredictedSoc = ptr(100)
			plan := build(t, sch, opt)
			assertDeclined(t, plan.Steps[0], DeclinedTopHold)
		})
		t.Run("idle at full/"+idle, func(t *testing.T) {
			opt := zxOptions()
			opt.Policy.IdleStrategy = idle
			opt.StartSoc = 100
			plan := build(t, flag(steps(q, 0), 0), opt)
			assertDeclined(t, plan.Steps[0], DeclinedTopHold)
		})
		t.Run("charging to full/"+idle, func(t *testing.T) {
			opt := zxOptions()
			opt.Policy.IdleStrategy = idle
			opt.StartSoc = 97
			plan := build(t, flag(steps(q, -5), 0), opt)
			assertDeclined(t, plan.Steps[0], DeclinedTopHold)
		})
	}
	t.Run("discharge from full self-consumes", func(t *testing.T) {
		opt := zxOptions()
		opt.StartSoc = 100
		plan := build(t, flag(steps(q, 2), 0), opt)
		if plan.Steps[0].Strategy != sc {
			t.Errorf("strategy = %s, want selfconsume", plan.Steps[0].Strategy)
		}
	})
}

func assertDeclined(t *testing.T, st ProjectedStep, reason string) {
	t.Helper()
	if st.Strategy != ts || st.ZeroExchange {
		t.Errorf("strategy = %s (zero exchange %v), want targetsoc", st.Strategy, st.ZeroExchange)
	}
	if st.ZeroExchangeDeclined != reason {
		t.Errorf("declined = %q, want %q", st.ZeroExchangeDeclined, reason)
	}
}

// TestZeroExchangeGate: without a trustworthy ESS floor, or with a
// battery.max_soc below 100, the plan does not use zero exchange and says
// why. Without any flag in the schedule it does not use it either, and there
// is nothing to explain.
func TestZeroExchangeGate(t *testing.T) {
	cases := map[string]struct {
		mutate func(*Options, *mimirheim.Schedule)
		reason string
	}{
		"floor unknown":       {func(o *Options, _ *mimirheim.Schedule) { o.EssMinSoc = nil }, "unknown"},
		"floor below min_soc": {func(o *Options, _ *mimirheim.Schedule) { o.EssMinSoc = ptr(10) }, "below battery.min_soc"},
		"max_soc below 100":   {func(o *Options, _ *mimirheim.Schedule) { o.Battery.MaxSoc = 90 }, "battery.max_soc"},
		// On VE.Bus a selfconsume window holds the ESS grid setpoint, not
		// zero: with -1000 W it exports a kilowatt the optimiser did not plan.
		"setpoint unknown": {func(o *Options, _ *mimirheim.Schedule) { o.SelfConsumeGridSetpointW = nil }, "grid setpoint a selfconsume window holds is unknown"},
		"setpoint exports": {func(o *Options, _ *mimirheim.Schedule) { o.SelfConsumeGridSetpointW = ptr(-1000) }, "-1000 W"},
		"setpoint imports": {func(o *Options, _ *mimirheim.Schedule) { o.SelfConsumeGridSetpointW = ptr(500) }, "500 W"},
		"no flags": {func(_ *Options, s *mimirheim.Schedule) {
			for i := range s.Steps {
				s.Steps[i].ZeroExchange = nil
			}
			s.ZeroExchangeCapable = false
		}, ""},
	}
	for name, tc := range cases {
		for _, idle := range []string{"targetsoc", "selfconsume"} {
			t.Run(name+"/"+idle, func(t *testing.T) {
				opt := zxOptions()
				opt.Policy.IdleStrategy = idle
				sch := flag(steps(q, 1, 1, 0, 0), 0, 1, 3)
				tc.mutate(&opt, &sch)
				plan := build(t, sch, opt)
				if tc.reason == "" && plan.ZeroExchangeDisabledReason != "" {
					t.Errorf("reason = %q, want none", plan.ZeroExchangeDisabledReason)
				}
				if !strings.Contains(plan.ZeroExchangeDisabledReason, tc.reason) {
					t.Errorf("reason = %q, want it to mention %q", plan.ZeroExchangeDisabledReason, tc.reason)
				}
				if plan.ZeroExchangeSteps != 0 {
					t.Errorf("zero exchange steps = %d, want 0", plan.ZeroExchangeSteps)
				}
				for i := 0; i < 2; i++ {
					if plan.Steps[i].Strategy != ts {
						t.Errorf("step %d strategy = %s, want targetsoc", i, plan.Steps[i].Strategy)
					}
				}
				// The unflagged idle step without a prediction still follows
				// idle_strategy, as it did before zero exchange existed.
				want := ts
				if idle == "selfconsume" {
					want = sc
				}
				if plan.Steps[2].Strategy != want {
					t.Errorf("unflagged idle step strategy = %s, want %s", plan.Steps[2].Strategy, want)
				}
				// A flagged idle step without a prediction is TARGETSOC when
				// the gate fails; idle_strategy is not consulted for it. In the
				// no-flags case it is unflagged and follows idle_strategy.
				wantFlagged := ts
				if name == "no flags" {
					wantFlagged = want
				}
				if plan.Steps[3].Strategy != wantFlagged {
					t.Errorf("flagged idle step strategy = %s, want %s", plan.Steps[3].Strategy, wantFlagged)
				}
			})
		}
	}
}

// TestZeroExchangeLeavesIdleStrategyWindowsAlone: an idle_strategy
// selfconsume window and a zero-exchange window next to it stay separate,
// and the idle one is written exactly as without zero exchange.
func TestZeroExchangeLeavesIdleStrategyWindowsAlone(t *testing.T) {
	ignore := baseOptions()
	ignore.Policy.IdleStrategy = "selfconsume"
	on := zxOptions()
	on.Policy.IdleStrategy = "selfconsume"

	sch := flag(steps(q, 0, 0, 2), 2)
	before := build(t, sch, ignore)
	after := build(t, sch, on)
	if len(after.Slots) != 2 {
		t.Fatalf("slots = %d, want 2 (idle selfconsume, zero-exchange selfconsume): %+v", len(after.Slots), after.Slots)
	}
	if !reflect.DeepEqual(after.Slots[0], before.Slots[0]) {
		t.Errorf("idle window changed:\n got  %+v\n want %+v", after.Slots[0], before.Slots[0])
	}
}

// TestZeroExchangeIsNotDrift: a zero-exchange step whose optimiser state of
// charge disagrees with the projection does not raise the capacity warning.
func TestZeroExchangeIsNotDrift(t *testing.T) {
	sch := flag(steps(q, 0), 0)
	sch.Steps[0].PredictedSoc = ptr(60) // 10% from the measured 50%
	plan := build(t, sch, zxOptions())
	for _, w := range plan.Warnings {
		if strings.Contains(w.Message, "disagree") {
			t.Errorf("drift warning on a zero-exchange step: %s", w)
		}
	}

	opt := zxOptions()
	opt.EssMinSoc = nil // gate closed: the step is written as TARGETSOC
	plan = build(t, sch, opt)
	found := false
	for _, w := range plan.Warnings {
		found = found || strings.Contains(w.Message, "disagree")
	}
	if !found {
		t.Error("the same step without zero exchange should still report the drift")
	}
}

// TestZeroExchangeSaturatesAtTheFloor: a planned discharge that the measured
// start pushes below min_soc stops at the ESS floor instead of rejecting the
// schedule, and the next window starts from there.
func TestZeroExchangeSaturatesAtTheFloor(t *testing.T) {
	opt := zxOptions()
	opt.StartSoc = 20.5
	sch := flag(steps(q, 4, 1), 0)
	plan := build(t, sch, opt)

	st := plan.Steps[0]
	if !st.ZeroExchange || !st.Saturated || st.SocEnd != 20 {
		t.Fatalf("step 0 = zero exchange %v, saturated %v, soc end %.2f; want true, true, 20", st.ZeroExchange, st.Saturated, st.SocEnd)
	}
	next := plan.Steps[1]
	if next.SocStart != 20 {
		t.Errorf("next step starts at %.2f, want 20", next.SocStart)
	}
	if want := 20 + SocDeltaPercent(1, q, opt.Battery, opt.CapacityKWh); math.Abs(next.SocEnd-want) > 1e-9 || math.Abs(plan.Slots[1].TargetSoc-want) > 0.005 {
		t.Errorf("next target = %.4f / slot %.2f, want %.4f", next.SocEnd, plan.Slots[1].TargetSoc, want)
	}
}

// TestZeroExchangeNeverInventsCharge: a step that starts below the ESS floor
// is not lifted to it, and a charging one integrates up from where it is.
func TestZeroExchangeNeverInventsCharge(t *testing.T) {
	opt := zxOptions()
	opt.StartSoc = 45
	opt.EssMinSoc = ptr(60)

	plan := build(t, flag(steps(q, 0), 0), opt)
	if st := plan.Steps[0]; !st.ZeroExchange || st.SocEnd != 45 {
		t.Errorf("idle step = zero exchange %v, soc end %.2f; want true, 45", st.ZeroExchange, st.SocEnd)
	}

	plan = build(t, flag(steps(q, -2), 0), opt)
	if st, want := plan.Steps[0], 45+SocDeltaPercent(-2, q, opt.Battery, opt.CapacityKWh); !st.ZeroExchange || math.Abs(st.SocEnd-want) > 1e-9 {
		t.Errorf("charging step = zero exchange %v, soc end %.4f; want true, %.4f", st.ZeroExchange, st.SocEnd, want)
	}
}

// TestZeroExchangeStopsAtFull: a charge that would integrate past 100%
// stops there. The optimiser's own prediction keeps it from being a top hold.
func TestZeroExchangeStopsAtFull(t *testing.T) {
	opt := zxOptions()
	opt.StartSoc = 98
	sch := flag(steps(q, -4), 0)
	sch.Steps[0].PredictedSoc = ptr(95)
	plan := build(t, sch, opt)
	if st := plan.Steps[0]; !st.ZeroExchange || !st.Saturated || st.SocEnd != 100 {
		t.Errorf("step = zero exchange %v, saturated %v, soc end %.2f; want true, true, 100", st.ZeroExchange, st.Saturated, st.SocEnd)
	}
}

// TestZeroExchangeDemotion: a flagged step that starts below min_soc minus
// the tolerance cannot be self-consumed back into range, so it is executed
// as a TARGETSOC window under the normal rules - rejected, or clamped when
// clamp_soc allows it - and never as SELFCONSUME.
func TestZeroExchangeDemotion(t *testing.T) {
	newOpt := func(idle string, clamp bool) Options {
		opt := zxOptions()
		opt.Battery.MinSoc = 40
		opt.EssMinSoc = ptr(40)
		opt.StartSoc = 35
		opt.Policy.ClampSoc = clamp
		opt.Policy.IdleStrategy = idle
		return opt
	}
	for _, idle := range []string{"targetsoc", "selfconsume"} {
		t.Run("reject/"+idle, func(t *testing.T) {
			_, err := Build(flag(steps(q, 0, 0), 0), newOpt(idle, false))
			if err == nil {
				t.Fatal("a step below min_soc must still be rejected without clamp_soc")
			}
		})
		t.Run("clamp/"+idle, func(t *testing.T) {
			plan := build(t, flag(steps(q, 0, 0), 0), newOpt(idle, true))
			st := plan.Steps[0]
			assertDeclined(t, st, DeclinedDemoted)
			if !st.Clamped || st.SocEnd != 40 {
				t.Errorf("step = clamped %v, soc end %.2f; want true, 40", st.Clamped, st.SocEnd)
			}
			if plan.Steps[1].SocStart != 40 {
				t.Errorf("next step starts at %.2f, want 40", plan.Steps[1].SocStart)
			}
			if plan.ZeroExchangeDeclinedSteps != 1 {
				t.Errorf("declined steps = %d, want 1", plan.ZeroExchangeDeclinedSteps)
			}
		})
	}
}

// TestZeroExchangeIgnoresTheReanchor: an idle zero-exchange step does not
// adopt the optimiser's higher state of charge, even within the re-anchor
// limit, because nothing in a SELFCONSUME window charges the battery there.
func TestZeroExchangeIgnoresTheReanchor(t *testing.T) {
	opt := zxOptions()
	opt.StartSoc = 45
	opt.EssMinSoc = ptr(60)
	sch := flag(steps(q, 0, 0), 0)
	sch.Steps[0].PredictedSoc = ptr(46.5)
	plan := build(t, sch, opt)
	if st := plan.Steps[0]; !st.ZeroExchange || st.SocEnd != 45 {
		t.Errorf("idle step = zero exchange %v, soc end %.2f; want true, 45", st.ZeroExchange, st.SocEnd)
	}
	if plan.Steps[1].SocStart != 45 {
		t.Errorf("next step starts at %.2f, want 45", plan.Steps[1].SocStart)
	}
}

// TestZeroExchangeDemotionDespiteAPrediction: a prediction back inside the
// allowed range does not keep a step that starts below it self-consuming.
func TestZeroExchangeDemotionDespiteAPrediction(t *testing.T) {
	opt := zxOptions()
	opt.Battery.MinSoc = 40
	opt.EssMinSoc = ptr(40)
	opt.StartSoc = 37
	sch := flag(steps(q, 0, 0), 0)
	sch.Steps[0].PredictedSoc = ptr(39)

	plan := build(t, sch, opt)
	st := plan.Steps[0]
	assertDeclined(t, st, DeclinedDemoted)
	if st.SocEnd != 39 {
		t.Errorf("demoted step soc end = %.2f, want the re-anchored 39 a targetsoc window drives to", st.SocEnd)
	}
}
