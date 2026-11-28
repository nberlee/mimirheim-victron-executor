package service

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/nberlee/mimirheim-victron-executor/internal/mqttclient"
	"github.com/nberlee/mimirheim-victron-executor/internal/scheduler"
	"github.com/nberlee/mimirheim-victron-executor/internal/state"
	"github.com/nberlee/mimirheim-victron-executor/internal/victron"
)

// loggingService is a live service whose log is captured at Debug, with the
// fixture schedule already received.
func loggingService(t *testing.T, vc *fakeVictron) (*Service, *bytes.Buffer) {
	t.Helper()
	now := fixtureSolve.Add(5 * time.Minute)
	svc, _ := testService(t, now, vc)
	var logs bytes.Buffer
	svc.log = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	return svc, &logs
}

func countApplied(logs string, level string) int {
	n := 0
	for _, line := range strings.Split(logs, "\n") {
		if strings.Contains(line, `msg="schedule applied"`) && strings.Contains(line, "level="+level) {
			n++
		}
	}
	return n
}

// TestIdleReapplyIsLoggedAtDebug: re-applying a plan that changes nothing on
// the GX happens every reevaluate_interval, and a line per cycle at Info
// filled the GX's log in about an hour.
func TestIdleReapplyIsLoggedAtDebug(t *testing.T) {
	vc := &fakeVictron{live: true, soc: 50, socOK: true, unchangedAfterFirst: true}
	svc, logs := loggingService(t, vc)
	for i := 0; i < 4; i++ {
		svc.evaluate(context.Background())
	}
	if len(vc.applies) != 4 {
		t.Fatalf("apply called %d times, want 4", len(vc.applies))
	}
	if n := countApplied(logs.String(), "INFO"); n != 1 {
		t.Errorf("schedule applied logged %d times at Info, want once:\n%s", n, logs)
	}
	if n := countApplied(logs.String(), "DEBUG"); n != 3 {
		t.Errorf("schedule applied logged %d times at Debug, want 3:\n%s", n, logs)
	}
}

// TestApplyThatWritesIsLoggedAtInfo: every apply that changed the GX is
// audit-worthy, even for the same solve.
func TestApplyThatWritesIsLoggedAtInfo(t *testing.T) {
	vc := &fakeVictron{live: true, soc: 50, socOK: true}
	svc, logs := loggingService(t, vc)
	for i := 0; i < 3; i++ {
		svc.evaluate(context.Background())
	}
	if n := countApplied(logs.String(), "INFO"); n != 3 {
		t.Errorf("schedule applied logged %d times at Info, want 3:\n%s", n, logs)
	}
}

// TestFirstApplyAfterFailureIsLoggedAtInfo: a cycle that did not end in an
// apply resets the marker, so the recovery is visible in the log.
func TestFirstApplyAfterFailureIsLoggedAtInfo(t *testing.T) {
	vc := &fakeVictron{live: true, soc: 50, socOK: true, unchangedAfterFirst: true}
	svc, logs := loggingService(t, vc)
	svc.evaluate(context.Background())
	vc.applyErr = victron.ErrUnavailable
	svc.evaluate(context.Background())
	vc.applyErr = nil
	svc.evaluate(context.Background())
	if n := countApplied(logs.String(), "INFO"); n != 2 {
		t.Errorf("schedule applied logged %d times at Info, want 2 (first apply and the recovery):\n%s", n, logs)
	}
}

// TestPlanWarningsAreLoggedOncePerSolveAndKey: the message of a catch-up
// warning changes every cycle, its key does not.
func TestPlanWarningsAreLoggedOncePerSolveAndKey(t *testing.T) {
	vc := &fakeVictron{live: true, soc: 50, socOK: true}
	svc, logs := loggingService(t, vc)
	solve := fixtureSolve
	for _, kw := range []string{"9.1", "10.0", "11.1"} {
		svc.logPlanWarnings(solve, []scheduler.Warning{
			{Key: "catch_up|a", Message: "needs " + kw + " kW"},
			{Key: "drift", Message: "disagree"},
		})
	}
	if n := strings.Count(logs.String(), `msg="plan warning"`); n != 2 {
		t.Errorf("logged %d plan warnings for one solve, want 2:\n%s", n, logs)
	}
	svc.logPlanWarnings(solve.Add(15*time.Minute), []scheduler.Warning{{Key: "drift", Message: "disagree"}})
	if n := strings.Count(logs.String(), `msg="plan warning"`); n != 3 {
		t.Errorf("a new solve did not report its warning again: %d lines:\n%s", n, logs)
	}
}

// TestManualOverrideIsLoggedOnce: the override is re-checked every cycle but
// reported once, and again after it was cleared and set anew.
func TestManualOverrideIsLoggedOnce(t *testing.T) {
	vc := &fakeVictron{live: true, soc: 50, socOK: true, mode: victron.ModeLocal}
	svc, logs := loggingService(t, vc)
	setOverride := func(on bool) {
		if _, err := svc.store.Update(func(s *state.State) { s.OverrideDisabled = on }); err != nil {
			t.Fatal(err)
		}
	}
	setOverride(true)
	for i := 0; i < 3; i++ {
		svc.evaluate(context.Background())
	}
	setOverride(false)
	svc.evaluate(context.Background())
	setOverride(true)
	svc.evaluate(context.Background())
	if n := strings.Count(logs.String(), "evaluation skipped: manual override is active"); n != 2 {
		t.Errorf("override logged %d times, want 2:\n%s", n, logs)
	}
}

// TestSettingsOnlyWriteIsLoggedAtInfo: a cycle that rewrites only a system
// setting (capacity, efficiency, a power limit) changed the GX, so it is
// audited even though no slot and not the mode changed.
func TestSettingsOnlyWriteIsLoggedAtInfo(t *testing.T) {
	vc := &fakeVictron{live: true, soc: 50, socOK: true, unchangedAfterFirst: true, writes: 1}
	svc, logs := loggingService(t, vc)
	for i := 0; i < 3; i++ {
		svc.evaluate(context.Background())
	}
	if n := countApplied(logs.String(), "INFO"); n != 3 {
		t.Errorf("schedule applied logged %d times at Info, want 3:\n%s", n, logs)
	}
}
