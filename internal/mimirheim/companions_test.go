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

func TestAttachPrices(t *testing.T) {
	prices := `[{"ts":"2026-09-07T10:00:00+00:00","import_eur_per_kwh":0.20,"export_eur_per_kwh":0.10},
	            {"ts":"2026-09-07T11:00:00+00:00","import_eur_per_kwh":0.30,"export_eur_per_kwh":0.15}]`
	points, err := ParsePrices([]byte(prices))
	if err != nil {
		t.Fatalf("parse prices: %v", err)
	}
	sch := Schedule{Steps: []Step{
		{Start: mustTime(t, "2026-09-07T09:45:00Z"), Duration: 15 * time.Minute}, // before the series
		{Start: mustTime(t, "2026-09-07T10:30:00Z"), Duration: 15 * time.Minute},
		{Start: mustTime(t, "2026-09-07T11:15:00Z"), Duration: 15 * time.Minute},
	}}
	if n := sch.AttachPrices(points); n != 2 {
		t.Fatalf("attached %d prices, want 2", n)
	}
	if sch.Steps[0].PriceImport != nil {
		t.Error("a step before the first price point must stay without a price")
	}
	if *sch.Steps[1].PriceImport != 0.20 {
		t.Errorf("step 1 price = %v, want 0.20", *sch.Steps[1].PriceImport)
	}
	if *sch.Steps[2].PriceImport != 0.30 {
		t.Errorf("step 2 price = %v, want 0.30", *sch.Steps[2].PriceImport)
	}
	if sch.HasPrices() {
		t.Error("HasPrices must stay false while one step has none")
	}
	if _, err := ParsePrices([]byte(`[]`)); err == nil {
		t.Fatal("an empty price array must be rejected")
	}
}
