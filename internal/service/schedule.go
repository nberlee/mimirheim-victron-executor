package service

import (
	"errors"
	"time"

	"github.com/nberlee/mimirheim-victron-executor/internal/mimirheim"
	"github.com/nberlee/mimirheim-victron-executor/internal/policy"
)

// buildSchedule turns the cached MQTT payloads into one parsed schedule.
//
// Everything about time is decided here, because everything about safety
// depends on it, and the decision is deliberately narrow: the only timestamps
// this executor trusts are the ones inside the schedule payload itself
// (solve_time_utc and the per-step ts). They are produced by the optimiser and
// travel with the data, so a republish cannot renew them.
//
// Nothing else in the MQTT stream can establish when a payload was produced.
// The current-step topic carries a timestamp generated at publish time, the
// solve-status topic carries a publish time too, and the arrival time of a
// message is just as new after a reconnect: Mimirheim re-publishes its last
// result when the broker comes back, so all three would hand an old schedule
// a fresh age. Correlating them against the schedule does not fix that,
// because none of those payloads identifies which solve it belongs to. A
// payload without its own timestamps is therefore rejected, and the fix is one
// field upstream, which current Mimirheim releases already publish.
func (s *Service) buildSchedule(now time.Time) (mimirheim.Schedule, error) {
	s.mu.Lock()
	scheduleMsg, haveSchedule := s.messages[s.cfg.MQTT.ScheduleTopic]
	statusMsg, haveStatus := s.messages[s.cfg.MQTT.StatusTopic]
	pricesMsg, havePrices := s.messages[s.cfg.MQTT.PricesTopic]
	s.mu.Unlock()

	if !haveSchedule {
		return mimirheim.Schedule{}, policy.Reject(policy.ReasonNoSchedule,
			"nothing has been received yet on %s", s.cfg.MQTT.ScheduleTopic)
	}

	// The status topic is read for one reason: to say out loud that the
	// optimiser itself reported a failed solve.
	if haveStatus {
		if last, err := mimirheim.ParseLastSolve(statusMsg.Payload); err != nil {
			s.log.Debug("ignoring the solve-status topic", "topic", s.cfg.MQTT.StatusTopic, "error", err)
		} else if !last.OK() {
			s.log.Warn("the optimiser reported a failed solve", "detail", last.Detail,
				"generated_at", last.GeneratedAt.Format(time.RFC3339))
		}
	}

	sch, err := mimirheim.Parse(scheduleMsg.Payload, mimirheim.ParseOptions{
		BatteryDevice: s.cfg.Mimirheim.BatteryDevice,
		Sign:          mimirheim.SignConvention(s.cfg.Mimirheim.SignConvention),
		StepSeconds:   s.cfg.Victron.ScheduleStepSeconds,
	})
	if err != nil {
		if errors.Is(err, mimirheim.ErrNoAnchor) {
			detail := "the schedule payload carries no solve_time_utc and no per-step ts, so its age cannot be established; upgrade Mimirheim to a release that publishes them"
			if scheduleMsg.Retained {
				detail += " (this payload came from the broker's retained store, so it could be any age)"
			}
			return sch, policy.Reject(policy.ReasonNoAnchor, "%s", detail)
		}
		return sch, policy.Reject(policy.ReasonUnparsable, "%s", err)
	}

	if havePrices && !sch.HasPrices() {
		points, err := mimirheim.ParsePrices(pricesMsg.Payload)
		if err != nil {
			s.log.Warn("ignoring the price topic", "topic", s.cfg.MQTT.PricesTopic, "error", err)
		} else if n := sch.AttachPrices(points); n > 0 {
			s.log.Debug("attached prices to the schedule", "steps", n, "points", len(points))
		}
	}

	return sch, nil
}
