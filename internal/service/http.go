package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/nberlee/mimirheim-victron-executor/internal/state"
)

// serveHTTP starts the status endpoint and returns a function that stops it.
//
// The endpoint can disable the executor, so it stays on the loopback
// interface unless the operator explicitly allowed otherwise (checked in the
// configuration validation).
func (s *Service) serveHTTP(ctx context.Context) (func(), error) {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealthz)
	mux.HandleFunc("/readyz", s.handleReadyz)
	mux.HandleFunc("/state", s.handleState)
	mux.HandleFunc("/last-plan", s.handleLastPlan)
	mux.HandleFunc("/override/disable", s.handleOverride(true))
	mux.HandleFunc("/override/enable", s.handleOverride(false))
	mux.HandleFunc("/full-charge/force", s.handleFullChargeForce)
	mux.HandleFunc("/full-charge/mark-success", s.handleFullChargeMarkSuccess)

	ln, err := net.Listen("tcp", s.cfg.HTTP.Listen)
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", s.cfg.HTTP.Listen, err)
	}
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      10 * time.Second,
	}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.log.Error("http server stopped", "error", err)
		}
	}()
	s.log.Info("http status endpoint listening", "address", ln.Addr().String())

	return func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}, nil
}

func writeJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(body)
}

func requireMethod(w http.ResponseWriter, r *http.Request, method string) bool {
	if r.Method != method {
		w.Header().Set("Allow", method)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return false
	}
	return true
}

func (s *Service) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	st := s.Snapshot()
	code := http.StatusOK
	if !st.Healthy {
		code = http.StatusServiceUnavailable
	}
	writeJSON(w, code, map[string]any{
		"healthy":            st.Healthy,
		"last_error":         st.LastError,
		"last_reject_reason": st.LastRejectReason,
		"fallback":           st.Fallback,
	})
}

func (s *Service) handleReadyz(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	st := s.Snapshot()
	code := http.StatusOK
	if !st.Ready {
		code = http.StatusServiceUnavailable
	}
	writeJSON(w, code, map[string]any{
		"ready":                st.Ready,
		"solve_time_utc":       st.SolveTime,
		"schedule_age_seconds": st.ScheduleAgeSeconds,
		"dynamic_ess_mode":     st.ModeAfter,
		"dry_run":              st.DryRun,
	})
}

func (s *Service) handleState(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": s.Snapshot(),
		"state":  s.store.Get(),
		"config": map[string]any{
			"dry_run":              s.cfg.Victron.DryRun,
			"set_mode_when_valid":  s.cfg.Victron.SetModeWhenValid,
			"fallback_on_invalid":  s.cfg.Policy.FallbackOnInvalid,
			"stale_after":          s.cfg.Policy.StaleAfter.String(),
			"battery_capacity_kwh": s.cfg.Victron.BatteryCapacityKWh,
			"max_slots":            s.cfg.Victron.MaxSlots,
			"allow_grid_charge":    s.cfg.Policy.AllowGridCharge,
			"allow_battery_export": s.cfg.Policy.AllowBatteryExport,
			"full_charge_enabled":  s.cfg.Policy.FullCharge.Enabled,
			"schedule_topic":       s.cfg.MQTT.ScheduleTopic,
		},
	})
}

func (s *Service) handleLastPlan(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	s.mu.Lock()
	plan := s.lastPlan
	s.mu.Unlock()
	if plan == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no plan has been built yet"})
		return
	}
	writeJSON(w, http.StatusOK, plan)
}

// handleOverride sets or clears the manual override. While it is set the
// executor writes nothing at all, which is what an operator needs while
// working on the system.
func (s *Service) handleOverride(disable bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !requireMethod(w, r, http.MethodPost) {
			return
		}
		next, err := s.store.Update(func(x *state.State) { x.OverrideDisabled = disable })
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		if disable {
			// Wait for an evaluation that is already writing, so that a 200
			// really means "nothing of ours is still in flight". Victron
			// settings take effect the moment they are accepted; there is no
			// way to take a write back.
			s.applyMu.Lock()
			s.applyMu.Unlock() //nolint:staticcheck // the point is to wait for the in-flight cycle
		}
		s.log.Warn("manual override changed", "override_disabled", disable)
		s.setStatus(func(x *Status) { x.OverrideDisabled = disable })
		s.Trigger()
		writeJSON(w, http.StatusOK, map[string]any{"override_disabled": next.OverrideDisabled})
	}
}

func (s *Service) handleFullChargeForce(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	// Wait for an evaluation that is already running, so the request cannot
	// be lost against a state snapshot that was taken before it arrived.
	s.applyMu.Lock()
	next, err := s.store.Update(func(x *state.State) { x.FullChargeForced = true })
	s.applyMu.Unlock()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.log.Warn("full charge forced over HTTP")
	s.Trigger()
	writeJSON(w, http.StatusOK, map[string]any{"full_charge_forced": next.FullChargeForced})
}

// handleFullChargeMarkSuccess records a full charge that happened outside the
// executor, for example one done by hand or by VRM.
func (s *Service) handleFullChargeMarkSuccess(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	now := s.now()
	s.applyMu.Lock()
	next, err := s.store.Update(func(x *state.State) {
		t := now
		x.LastFullChargeSuccess = &t
		x.FullChargeInProgressSince = nil
		x.FullChargeSocReached = nil
		x.FullChargeLastAbandoned = nil
		x.FullChargeForced = false
	})
	s.applyMu.Unlock()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.log.Warn("full charge marked as successful over HTTP", "at", now.Format(time.RFC3339))
	s.Trigger()
	writeJSON(w, http.StatusOK, map[string]any{"last_full_charge_success_utc": next.LastFullChargeSuccess})
}
