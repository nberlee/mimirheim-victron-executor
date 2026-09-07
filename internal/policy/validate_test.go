package policy

import (
	"testing"
	"time"

	"github.com/nberlee/mimirheim-victron-executor/internal/config"
	"github.com/nberlee/mimirheim-victron-executor/internal/mimirheim"
)

var now = time.Date(2026, 9, 7, 12, 0, 0, 0, time.UTC)

func testConfig() config.Config {
	cfg := config.Default()
	cfg.MQTT.Broker = "tcp://broker.example:1883"
	cfg.Victron.BatteryCapacityKWh = 32
	cfg.Battery.MaxChargeKW = 10
	cfg.Battery.MaxDischargeKW = 10
	return cfg
}

// goodSchedule is a fresh, three-hour, feasible schedule.
func goodSchedule() mimirheim.Schedule {
	sch := mimirheim.Schedule{
		SolveTime:   now.Add(-5 * time.Minute),
		SolveStatus: "optimal",
		StepSeconds: 900,
	}
	for i := 0; i < 12; i++ {
		sch.Steps = append(sch.Steps, mimirheim.Step{
			Start:     now.Add(time.Duration(i) * 15 * time.Minute),
			Duration:  15 * time.Minute,
			BatteryKW: -2,
		})
	}
	return sch
}

func TestValidateAcceptsFreshSchedule(t *testing.T) {
	if err := Validate(goodSchedule(), testConfig(), now); err != nil {
		t.Fatalf("a fresh optimal schedule must be accepted: %v", err)
	}
}

func TestValidateRejects(t *testing.T) {
	cases := []struct {
		name       string
		mutate     func(*mimirheim.Schedule, *config.Config)
		wantReason string
	}{
		{
			name:       "solve status not accepted",
			mutate:     func(s *mimirheim.Schedule, _ *config.Config) { s.SolveStatus = "infeasible" },
			wantReason: ReasonSolveStatus,
		},
		{
			name:       "solve status empty",
			mutate:     func(s *mimirheim.Schedule, _ *config.Config) { s.SolveStatus = "" },
			wantReason: ReasonSolveStatus,
		},
		{
			name:       "no solve time",
			mutate:     func(s *mimirheim.Schedule, _ *config.Config) { s.SolveTime = time.Time{} },
			wantReason: ReasonNoSolveTime,
		},
		{
			name:       "solve time too old",
			mutate:     func(s *mimirheim.Schedule, c *config.Config) { s.SolveTime = now.Add(-2 * c.Policy.StaleAfter.D()) },
			wantReason: ReasonStale,
		},
		{
			name:       "solve time in the future",
			mutate:     func(s *mimirheim.Schedule, _ *config.Config) { s.SolveTime = now.Add(2 * time.Hour) },
			wantReason: ReasonFuture,
		},
		{
			name: "first step far in the future",
			mutate: func(s *mimirheim.Schedule, _ *config.Config) {
				for i := range s.Steps {
					s.Steps[i].Start = s.Steps[i].Start.Add(2 * time.Hour)
				}
			},
			wantReason: ReasonFuture,
		},
		{
			name: "steps not monotonic",
			mutate: func(s *mimirheim.Schedule, _ *config.Config) {
				s.Steps[4].Start = s.Steps[2].Start
			},
			wantReason: ReasonNotMonotonic,
		},
		{
			name:       "zero duration",
			mutate:     func(s *mimirheim.Schedule, _ *config.Config) { s.Steps[3].Duration = 0 },
			wantReason: ReasonBadDuration,
		},
		{
			name:       "negative duration",
			mutate:     func(s *mimirheim.Schedule, _ *config.Config) { s.Steps[3].Duration = -time.Minute },
			wantReason: ReasonBadDuration,
		},
		{
			name: "horizon too short",
			mutate: func(s *mimirheim.Schedule, _ *config.Config) {
				s.Steps = s.Steps[:2]
			},
			wantReason: ReasonShortHorizon,
		},
		{
			name: "entirely in the past",
			mutate: func(s *mimirheim.Schedule, _ *config.Config) {
				for i := range s.Steps {
					s.Steps[i].Start = s.Steps[i].Start.Add(-10 * time.Hour)
				}
			},
			wantReason: ReasonNoFutureSteps,
		},
		{
			name:       "charge power above the limit",
			mutate:     func(s *mimirheim.Schedule, _ *config.Config) { s.Steps[5].BatteryKW = -50 },
			wantReason: ReasonPowerLimit,
		},
		{
			name:       "discharge power above the limit",
			mutate:     func(s *mimirheim.Schedule, _ *config.Config) { s.Steps[5].BatteryKW = 50 },
			wantReason: ReasonPowerLimit,
		},
		{
			name: "grid charging while it is forbidden",
			mutate: func(s *mimirheim.Schedule, c *config.Config) {
				c.Policy.AllowGridCharge = false
				s.Steps[5].GridImport = 3
			},
			wantReason: ReasonGridChargeDenied,
		},
		{
			name: "battery export while it is forbidden",
			mutate: func(s *mimirheim.Schedule, _ *config.Config) {
				s.Steps[5].BatteryKW = 3
				s.Steps[5].GridExport = 3
			},
			wantReason: ReasonExportDenied,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sch := goodSchedule()
			cfg := testConfig()
			tc.mutate(&sch, &cfg)
			err := Validate(sch, cfg, now)
			if err == nil {
				t.Fatal("want a rejection")
			}
			if got := findReason(err); got != tc.wantReason {
				t.Errorf("reason = %q, want %q (error: %v)", got, tc.wantReason, err)
			}
		})
	}
}

func TestValidateAllowsPastStepsToBreakTheRules(t *testing.T) {
	// A step that is already over cannot be executed any more, so it must not
	// make the whole schedule unusable.
	sch := goodSchedule()
	sch.Steps = append([]mimirheim.Step{{
		Start:     now.Add(-time.Hour),
		Duration:  15 * time.Minute,
		BatteryKW: -100,
	}}, sch.Steps...)
	if err := Validate(sch, testConfig(), now); err != nil {
		t.Fatalf("a violation in a step that is already over must be ignored: %v", err)
	}
}

func TestValidateAcceptsDispatchSuppressed(t *testing.T) {
	sch := goodSchedule()
	sch.DispatchSuppressed = true
	for i := range sch.Steps {
		sch.Steps[i].BatteryKW = 0
	}
	if err := Validate(sch, testConfig(), now); err != nil {
		t.Fatalf("a suppressed dispatch is a valid idle schedule: %v", err)
	}
}

func TestValidateGridChargeIgnoresHouseholdImport(t *testing.T) {
	cfg := testConfig()
	cfg.Policy.AllowGridCharge = false
	sch := goodSchedule()
	// The battery charges from PV while the house imports; nothing from the
	// grid reaches the battery.
	for i := range sch.Steps {
		sch.Steps[i].BatteryKW = -2
		sch.Steps[i].GridImport = 1
		sch.Steps[i].NonBatteryNetKW = -1
		sch.Steps[i].HasDeviceBreakdown = true
	}
	if err := Validate(sch, cfg, now); err != nil {
		t.Fatalf("charging from PV while the house imports is not grid charging: %v", err)
	}
}

// findReason returns the first stable rejection reason inside a joined error.
func findReason(err error) string {
	type unwrapper interface{ Unwrap() []error }
	if u, ok := err.(unwrapper); ok {
		for _, e := range u.Unwrap() {
			if r := ReasonOf(e); r != "" && r != "invalid" {
				return r
			}
		}
	}
	return ReasonOf(err)
}
