package service

import "time"

// Status is the snapshot the HTTP endpoint reports. Every field is filled in
// by the evaluation loop; nothing here drives behaviour.
type Status struct {
	Version string `json:"version"`
	DryRun  bool   `json:"dry_run"`
	Healthy bool   `json:"healthy"`
	Ready   bool   `json:"ready"`

	MQTTConnected bool                 `json:"mqtt_connected"`
	MQTTError     string               `json:"mqtt_error,omitempty"`
	LastMessages  map[string]time.Time `json:"last_messages,omitempty"`

	LastEvaluation   time.Time `json:"last_evaluation_utc,omitempty"`
	LastApply        time.Time `json:"last_apply_utc,omitempty"`
	LastError        string    `json:"last_error,omitempty"`
	LastRejectReason string    `json:"last_reject_reason,omitempty"`
	Fallback         string    `json:"fallback,omitempty"`
	OverrideDisabled bool      `json:"override_disabled"`

	SolveTime          time.Time `json:"solve_time_utc,omitempty"`
	SolveStatus        string    `json:"solve_status,omitempty"`
	ScheduleAgeSeconds int       `json:"schedule_age_seconds,omitempty"`

	SlotsWritten int  `json:"slots_written"`
	SlotsCleared int  `json:"slots_cleared"`
	ModeBefore   int  `json:"dynamic_ess_mode_before"`
	ModeAfter    int  `json:"dynamic_ess_mode_after"`
	ModeWritten  bool `json:"dynamic_ess_mode_written"`
	Verified     bool `json:"readback_verified"`

	StartSoc       float64   `json:"start_soc,omitempty"`
	FinalTargetSoc float64   `json:"final_target_soc,omitempty"`
	FirstSlotStart time.Time `json:"first_slot_start,omitempty"`
	LastSlotEnd    time.Time `json:"last_slot_end,omitempty"`

	FullChargeInjected bool   `json:"full_charge_injected"`
	FullChargeReason   string `json:"full_charge_reason,omitempty"`
}

// Snapshot returns the current status, including the live MQTT state.
func (s *Service) Snapshot() Status {
	s.mu.Lock()
	out := s.status
	if out.LastMessages != nil {
		copied := make(map[string]time.Time, len(out.LastMessages))
		for k, v := range out.LastMessages {
			copied[k] = v
		}
		out.LastMessages = copied
	}
	s.mu.Unlock()

	if s.mqtt != nil {
		connected, _, _, lastErr := s.mqtt.Status()
		out.MQTTConnected = connected
		out.MQTTError = lastErr
	}
	return out
}
