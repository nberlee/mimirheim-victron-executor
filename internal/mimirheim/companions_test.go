package mimirheim

import (
	"testing"
	"time"
)

func TestParseLastSolve(t *testing.T) {
	ok := `{"status": "ok", "solve_status": "optimal", "dispatch_suppressed": false,
	 "generated_at": "2026-09-07T11:45:00.092230+00:00"}`
	l, err := ParseLastSolve([]byte(ok))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !l.OK() {
		t.Error("status ok must report OK")
	}
	if got, want := l.GeneratedAt, mustTime(t, "2026-09-07T11:45:00Z"); got.Sub(want) > time.Second {
		t.Errorf("generated at = %s, want about %s", got, want)
	}

	// The failure payload has neither solve_status nor dispatch_suppressed.
	bad := `{"status": "error", "detail": "Solve returned infeasible", "generated_at": "2026-09-07T11:45:00+00:00"}`
	l2, err := ParseLastSolve([]byte(bad))
	if err != nil {
		t.Fatalf("parse failure payload: %v", err)
	}
	if l2.OK() {
		t.Error("status error must not report OK")
	}
	if l2.Detail == "" {
		t.Error("the detail should be kept for the logs")
	}

	if _, err := ParseLastSolve([]byte(`{"status":"ok"}`)); err == nil {
		t.Fatal("a payload without generated_at must be rejected")
	}
}
