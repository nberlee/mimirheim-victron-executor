package config

import (
	"strings"
	"testing"
	"time"
)

const minimalYAML = `
mqtt:
  broker: "tcp://broker.example:1883"
victron:
  battery_capacity_kwh: 32.0
  grid_import_limit_kw: 17.25
  grid_export_limit_kw: 17.25
battery:
  max_charge_kw: 15.0
  max_discharge_kw: 15.0
state:
  path: /data/mimirheim-victron-executor/state.json
`

func TestParseMinimal(t *testing.T) {
	cfg, err := Parse([]byte(minimalYAML))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	// Defaults must survive a partial file.
	if !cfg.Victron.DryRun {
		t.Error("dry run must default to true")
	}
	if cfg.Policy.FallbackOnInvalid != FallbackDisable {
		t.Errorf("fallback = %q, want %q", cfg.Policy.FallbackOnInvalid, FallbackDisable)
	}
	if cfg.Policy.StaleAfter.D() != 45*time.Minute {
		t.Errorf("stale after = %s, want 45m", cfg.Policy.StaleAfter)
	}
	if cfg.HTTP.Listen != "127.0.0.1:8097" {
		t.Errorf("http listen = %q", cfg.HTTP.Listen)
	}
	if cfg.Victron.MaxSlots != 48 {
		t.Errorf("max slots = %d, want 48", cfg.Victron.MaxSlots)
	}
	if got := cfg.SystemEfficiencyPercent(); got != 92 {
		t.Errorf("system efficiency = %v%%, want 92 (0.92 as a fraction)", got)
	}
}

func TestParseDurations(t *testing.T) {
	cfg, err := Parse(doc(mqttOK, victronOK, batteryOK, stateOK, `policy:
  stale_after: "30m"
  reevaluate_interval: "90s"
`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if cfg.Policy.StaleAfter.D() != 30*time.Minute {
		t.Errorf("stale after = %s", cfg.Policy.StaleAfter)
	}
	if cfg.Policy.ReevaluateInterval.D() != 90*time.Second {
		t.Errorf("reevaluate interval = %s", cfg.Policy.ReevaluateInterval)
	}
}

func TestSystemEfficiencyAcceptsPercent(t *testing.T) {
	cfg, err := Parse(doc(mqttOK, "victron:\n  battery_capacity_kwh: 32.0\n  grid_import_limit_kw: 17.25\n  grid_export_limit_kw: 17.25\n  system_efficiency: 88.0\n", batteryOK, stateOK))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got := cfg.SystemEfficiencyPercent(); got != 88 {
		t.Errorf("system efficiency = %v, want 88", got)
	}
}

// The sections a valid document needs. Cases replace the one they test.
const (
	mqttOK    = "mqtt:\n  broker: \"tcp://broker.example:1883\"\n"
	victronOK = "victron:\n  battery_capacity_kwh: 32.0\n  grid_import_limit_kw: 17.25\n  grid_export_limit_kw: 17.25\n"
	batteryOK = "battery:\n  max_charge_kw: 15.0\n  max_discharge_kw: 15.0\n"
	stateOK   = "state:\n  path: /data/mimirheim-victron-executor/state.json\n"
)

func doc(sections ...string) []byte { return []byte(strings.Join(sections, "")) }

func TestValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		yaml []byte
		want string
	}{
		{
			name: "no broker",
			yaml: doc(victronOK, batteryOK, stateOK),
			want: "mqtt.broker is required",
		},
		{
			name: "broker without a scheme",
			yaml: doc("mqtt:\n  broker: \"broker.example:1883\"\n", victronOK, batteryOK, stateOK),
			want: "must include a scheme",
		},
		{
			name: "no battery capacity",
			yaml: doc(mqttOK, batteryOK, stateOK),
			want: "victron.battery_capacity_kwh",
		},
		{
			name: "efficiency out of range",
			yaml: doc(mqttOK, "victron:\n  battery_capacity_kwh: 32.0\n  grid_import_limit_kw: 17.25\n  grid_export_limit_kw: 17.25\n  system_efficiency: 0.2\n", batteryOK, stateOK),
			want: "victron.system_efficiency",
		},
		{
			name: "min soc above max soc",
			yaml: doc(mqttOK, victronOK, "battery:\n  min_soc: 90\n  max_soc: 50\n  max_charge_kw: 5\n  max_discharge_kw: 5\n", stateOK),
			want: "battery.min_soc",
		},
		{
			name: "reserve outside the window",
			yaml: doc(mqttOK, victronOK, "battery:\n  min_soc: 20\n  max_soc: 90\n  reserve_soc: 95\n  max_charge_kw: 5\n  max_discharge_kw: 5\n", stateOK),
			want: "battery.reserve_soc",
		},
		{
			name: "zero charge power",
			yaml: doc(mqttOK, victronOK, "battery:\n  max_charge_kw: 0\n  max_discharge_kw: 5\n", stateOK),
			want: "battery.max_charge_kw",
		},
		{
			name: "unknown fallback",
			yaml: doc(mqttOK, victronOK, batteryOK, stateOK, "policy:\n  fallback_on_invalid: \"pray\"\n"),
			want: "policy.fallback_on_invalid",
		},
		{
			name: "unknown idle strategy",
			yaml: doc(mqttOK, victronOK, batteryOK, stateOK, "policy:\n  idle_strategy: \"guess\"\n"),
			want: "policy.idle_strategy",
		},
		{
			name: "grid limits missing",
			yaml: doc(mqttOK, "victron:\n  battery_capacity_kwh: 32.0\n", batteryOK, stateOK),
			want: "victron.grid_export_limit_kw is required",
		},
		{
			name: "negative grid limit",
			yaml: doc(mqttOK, "victron:\n  battery_capacity_kwh: 32.0\n  grid_import_limit_kw: -1\n  grid_export_limit_kw: 17.25\n", batteryOK, stateOK),
			want: "victron.grid_import_limit_kw must be between 0 and 9999.9",
		},
		{
			name: "vrm fallback mode",
			yaml: doc(mqttOK, "victron:\n  battery_capacity_kwh: 32.0\n  grid_import_limit_kw: 17.25\n  grid_export_limit_kw: 17.25\n  fallback_mode: 1\n", batteryOK, stateOK),
			want: "victron.fallback_mode",
		},
		{
			name: "too many slots",
			yaml: doc(mqttOK, "victron:\n  battery_capacity_kwh: 32.0\n  grid_import_limit_kw: 17.25\n  grid_export_limit_kw: 17.25\n  max_slots: 96\n", batteryOK, stateOK),
			want: "victron.max_slots",
		},
		{
			name: "http on all interfaces",
			yaml: doc(mqttOK, victronOK, batteryOK, stateOK, "http:\n  listen: \"0.0.0.0:8097\"\n"),
			want: "http.listen",
		},
		{
			name: "unknown sign convention",
			yaml: doc(mqttOK, victronOK, batteryOK, stateOK, "mimirheim:\n  sign_convention: \"sideways\"\n"),
			want: "mimirheim.sign_convention",
		},
		{
			name: "relative state path",
			yaml: doc(mqttOK, victronOK, batteryOK, "state:\n  path: \"state.json\"\n"),
			want: "state.path",
		},
		{
			name: "unknown field",
			yaml: doc(mqttOK, "victron:\n  battery_capacity_kwh: 32.0\n  grid_import_limit_kw: 17.25\n  grid_export_limit_kw: 17.25\n  wishful_thinking: true\n", batteryOK, stateOK),
			want: "field wishful_thinking not found",
		},
		{
			name: "bad duration",
			yaml: doc(mqttOK, victronOK, batteryOK, stateOK, "policy:\n  stale_after: \"soon\"\n"),
			want: "invalid duration",
		},
		{
			name: "password without a user",
			yaml: doc("mqtt:\n  broker: \"tcp://b:1883\"\n  password: \"secret\"\n", victronOK, batteryOK, stateOK),
			want: "mqtt.username",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse(tc.yaml)
			if err == nil {
				t.Fatal("want a validation error")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not mention %q", err, tc.want)
			}
		})
	}
}

func TestLoopbackExceptionIsExplicit(t *testing.T) {
	cfg, err := Parse(doc(mqttOK, victronOK, batteryOK, stateOK, "http:\n  listen: \"0.0.0.0:8097\"\n  allow_non_loopback: true\n"))
	if err != nil {
		t.Fatalf("an explicit opt-out must be accepted: %v", err)
	}
	if !cfg.HTTP.AllowNonLoopback {
		t.Error("the opt-out was not read")
	}
}

func TestExampleConfigIsValid(t *testing.T) {
	cfg, err := Load("../../deploy/example-config.yaml")
	if err != nil {
		t.Fatalf("the shipped example configuration must be valid: %v", err)
	}
	if !cfg.Victron.DryRun {
		t.Error("the example configuration must be a dry run")
	}
	if cfg.Policy.AllowBatteryExport {
		t.Error("the example configuration must not allow battery export")
	}
}

func TestNonFiniteNumbersAreRejected(t *testing.T) {
	// NaN compares false against everything, so a tolerance of NaN would
	// turn the correlation check into a no-op.
	for _, tc := range []struct{ name, yaml, want string }{
		{"nan capacity", "victron:\n  battery_capacity_kwh: .nan\n", "victron.battery_capacity_kwh"},
		{"nan grid limit", "victron:\n  battery_capacity_kwh: 32.0\n  grid_import_limit_kw: .nan\n  grid_export_limit_kw: 17.25\n", "victron.grid_import_limit_kw"},
		{"inf charge power", "battery:\n  max_charge_kw: .inf\n  max_discharge_kw: 5.0\n", "battery.max_charge_kw"},
		{"nan idle threshold", "policy:\n  idle_threshold_kw: .nan\n", "policy.idle_threshold_kw"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sections []string
			switch {
			case strings.HasPrefix(tc.yaml, "victron:"):
				sections = []string{mqttOK, tc.yaml, batteryOK, stateOK}
			case strings.HasPrefix(tc.yaml, "battery:"):
				sections = []string{mqttOK, victronOK, tc.yaml, stateOK}
			default:
				sections = []string{mqttOK, victronOK, batteryOK, stateOK, tc.yaml}
			}
			_, err := Parse(doc(sections...))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want a complaint about %s", err, tc.want)
			}
		})
	}
}

// TestGridLimitZeroIsExplicit: 0 is a valid grid limit (no export), unlike an
// omitted key.
func TestGridLimitZeroIsExplicit(t *testing.T) {
	cfg, err := Parse(doc(mqttOK, "victron:\n  battery_capacity_kwh: 32.0\n  grid_import_limit_kw: 17.25\n  grid_export_limit_kw: 0\n", batteryOK, stateOK))
	if err != nil {
		t.Fatalf("explicit zero export limit rejected: %v", err)
	}
	if cfg.Victron.GridExportLimitKW == nil || *cfg.Victron.GridExportLimitKW != 0 {
		t.Errorf("grid_export_limit_kw = %v, want an explicit 0", cfg.Victron.GridExportLimitKW)
	}
}

func TestTopOffValidation(t *testing.T) {
	base := Default()
	base.MQTT.Broker = "tcp://127.0.0.1:1883"
	base.Victron.BatteryCapacityKWh = 10
	base.Battery.MaxChargeKW = 5
	base.Battery.MaxDischargeKW = 5
	base.Victron.GridImportLimitKW = ptrF(17)
	base.Victron.GridExportLimitKW = ptrF(17)
	if err := base.Validate(); err != nil {
		t.Fatalf("base config: %v", err)
	}
	cases := []struct {
		name string
		mut  func(*Config)
		ok   bool
	}{
		{"disabled ignores the values", func(c *Config) { c.Policy.TopOff.FromSoc = 0 }, true},
		{"enabled with defaults", func(c *Config) { c.Policy.TopOff.Enabled = true }, true},
		{"from_soc at max", func(c *Config) { c.Policy.TopOff.Enabled = true; c.Policy.TopOff.FromSoc = 100 }, false},
		{"from_soc at min", func(c *Config) { c.Policy.TopOff.Enabled = true; c.Policy.TopOff.FromSoc = c.Battery.MinSoc }, false},
		{"zero lookahead", func(c *Config) { c.Policy.TopOff.Enabled = true; c.Policy.TopOff.Lookahead = 0 }, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := base
			tc.mut(&c)
			err := c.Validate()
			if (err == nil) != tc.ok {
				t.Errorf("validate = %v, want ok=%t", err, tc.ok)
			}
		})
	}
}

func ptrF(v float64) *float64 { return &v }
