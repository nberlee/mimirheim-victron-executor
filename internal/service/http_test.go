package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/nberlee/mimirheim-victron-executor/internal/mqttclient"
)

func TestHTTPEndpoints(t *testing.T) {
	now := fixtureSolve.Add(5 * time.Minute)
	vc := &fakeVictron{live: true, soc: 50, socOK: true}
	svc, store := testService(t, now, vc)

	// Before anything happened.
	rec := httptest.NewRecorder()
	svc.handleReadyz(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("/readyz = %d, want 503 before the first schedule", rec.Code)
	}
	rec = httptest.NewRecorder()
	svc.handleLastPlan(rec, httptest.NewRequest(http.MethodGet, "/last-plan", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("/last-plan = %d, want 404 before the first plan", rec.Code)
	}

	svc.onMessage(mqttclient.Message{Topic: svc.cfg.MQTT.ScheduleTopic, Payload: loadSchedulePayload(t), Received: now})
	svc.evaluate(context.Background())

	for _, tc := range []struct {
		path    string
		handler http.HandlerFunc
	}{
		{"/healthz", svc.handleHealthz},
		{"/readyz", svc.handleReadyz},
		{"/state", svc.handleState},
		{"/last-plan", svc.handleLastPlan},
	} {
		rec := httptest.NewRecorder()
		tc.handler(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("%s = %d, want 200: %s", tc.path, rec.Code, rec.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Errorf("%s did not return an object: %v", tc.path, err)
		}
	}

	// A GET on a POST endpoint is refused.
	rec = httptest.NewRecorder()
	svc.handleOverride(true)(rec, httptest.NewRequest(http.MethodGet, "/override/disable", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET /override/disable = %d, want 405", rec.Code)
	}

	// The override round trip.
	rec = httptest.NewRecorder()
	svc.handleOverride(true)(rec, httptest.NewRequest(http.MethodPost, "/override/disable", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /override/disable = %d", rec.Code)
	}
	if !store.Get().OverrideDisabled {
		t.Error("the override was not persisted")
	}
	rec = httptest.NewRecorder()
	svc.handleOverride(false)(rec, httptest.NewRequest(http.MethodPost, "/override/enable", nil))
	if store.Get().OverrideDisabled {
		t.Error("the override was not cleared")
	}

	// Forcing a full charge.
	rec = httptest.NewRecorder()
	svc.handleFullChargeForce(rec, httptest.NewRequest(http.MethodPost, "/full-charge/force", nil))
	if rec.Code != http.StatusOK || !store.Get().FullChargeForced {
		t.Errorf("POST /full-charge/force = %d, forced = %t", rec.Code, store.Get().FullChargeForced)
	}

	// Marking one as done clears the request again.
	rec = httptest.NewRecorder()
	svc.handleFullChargeMarkSuccess(rec, httptest.NewRequest(http.MethodPost, "/full-charge/mark-success", nil))
	st := store.Get()
	if rec.Code != http.StatusOK || st.LastFullChargeSuccess == nil || st.FullChargeForced {
		t.Errorf("POST /full-charge/mark-success = %d, state = %+v", rec.Code, st)
	}
}

func TestServeHTTPBindsAndStops(t *testing.T) {
	now := fixtureSolve
	svc, _ := testService(t, now, &fakeVictron{live: false})
	svc.cfg.HTTP.Listen = "127.0.0.1:0"

	stop, err := svc.serveHTTP(context.Background())
	if err != nil {
		t.Fatalf("serve: %v", err)
	}
	stop()
}
