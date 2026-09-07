package mimirheim

import (
	"errors"
	"math"
	"os"
	"strings"
	"testing"
	"time"
)

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatalf("parse %q: %v", s, err)
	}
	return v.UTC()
}

const genericPayload = `{
  "solve_time_utc": "2026-09-07T10:00:00Z",
  "solve_status": "optimal",
  "horizon_start_utc": "2026-09-07T10:00:00Z",
  "step_seconds": 900,
  "steps": [
    {"start_utc":"2026-09-07T10:00:00Z","duration_seconds":900,"battery_kw":-2.5,"grid_import_kw":2.5,"grid_export_kw":0.0,"price_import_eur_per_kwh":0.12,"price_export_eur_per_kwh":0.02,"confidence":1.0},
    {"start_utc":"2026-09-07T10:15:00Z","duration_seconds":900,"battery_kw":1.5,"grid_import_kw":0.0,"grid_export_kw":0.0,"price_import_eur_per_kwh":0.30}
  ]
}`

func TestParseGenericFormat(t *testing.T) {
	sch, err := Parse([]byte(genericPayload), ParseOptions{})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if sch.Format != FormatGenericSteps {
		t.Errorf("format = %q, want %q", sch.Format, FormatGenericSteps)
	}
	if got, want := sch.SolveTime, mustTime(t, "2026-09-07T10:00:00Z"); !got.Equal(want) {
		t.Errorf("solve time = %s, want %s", got, want)
	}
	if len(sch.Steps) != 2 {
		t.Fatalf("steps = %d, want 2", len(sch.Steps))
	}
	if sch.Steps[0].BatteryKW != -2.5 {
		t.Errorf("step 0 battery = %v, want -2.5", sch.Steps[0].BatteryKW)
	}
	if !sch.Steps[0].Charging(0.05) {
		t.Error("step 0 should be charging under the default sign convention")
	}
	if !sch.Steps[1].Discharging(0.05) {
		t.Error("step 1 should be discharging")
	}
	if sch.Steps[0].Duration != 15*time.Minute {
		t.Errorf("duration = %s, want 15m", sch.Steps[0].Duration)
	}
	if !sch.HasPrices() {
		t.Error("both steps carry an import price")
	}
	if got, want := sch.Horizon(), mustTime(t, "2026-09-07T10:30:00Z"); !got.Equal(want) {
		t.Errorf("horizon = %s, want %s", got, want)
	}
}

func TestParseSignConventionInverted(t *testing.T) {
	sch, err := Parse([]byte(genericPayload), ParseOptions{Sign: SignPositiveCharge})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if sch.Steps[0].BatteryKW != 2.5 {
		t.Errorf("battery = %v, want 2.5 after inverting the convention", sch.Steps[0].BatteryKW)
	}
	if !sch.Steps[0].Discharging(0.05) {
		t.Error("with positive_charge the first step becomes a discharge")
	}
}

func TestParseUnknownSignConvention(t *testing.T) {
	if _, err := Parse([]byte(genericPayload), ParseOptions{Sign: "sideways"}); err == nil {
		t.Fatal("an unknown sign convention must be rejected")
	}
}

func TestParseLiveSolveResultWithBattery(t *testing.T) {
	payload, err := os.ReadFile("testdata/solve_result_battery.json")
	if err != nil {
		t.Fatal(err)
	}
	sch, err := Parse(payload, ParseOptions{})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if sch.Format != FormatSolveResult {
		t.Errorf("format = %q, want %q", sch.Format, FormatSolveResult)
	}
	if sch.BatteryDevice != "home_battery" {
		t.Errorf("battery device = %q, want home_battery", sch.BatteryDevice)
	}
	if sch.SolveStatus != "optimal" {
		t.Errorf("solve status = %q", sch.SolveStatus)
	}
	if got, want := sch.SolveTime, mustTime(t, "2026-09-07T11:45:00Z"); !got.Equal(want) {
		t.Errorf("solve time = %s, want %s", got, want)
	}
	// The payload carries a per-step "ts", so no anchor is needed at all.
	if sch.TimeSource != "payload:steps[].ts" {
		t.Errorf("time source = %q, want payload:steps[].ts", sch.TimeSource)
	}
	if got, want := sch.Steps[0].Start, mustTime(t, "2026-09-07T11:45:00Z"); !got.Equal(want) {
		t.Errorf("step 0 start = %s, want %s", got, want)
	}
	if sch.Steps[0].BatteryKW != -3.0 {
		t.Errorf("step 0 battery = %v, want -3", sch.Steps[0].BatteryKW)
	}
	if _, ok := sch.Steps[0].PredictedSocPercent(32); !ok {
		t.Error("the payload carries soc_kwh, so a predicted soc must be available")
	}
	// The other devices must not be counted as battery power.
	if !sch.Steps[0].HasDeviceBreakdown {
		t.Error("the device breakdown should be available")
	}
	if sch.Steps[0].NonBatteryNetKW <= 0 {
		t.Errorf("non-battery net = %v, want a PV surplus", sch.Steps[0].NonBatteryNetKW)
	}
}

func TestParseLiveSolveResultWithoutBatteryIsRejected(t *testing.T) {
	payload, err := os.ReadFile("testdata/solve_result_no_battery.json")
	if err != nil {
		t.Fatal(err)
	}
	_, err = Parse(payload, ParseOptions{})
	if err == nil {
		t.Fatal("a schedule without a battery device must be rejected")
	}
	if got := err.Error(); !strings.Contains(got, "battery") {
		t.Errorf("error %q should mention the missing battery device", got)
	}
}

func TestParseAmbiguousBatteryDevice(t *testing.T) {
	payload := `{"solve_time_utc":"2026-09-07T10:00:00Z","solve_status":"optimal","schedule":[
	 {"t":0,"ts":"2026-09-07T10:00:00Z","grid_import_kw":0,"grid_export_kw":0,
	  "devices":{"a":{"kw":-1,"type":"battery"},"b":{"kw":-2,"type":"battery"}}}]}`
	if _, err := Parse([]byte(payload), ParseOptions{}); err == nil {
		t.Fatal("two battery devices must be rejected unless one is configured")
	}
	sch, err := Parse([]byte(payload), ParseOptions{BatteryDevice: "b"})
	if err != nil {
		t.Fatalf("parse with an explicit device: %v", err)
	}
	if sch.Steps[0].BatteryKW != -2 {
		t.Errorf("battery = %v, want -2 (device b)", sch.Steps[0].BatteryKW)
	}
	if _, err := Parse([]byte(payload), ParseOptions{BatteryDevice: "c"}); err == nil {
		t.Fatal("a configured device that is absent must be rejected")
	}
}

func TestParseStepIndexNeedsAnchor(t *testing.T) {
	payload := `{"solve_status":"optimal","schedule":[
	 {"t":0,"grid_import_kw":0,"grid_export_kw":0,"devices":{"bat":{"kw":-1,"type":"battery"}}},
	 {"t":1,"grid_import_kw":0,"grid_export_kw":0,"devices":{"bat":{"kw":-1,"type":"battery"}}}]}`

	_, err := Parse([]byte(payload), ParseOptions{})
	if !errors.Is(err, ErrNoAnchor) {
		t.Fatalf("error = %v, want ErrNoAnchor", err)
	}

	anchor := Anchor{
		Step0Start:      mustTime(t, "2026-09-07T10:07:00Z"),
		Step0Source:     "mqtt:current_topic",
		SolveTime:       mustTime(t, "2026-09-07T10:07:00Z"),
		SolveTimeSource: "mqtt:current_topic",
	}
	sch, err := Parse([]byte(payload), ParseOptions{Anchor: anchor})
	if err != nil {
		t.Fatalf("parse with anchor: %v", err)
	}
	// The anchor is floored to the step grid, the way Mimirheim anchors its
	// own step 0.
	if got, want := sch.Steps[0].Start, mustTime(t, "2026-09-07T10:00:00Z"); !got.Equal(want) {
		t.Errorf("step 0 start = %s, want %s", got, want)
	}
	if got, want := sch.Steps[1].Start, mustTime(t, "2026-09-07T10:15:00Z"); !got.Equal(want) {
		t.Errorf("step 1 start = %s, want %s", got, want)
	}
	if sch.TimeSource != "mqtt:current_topic" {
		t.Errorf("time source = %q", sch.TimeSource)
	}
}

func TestParseRejectsNonFinitePower(t *testing.T) {
	// JSON has no NaN literal; a huge exponent decodes to +Inf.
	payload := `{"solve_time_utc":"2026-09-07T10:00:00Z","solve_status":"optimal","steps":[
	 {"start_utc":"2026-09-07T10:00:00Z","duration_seconds":900,"battery_kw":1e400}]}`
	if _, err := Parse([]byte(payload), ParseOptions{}); err == nil {
		t.Fatal("a non-finite battery power must be rejected")
	}
}

func TestParseRejectsBadDuration(t *testing.T) {
	payload := `{"solve_time_utc":"2026-09-07T10:00:00Z","solve_status":"optimal","steps":[
	 {"start_utc":"2026-09-07T10:00:00Z","duration_seconds":0,"battery_kw":1}]}`
	if _, err := Parse([]byte(payload), ParseOptions{}); err == nil {
		t.Fatal("a zero duration must be rejected")
	}
}

func TestParseEmptyScheduleRejected(t *testing.T) {
	if _, err := Parse([]byte(`{"solve_status":"optimal","schedule":[]}`), ParseOptions{}); err == nil {
		t.Fatal("an empty schedule must be rejected")
	}
}

func TestBatteryExportAndGridCharge(t *testing.T) {
	cases := []struct {
		name       string
		step       Step
		wantExport float64
		wantCharge float64
	}{
		{
			name:       "pv covers the export",
			step:       Step{BatteryKW: 1, GridExport: 2, NonBatteryNetKW: 3, HasDeviceBreakdown: true},
			wantExport: 0,
		},
		{
			name:       "battery exports beyond the pv surplus",
			step:       Step{BatteryKW: 2, GridExport: 3, NonBatteryNetKW: 1, HasDeviceBreakdown: true},
			wantExport: 2,
		},
		{
			name:       "no breakdown attributes the export to the battery",
			step:       Step{BatteryKW: 1.5, GridExport: 3},
			wantExport: 1.5,
		},
		{
			name:       "grid import only covers the house",
			step:       Step{BatteryKW: -2, GridImport: 1, NonBatteryNetKW: -1, HasDeviceBreakdown: true},
			wantCharge: 0,
		},
		{
			name:       "grid charges the battery",
			step:       Step{BatteryKW: -2, GridImport: 3, NonBatteryNetKW: -1, HasDeviceBreakdown: true},
			wantCharge: 2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.step.BatteryExportKW(); !almost(got, tc.wantExport) {
				t.Errorf("battery export = %v, want %v", got, tc.wantExport)
			}
			if got := tc.step.GridChargeKW(); !almost(got, tc.wantCharge) {
				t.Errorf("grid charge = %v, want %v", got, tc.wantCharge)
			}
		})
	}
}

func almost(a, b float64) bool { return a-b < 1e-9 && b-a < 1e-9 }

func TestBatteryDeviceTypeIsCheckedInEveryStep(t *testing.T) {
	// A payload where the selected name changes class part way through must
	// not have PV power integrated as battery power.
	payload := `{"solve_time_utc":"2026-09-07T10:00:00Z","solve_status":"optimal","schedule":[
	 {"t":0,"ts":"2026-09-07T10:00:00Z","grid_import_kw":0,"grid_export_kw":0,
	  "devices":{"bat":{"kw":-1,"type":"battery"}}},
	 {"t":1,"ts":"2026-09-07T10:15:00Z","grid_import_kw":0,"grid_export_kw":0,
	  "devices":{"bat":{"kw":4,"type":"pv"}}}]}`
	_, err := Parse([]byte(payload), ParseOptions{BatteryDevice: "bat"})
	if err == nil {
		t.Fatal("a device that changes type mid-schedule must be rejected")
	}
	if !strings.Contains(err.Error(), "type") {
		t.Errorf("error %q should explain the type mismatch", err)
	}
}

func TestConfiguredDeviceMustBeABattery(t *testing.T) {
	payload := `{"solve_time_utc":"2026-09-07T10:00:00Z","solve_status":"optimal","schedule":[
	 {"t":0,"ts":"2026-09-07T10:00:00Z","grid_import_kw":0,"grid_export_kw":0,
	  "devices":{"bat":{"kw":-1,"type":"battery"},"hybrid":{"kw":-2,"type":"hybrid_inverter"}}}]}`
	_, err := Parse([]byte(payload), ParseOptions{BatteryDevice: "hybrid"})
	if err == nil {
		t.Fatal("a hybrid inverter reports total AC exchange, not battery power; it must be rejected")
	}
}

func TestTimestampsWithoutASolveTimeAreRejected(t *testing.T) {
	// Mimirheim injects the per-step "ts" from the solve time, but falls back
	// to the current clock when the result carries none (mqtt_publisher.py,
	// _step_origin). A payload with ts and no solve_time_utc therefore has
	// timestamps that may have been relabelled at publish time, which is
	// exactly what a republish after a broker reconnect does.
	payload := `{"solve_status":"optimal","schedule":[
	 {"t":0,"ts":"2026-09-07T10:00:00Z","grid_import_kw":0,"grid_export_kw":0,
	  "devices":{"bat":{"kw":-1,"type":"battery"}}},
	 {"t":1,"ts":"2026-09-07T10:15:00Z","grid_import_kw":0,"grid_export_kw":0,
	  "devices":{"bat":{"kw":-1,"type":"battery"}}}]}`
	_, err := Parse([]byte(payload), ParseOptions{})
	if !errors.Is(err, ErrNoAnchor) {
		t.Fatalf("error = %v, want ErrNoAnchor: without solve_time_utc the step timestamps cannot be trusted", err)
	}
}

func TestPredictedSocIsTheEndOfTheStep(t *testing.T) {
	// Upstream: "soc_kwh: Terminal state of charge in kWh at the end of this
	// time step." The conversion to percent must use the configured capacity.
	payload := `{"solve_time_utc":"2026-09-07T10:00:00Z","solve_status":"optimal","schedule":[
	 {"t":0,"ts":"2026-09-07T10:00:00Z","grid_import_kw":0,"grid_export_kw":0,
	  "devices":{"bat":{"kw":-4,"type":"battery","soc_kwh":16.0}}}]}`
	sch, err := Parse([]byte(payload), ParseOptions{})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	soc, ok := sch.Steps[0].PredictedSocPercent(32)
	if !ok || math.Abs(soc-50) > 1e-9 {
		t.Errorf("predicted soc = %v (%t), want 50%% of a 32 kWh battery", soc, ok)
	}
}

func TestMixedTimestampsAreRejected(t *testing.T) {
	// One step without a timestamp is a hole in the plan. Deriving it from a
	// zero origin would put it in 1970, where it is dropped as expired and
	// leaves a gap in the middle of the control horizon.
	payload := `{"solve_time_utc":"2026-09-07T10:00:00Z","solve_status":"optimal","schedule":[
	 {"t":0,"ts":"2026-09-07T10:00:00Z","grid_import_kw":0,"grid_export_kw":0,
	  "devices":{"bat":{"kw":-1,"type":"battery"}}},
	 {"t":1,"grid_import_kw":0,"grid_export_kw":0,
	  "devices":{"bat":{"kw":-1,"type":"battery"}}},
	 {"t":2,"ts":"2026-09-07T10:30:00Z","grid_import_kw":0,"grid_export_kw":0,
	  "devices":{"bat":{"kw":-1,"type":"battery"}}}]}`
	_, err := Parse([]byte(payload), ParseOptions{})
	if err == nil {
		t.Fatal("a schedule with one step missing its timestamp must be rejected")
	}
	if !strings.Contains(err.Error(), "no timestamp") {
		t.Errorf("error %q should say which step is missing its timestamp", err)
	}
}
