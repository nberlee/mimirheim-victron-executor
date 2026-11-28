package mimirheim

import (
	"os"
	"testing"
)

// TestParseZeroExchangeFlag pins how the battery's zero_exchange_active field
// is read: true and false are kept, null and a missing field both become nil,
// and the flag of another device (the PV enforcer) never leaks into the
// battery's.
func TestParseZeroExchangeFlag(t *testing.T) {
	payload, err := os.ReadFile("testdata/solve_result_zero_exchange.json")
	if err != nil {
		t.Fatal(err)
	}
	sch, err := Parse(payload, ParseOptions{})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !sch.ZeroExchangeCapable {
		t.Error("ZeroExchangeCapable = false for a schedule with battery flags")
	}
	tr, fa := true, false
	want := []*bool{&tr, &tr, &fa, nil, nil, &tr, &fa}
	for i, w := range want {
		got := sch.Steps[i].ZeroExchange
		switch {
		case w == nil && got != nil:
			t.Errorf("step %d: ZeroExchange = %v, want nil", i, *got)
		case w != nil && got == nil:
			t.Errorf("step %d: ZeroExchange = nil, want %v", i, *w)
		case w != nil && *got != *w:
			t.Errorf("step %d: ZeroExchange = %v, want %v", i, *got, *w)
		}
		if gotE, wantE := sch.Steps[i].ZeroExchangeEnforced(), w != nil && *w; gotE != wantE {
			t.Errorf("step %d: ZeroExchangeEnforced = %v, want %v", i, gotE, wantE)
		}
	}
}

// TestParseZeroExchangeNullEverywhere is the capability-off case: Mimirheim
// publishes null for a battery without the capability, and the schedule then
// reports that it has no flags at all.
func TestParseZeroExchangeNullEverywhere(t *testing.T) {
	payload, err := os.ReadFile("testdata/solve_result_battery.json")
	if err != nil {
		t.Fatal(err)
	}
	sch, err := Parse(payload, ParseOptions{})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if sch.ZeroExchangeCapable {
		t.Error("ZeroExchangeCapable = true for a battery that publishes null")
	}
	for i, st := range sch.Steps {
		if st.ZeroExchange != nil {
			t.Errorf("step %d: ZeroExchange = %v, want nil", i, *st.ZeroExchange)
		}
	}
}

// TestParseZeroExchangeGenericFormat: the generic format has no device map
// and therefore never carries the flag.
func TestParseZeroExchangeGenericFormat(t *testing.T) {
	payload := []byte(`{"solve_time_utc":"2026-09-07T12:00:00Z","steps":[
		{"start_utc":"2026-09-07T12:00:00Z","duration_seconds":900,"battery_kw":1.0,"zero_exchange_active":true}]}`)
	sch, err := Parse(payload, ParseOptions{})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if sch.ZeroExchangeCapable || sch.Steps[0].ZeroExchange != nil {
		t.Error("the generic format must not carry a zero-exchange flag")
	}
}
