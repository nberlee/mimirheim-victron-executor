package service

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/nberlee/mimirheim-victron-executor/internal/mqttclient"
	"github.com/nberlee/mimirheim-victron-executor/internal/scheduler"
	"github.com/nberlee/mimirheim-victron-executor/internal/victron"
)

// flaggedPayload is the service fixture with the battery's zero-exchange
// capability on: the given steps carry true, all others false.
func flaggedPayload(t *testing.T, on ...int) []byte {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(loadSchedulePayload(t), &doc); err != nil {
		t.Fatal(err)
	}
	flagged := map[int]bool{}
	for _, i := range on {
		flagged[i] = true
	}
	for i, raw := range doc["schedule"].([]any) {
		dev := raw.(map[string]any)["devices"].(map[string]any)["home_battery"].(map[string]any)
		dev["zero_exchange_active"] = flagged[i]
	}
	out, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func zeroExchangeService(t *testing.T, vc *fakeVictron) (*Service, *bytes.Buffer) {
	t.Helper()
	now := fixtureSolve.Add(5 * time.Minute)
	svc, _ := testService(t, now, vc)
	var logs bytes.Buffer
	svc.log = slog.New(slog.NewTextHandler(&logs, nil))
	svc.onMessage(mqttclient.Message{
		Topic:    svc.cfg.MQTT.ScheduleTopic,
		Payload:  flaggedPayload(t, 1, 2, 3),
		Retained: true,
		Received: now,
	})
	return svc, &logs
}

// TestZeroExchangeUsesTheEssFloor: the floor read from the GX reaches the
// conversion, and with it the flagged steps are written as SELFCONSUME.
func TestZeroExchangeUsesTheEssFloor(t *testing.T) {
	vc := &fakeVictron{live: true, soc: 50, socOK: true, activeLimit: 20, activeOK: true}
	svc, _ := zeroExchangeService(t, vc)
	svc.evaluate(context.Background())

	if svc.lastPlan == nil {
		t.Fatal("no plan")
	}
	if svc.lastPlan.ZeroExchangeDisabledReason != "" {
		t.Fatalf("zero exchange disabled: %s", svc.lastPlan.ZeroExchangeDisabledReason)
	}
	if svc.lastPlan.ZeroExchangeSteps == 0 {
		t.Fatal("no zero-exchange steps in the plan")
	}
	found := false
	for _, s := range vc.applies[0].Slots {
		found = found || s.Strategy == victron.StrategySelfConsume
	}
	if !found {
		t.Error("no selfconsume slot was written")
	}
}

// TestZeroExchangeWithoutFloorIsLoggedOncePerSolve: with the floor unknown
// the plan does not use zero exchange, and the reason is logged once, not on
// every re-evaluation of the same solve.
func TestZeroExchangeWithoutFloorIsLoggedOncePerSolve(t *testing.T) {
	vc := &fakeVictron{live: true, soc: 50, socOK: true}
	svc, logs := zeroExchangeService(t, vc)
	for i := 0; i < 3; i++ {
		svc.evaluate(context.Background())
	}
	if svc.lastPlan == nil || svc.lastPlan.ZeroExchangeSteps != 0 {
		t.Fatalf("plan = %+v, want no zero-exchange steps", svc.lastPlan)
	}
	if n := strings.Count(logs.String(), "this plan does not use them"); n != 1 {
		t.Errorf("disabled reason logged %d times, want once:\n%s", n, logs.String())
	}
	for _, s := range vc.applies[len(vc.applies)-1].Slots {
		if s.Strategy == victron.StrategySelfConsume {
			t.Errorf("selfconsume slot written without a known ESS floor: %+v", s)
		}
	}
}

// TestSocLimitWarningSkipsSelfConsume: a SELFCONSUME window's target is not
// followed, so it is not reported as aiming below the ESS floor.
func TestSocLimitWarningSkipsSelfConsume(t *testing.T) {
	vc := &fakeVictron{live: true}
	svc, _ := testService(t, fixtureSolve, vc)
	var logs bytes.Buffer
	svc.log = slog.New(slog.NewTextHandler(&logs, nil))
	floor := 40.0

	svc.warnBelowActiveSocLimit(scheduler.Plan{Slots: []victron.Slot{
		{TargetSoc: 10, Strategy: victron.StrategySelfConsume},
	}}, &floor)
	if strings.Contains(logs.String(), "below the active ESS minimum") {
		t.Errorf("warned about a selfconsume window:\n%s", logs.String())
	}

	svc.warnBelowActiveSocLimit(scheduler.Plan{Slots: []victron.Slot{
		{TargetSoc: 10, Strategy: victron.StrategyTargetSoc},
	}}, &floor)
	if !strings.Contains(logs.String(), "below the active ESS minimum") {
		t.Error("no warning for a targetsoc window below the floor")
	}
}

// TestSocLimitWarningIgnoresRoundingNoise: a target that is the floor up to
// floating-point noise is not reported.
func TestSocLimitWarningIgnoresRoundingNoise(t *testing.T) {
	vc := &fakeVictron{live: true}
	svc, _ := testService(t, fixtureSolve, vc)
	var logs bytes.Buffer
	svc.log = slog.New(slog.NewTextHandler(&logs, nil))
	floor := 40.0

	svc.warnBelowActiveSocLimit(scheduler.Plan{Slots: []victron.Slot{
		{TargetSoc: 39.999999999999986, Strategy: victron.StrategyTargetSoc},
	}}, &floor)
	if strings.Contains(logs.String(), "below the active ESS minimum") {
		t.Errorf("warned about rounding noise:\n%s", logs.String())
	}
	svc.warnBelowActiveSocLimit(scheduler.Plan{Slots: []victron.Slot{
		{TargetSoc: 39.9, Strategy: victron.StrategyTargetSoc},
	}}, &floor)
	if !strings.Contains(logs.String(), "below the active ESS minimum") {
		t.Error("no warning for a target 0.1% below the floor")
	}
}
