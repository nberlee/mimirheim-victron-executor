package mimirheim

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// LastSolve is the payload of Mimirheim's "<prefix>/status/last_solve" topic.
//
// It is used for one thing only: to log that the optimiser itself reported a
// failed solve. It deliberately does not feed the schedule. Its generated_at
// is the publish time, which a republish after a broker reconnect renews for
// an old result, and nothing in it identifies which solve it belongs to.
type LastSolve struct {
	Status             string
	SolveStatus        string
	Detail             string
	DispatchSuppressed bool
	GeneratedAt        time.Time
}

// OK reports whether the last solve attempt succeeded.
func (l LastSolve) OK() bool { return l.Status == "ok" }

// ParseLastSolve parses the solve-status payload.
func ParseLastSolve(payload []byte) (LastSolve, error) {
	var raw struct {
		Status             string `json:"status"`
		SolveStatus        string `json:"solve_status"`
		Detail             string `json:"detail"`
		DispatchSuppressed bool   `json:"dispatch_suppressed"`
		GeneratedAt        string `json:"generated_at"`
	}
	if err := json.Unmarshal(payload, &raw); err != nil {
		return LastSolve{}, fmt.Errorf("decode last solve json: %w", err)
	}
	l := LastSolve{
		Status:             raw.Status,
		SolveStatus:        raw.SolveStatus,
		Detail:             raw.Detail,
		DispatchSuppressed: raw.DispatchSuppressed,
	}
	if raw.GeneratedAt == "" {
		return l, errors.New("last solve payload has no generated_at")
	}
	t, err := parseTime(raw.GeneratedAt)
	if err != nil {
		return l, fmt.Errorf("generated_at: %w", err)
	}
	l.GeneratedAt = t
	return l, nil
}
