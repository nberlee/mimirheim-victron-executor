// Package config holds the on-disk configuration of the executor, its
// defaults and its validation.
//
// The defaults are deliberately the safe ones: dry run enabled, no battery
// export, HTTP bound to localhost, and Dynamic ESS switched off when no
// trustworthy schedule is available.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config is the complete configuration of the executor.
type Config struct {
	MQTT       MQTT      `yaml:"mqtt"`
	Mimirheim  Mimirheim `yaml:"mimirheim"`
	Victron    Victron   `yaml:"victron"`
	Battery    Battery   `yaml:"battery"`
	Policy     Policy    `yaml:"policy"`
	State      State     `yaml:"state"`
	HTTP       HTTP      `yaml:"http"`
	Logging    Logging   `yaml:"logging"`
	sourcePath string    `yaml:"-"`
}

// MQTT configures the connection to the Mimirheim broker.
//
// The broker is remote: Mimirheim runs elsewhere and the GX device only
// consumes its schedules.
type MQTT struct {
	Broker   string `yaml:"broker"`
	ClientID string `yaml:"client_id"`
	Username string `yaml:"username"`
	Password string `yaml:"password"`
	// PasswordFile reads the password from a file instead, so that the
	// config file itself can stay world-readable.
	PasswordFile string `yaml:"password_file"`

	// ScheduleTopic carries the full horizon schedule (retained).
	ScheduleTopic string `yaml:"schedule_topic"`
	// StatusTopic carries the retained solve status. It is only used to log
	// that the optimiser reported a failed solve; it never feeds the
	// schedule.
	StatusTopic    string   `yaml:"status_topic"`
	QoS            byte     `yaml:"qos"`
	KeepAlive      Duration `yaml:"keep_alive"`
	ConnectTimeout Duration `yaml:"connect_timeout"`
	TLS            TLS      `yaml:"tls"`
}

// TLS configures an encrypted broker connection. It is used when the broker
// URL scheme is ssl/tls/mqtts/wss.
type TLS struct {
	CAFile             string `yaml:"ca_file"`
	CertFile           string `yaml:"cert_file"`
	KeyFile            string `yaml:"key_file"`
	InsecureSkipVerify bool   `yaml:"insecure_skip_verify"`
}

// Mimirheim configures how the schedule payload is interpreted.
type Mimirheim struct {
	// BatteryDevice is the name of the home battery in the per-step devices
	// map. Empty means "the single device of type battery".
	BatteryDevice string `yaml:"battery_device"`
	// SignConvention is the battery power sign convention of the payload:
	// positive_discharge (Mimirheim's own) or positive_charge.
	SignConvention string `yaml:"sign_convention"`
}

// Victron configures the local Dynamic ESS settings that are written.
type Victron struct {
	// DryRun keeps the executor from writing anything to D-Bus. Default true.
	DryRun bool `yaml:"dry_run"`
	// SetModeWhenValid allows setting Mode = 4 (local) after a successful
	// schedule write.
	SetModeWhenValid bool `yaml:"set_mode_when_valid"`
	// FallbackMode is the mode to write when no trustworthy schedule is
	// available: 0 (off) or, to leave the mode alone, -1.
	FallbackMode int `yaml:"fallback_mode"`
	// BatteryCapacityKWh is written to /Settings/DynamicEss/BatteryCapacity
	// and is the capacity the SOC conversion is based on.
	BatteryCapacityKWh float64 `yaml:"battery_capacity_kwh"`
	// SystemEfficiency is written to /Settings/DynamicEss/SystemEfficiency.
	// Both a fraction (0.92) and a percentage (92) are accepted; the setting
	// itself is a percentage in the range 50..100.
	SystemEfficiency float64 `yaml:"system_efficiency"`
	// MaxSlots limits how many windows may be written. The remaining slots
	// of the 48 that Dynamic ESS registers are always cleared, so
	// lowering this cannot leave an old window active.
	MaxSlots int `yaml:"max_slots"`
	// ScheduleStepSeconds is the nominal step length of the Mimirheim
	// schedule, used when the payload does not state it.
	ScheduleStepSeconds int `yaml:"schedule_step_seconds"`

	DBusSettingsService string `yaml:"dbus_settings_service"`
	ActualSocService    string `yaml:"actual_soc_service"`
	ActualSocPath       string `yaml:"actual_soc_path"`

	// TakeOverVRMMode allows switching a system that is under VRM Dynamic ESS
	// control (mode 1, 2 or 3) to local mode. Off by default: while VRM owns
	// the schedule it rewrites the slots every dispatch cycle, and two
	// schedulers fighting over them is worse than doing nothing.
	TakeOverVRMMode bool `yaml:"take_over_vrm_mode"`
	// WriteBatteryLimits writes battery.max_charge_kw and
	// battery.max_discharge_kw to /Settings/DynamicEss/BatteryChargeLimit
	// and BatteryDischargeLimit.
	//
	// Leave this on. The Dynamic ESS controller caps the charge rate it computes with
	// those settings and treats only a null value as "no limit", while
	// localsettings registers the default as -1. On a system where nothing
	// ever set them, scheduled charging is silently capped at about 1 kW.
	WriteBatteryLimits bool `yaml:"write_battery_limits"`
	// GridImportLimitKW and GridExportLimitKW are written to
	// /Settings/DynamicEss/GridImportLimit and GridExportLimit: the grid
	// connection, in kW. Both are required. localsettings registers -1
	// ("not set"), and on a Multi RS venus-dynamicess then raises a
	// TypeError in every window that has to clamp its grid setpoint and
	// falls back to self-consumption instead of executing the window.
	//
	// 0 is a valid limit (no import, or no export); an omitted key is not.
	GridImportLimitKW *float64 `yaml:"grid_import_limit_kw"`
	GridExportLimitKW *float64 `yaml:"grid_export_limit_kw"`
	// DisableOnPartialWrite switches Dynamic ESS off when a write fails after
	// it has already changed something. The schedule on the GX is then a
	// mixture of the new plan, one deactivated window and the old plan, which
	// is not a plan at all. This is deliberately separate from
	// policy.fallback_on_invalid, which is about a stale but coherent
	// schedule.
	DisableOnPartialWrite bool `yaml:"disable_on_partial_write"`
	// QuiesceModeDuringWrite switches Dynamic ESS off while the slots are
	// rewritten and back to local mode afterwards. It makes an update atomic
	// for the Dynamic ESS controller, at the price of a short control gap and
	// of that controller rebuilding its control loop every cycle.
	QuiesceModeDuringWrite bool `yaml:"quiesce_mode_during_write"`
}

// Battery describes the household battery and its care limits.
type Battery struct {
	MinSoc              float64 `yaml:"min_soc"`
	MaxSoc              float64 `yaml:"max_soc"`
	ReserveSoc          float64 `yaml:"reserve_soc"`
	MaxChargeKW         float64 `yaml:"max_charge_kw"`
	MaxDischargeKW      float64 `yaml:"max_discharge_kw"`
	ChargeEfficiency    float64 `yaml:"charge_efficiency"`
	DischargeEfficiency float64 `yaml:"discharge_efficiency"`
	// PowerToleranceKW is the slack allowed on the power limits before a
	// schedule is rejected, to absorb solver rounding.
	PowerToleranceKW float64 `yaml:"power_tolerance_kw"`
}

// FallbackAction names what to do when no trustworthy schedule is available.
type FallbackAction string

const (
	// FallbackDisable writes Dynamic ESS mode 0, so the controller stops
	// following the stale schedule and the system returns to plain ESS.
	FallbackDisable FallbackAction = "disable_dynamic_ess"
	// FallbackLeaveMode leaves the mode untouched. The old schedule keeps
	// running until it expires by itself.
	FallbackLeaveMode FallbackAction = "leave_mode"
)

// Policy holds the household rules.
type Policy struct {
	// StaleAfter is the maximum age of a solve before its schedule is
	// distrusted.
	StaleAfter Duration `yaml:"stale_after"`
	// MinScheduleHorizon is how far into the future a schedule must reach.
	MinScheduleHorizon Duration `yaml:"min_schedule_horizon"`
	// ScheduleTimeTolerance is how far the first step may start in the future
	// and how much clock skew is tolerated.
	ScheduleTimeTolerance Duration `yaml:"schedule_time_tolerance"`
	// AcceptedSolveStatuses lists the optimiser verdicts that may be
	// executed.
	AcceptedSolveStatuses []string `yaml:"accepted_solve_statuses"`

	AllowGridCharge        bool `yaml:"allow_grid_charge"`
	AllowBatteryExport     bool `yaml:"allow_battery_export"`
	DefaultAllowGridFeedIn bool `yaml:"default_allow_grid_feed_in"`
	// FallbackOnInvalid selects the fail-safe action.
	FallbackOnInvalid FallbackAction `yaml:"fallback_on_invalid"`
	// IdleStrategy is the Victron strategy used for steps that leave the
	// battery alone: targetsoc (hold the plan, deficits and excess go to the
	// grid) or selfconsume (let the battery follow the house).
	IdleStrategy string `yaml:"idle_strategy"`
	// IdleThresholdKW is the deadband below which a battery power is treated
	// as idle. Optimiser output carries rounding noise.
	IdleThresholdKW float64 `yaml:"idle_threshold_kw"`
	// ClampSoc allows clamping a computed target SOC into the configured
	// min/max window instead of rejecting the schedule.
	ClampSoc bool `yaml:"clamp_soc"`
	// SocTolerancePct is the slack allowed on the min/max SOC window before a
	// schedule is rejected, to absorb the offset between the optimiser's SOC
	// estimate and the measured SOC.
	SocTolerancePct float64 `yaml:"soc_tolerance_pct"`
	// ReevaluateInterval is how often the executor re-checks freshness and
	// re-applies the current plan.
	ReevaluateInterval Duration `yaml:"reevaluate_interval"`
	// TopOff finishes a climb to battery.max_soc that the plan already
	// intends. See TopOff.
	TopOff TopOff `yaml:"top_off"`
}

// TopOff configures how the last few percent below full are executed.
//
// The optimiser models the battery as accepting full power up to the top.
// Most chemistries do not: near full the BMS cuts the charge current to a
// trickle, and a shunt such as the Lynx only reports 100% after it has seen
// the absorption voltage for a while. A plan that budgets the remainder into
// one quarter-hour therefore arrives short, and the next solve schedules the
// rest again behind a few idle windows. Executed literally, the battery
// charges for a quarter-hour, sags back while idle, and never gets full.
//
// With top-off on, once the measured state of charge is at or above FromSoc
// and the plan reaches battery.max_soc within Lookahead without discharging
// first, every step up to that arrival is written as a charge to
// battery.max_soc. The battery keeps charging at whatever it accepts until it
// is really full; the plan after the arrival is executed unchanged.
type TopOff struct {
	Enabled bool `yaml:"enabled"`
	// FromSoc is the measured state of charge, in percent, from which a
	// planned climb to full is started at once and not interrupted.
	FromSoc float64 `yaml:"from_soc"`
	// Lookahead is how far ahead the planned arrival at full may lie.
	Lookahead Duration `yaml:"lookahead"`
}

// State configures the state file.
type State struct {
	Path string `yaml:"path"`
}

// HTTP configures the status endpoint.
type HTTP struct {
	// Listen is the bind address. It must stay on the loopback interface
	// unless AllowNonLoopback is set explicitly.
	Listen           string `yaml:"listen"`
	Enabled          bool   `yaml:"enabled"`
	AllowNonLoopback bool   `yaml:"allow_non_loopback"`
}

// Logging configures the structured logger.
type Logging struct {
	Level string `yaml:"level"`
	// Format is "text" (default, readable in the Venus OS logs) or "json".
	Format string `yaml:"format"`
}

// Default returns the built-in configuration. Every field the YAML file does
// not mention keeps the value from here.
func Default() Config {
	return Config{
		MQTT: MQTT{
			ClientID:       "mimirheim-victron-executor",
			ScheduleTopic:  "mimir/strategy/schedule",
			StatusTopic:    "mimir/status/last_solve",
			QoS:            1,
			KeepAlive:      Duration(30 * time.Second),
			ConnectTimeout: Duration(10 * time.Second),
		},
		Mimirheim: Mimirheim{SignConvention: "positive_discharge"},
		Victron: Victron{
			DryRun:                true,
			SetModeWhenValid:      true,
			FallbackMode:          0,
			SystemEfficiency:      0.92,
			MaxSlots:              48,
			ScheduleStepSeconds:   900,
			DBusSettingsService:   "com.victronenergy.settings",
			ActualSocService:      "com.victronenergy.system",
			ActualSocPath:         "/Dc/Battery/Soc",
			TakeOverVRMMode:       false,
			WriteBatteryLimits:    true,
			DisableOnPartialWrite: true,
		},
		Battery: Battery{
			MinSoc:              20,
			MaxSoc:              100,
			ReserveSoc:          30,
			ChargeEfficiency:    0.95,
			DischargeEfficiency: 0.95,
			PowerToleranceKW:    0.2,
		},
		Policy: Policy{
			StaleAfter:             Duration(45 * time.Minute),
			MinScheduleHorizon:     Duration(2 * time.Hour),
			ScheduleTimeTolerance:  Duration(20 * time.Minute),
			AcceptedSolveStatuses:  []string{"optimal", "feasible"},
			AllowGridCharge:        true,
			AllowBatteryExport:     false,
			DefaultAllowGridFeedIn: false,
			FallbackOnInvalid:      FallbackDisable,
			IdleStrategy:           "targetsoc",
			IdleThresholdKW:        0.05,
			ClampSoc:               false,
			SocTolerancePct:        2.0,
			ReevaluateInterval:     Duration(time.Minute),
			TopOff: TopOff{
				Enabled:   false,
				FromSoc:   97,
				Lookahead: Duration(4 * time.Hour),
			},
		},
		State:   State{Path: "/data/mimirheim-victron-executor/state.json"},
		HTTP:    HTTP{Listen: "127.0.0.1:8097", Enabled: true},
		Logging: Logging{Level: "info", Format: "text"},
	}
}

// Load reads, decodes and validates a configuration file.
func Load(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read config: %w", err)
	}
	cfg, err := Parse(data)
	if err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	cfg.sourcePath = path
	return cfg, nil
}

// Parse decodes and validates a configuration document. Unknown settings are
// refused, because a typo in a safety limit must not be silently ignored.
func Parse(data []byte) (Config, error) {
	cfg := Default()
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil && err.Error() != "EOF" {
		return Config{}, fmt.Errorf("parse yaml: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// SourcePath returns the file the configuration was loaded from.
func (c Config) SourcePath() string { return c.sourcePath }

// FallbackDisables reports whether the configured fail-safe actually switches
// Dynamic ESS off. Both settings that leave the mode alone are deliberate
// operator choices, and code that fails closed has to know the difference.
func (c Config) FallbackDisables() bool {
	return c.Policy.FallbackOnInvalid == FallbackDisable && c.Victron.FallbackMode == 0
}

// SystemEfficiencyPercent returns the efficiency as the percentage
// Dynamic ESS expects. A configured fraction (0 < v <= 1) is scaled.
func (c Config) SystemEfficiencyPercent() float64 {
	if c.Victron.SystemEfficiency <= 1 {
		return c.Victron.SystemEfficiency * 100
	}
	return c.Victron.SystemEfficiency
}

// Validate checks the configuration for the mistakes that would make the
// executor unsafe or useless.
func (c *Config) Validate() error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	// Non-finite numbers would silently defeat every comparison that uses
	// them: NaN compares false against everything, so a tolerance of NaN
	// turns its check into a no-op.
	for name, v := range map[string]float64{
		"victron.battery_capacity_kwh": c.Victron.BatteryCapacityKWh,
		"victron.system_efficiency":    c.Victron.SystemEfficiency,
		"battery.min_soc":              c.Battery.MinSoc,
		"battery.max_soc":              c.Battery.MaxSoc,
		"battery.reserve_soc":          c.Battery.ReserveSoc,
		"battery.max_charge_kw":        c.Battery.MaxChargeKW,
		"battery.max_discharge_kw":     c.Battery.MaxDischargeKW,
		"battery.charge_efficiency":    c.Battery.ChargeEfficiency,
		"battery.discharge_efficiency": c.Battery.DischargeEfficiency,
		"battery.power_tolerance_kw":   c.Battery.PowerToleranceKW,
		"policy.idle_threshold_kw":     c.Policy.IdleThresholdKW,
		"policy.soc_tolerance_pct":     c.Policy.SocTolerancePct,
		"policy.top_off.from_soc":      c.Policy.TopOff.FromSoc,
	} {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			add("%s must be a finite number", name)
		}
	}

	// MQTT.
	if c.MQTT.Broker == "" {
		add("mqtt.broker is required")
	} else if !strings.Contains(c.MQTT.Broker, "://") {
		add("mqtt.broker %q must include a scheme, e.g. tcp://host:1883 or ssl://host:8883", c.MQTT.Broker)
	}
	if c.MQTT.ClientID == "" {
		add("mqtt.client_id is required")
	}
	if c.MQTT.ScheduleTopic == "" {
		add("mqtt.schedule_topic is required")
	}
	if c.MQTT.QoS > 2 {
		add("mqtt.qos must be 0, 1 or 2")
	}
	if c.MQTT.KeepAlive.D() <= 0 {
		add("mqtt.keep_alive must be positive")
	}
	if c.MQTT.ConnectTimeout.D() <= 0 {
		add("mqtt.connect_timeout must be positive")
	}
	if c.MQTT.Username == "" && (c.MQTT.Password != "" || c.MQTT.PasswordFile != "") {
		add("mqtt.password is set without mqtt.username")
	}
	if c.MQTT.Password != "" && c.MQTT.PasswordFile != "" {
		add("set only one of mqtt.password and mqtt.password_file")
	}
	if c.MQTT.PasswordFile != "" {
		// Checked here so that validate-config, which the installer runs,
		// fails before the service crash-loops on a missing file.
		if _, err := os.ReadFile(c.MQTT.PasswordFile); err != nil {
			add("mqtt.password_file: %v", err)
		}
	}

	// Mimirheim.
	switch c.Mimirheim.SignConvention {
	case "positive_discharge", "positive_charge":
	default:
		add("mimirheim.sign_convention must be positive_discharge or positive_charge, got %q", c.Mimirheim.SignConvention)
	}

	// Victron.
	if c.Victron.MaxSlots < 1 || c.Victron.MaxSlots > 48 {
		add("victron.max_slots must be between 1 and 48 (Dynamic ESS registers 48 slots)")
	}
	if c.Victron.ScheduleStepSeconds < 60 || c.Victron.ScheduleStepSeconds > 86400 {
		add("victron.schedule_step_seconds must be between 60 and 86400")
	}
	if c.Victron.BatteryCapacityKWh <= 0 {
		add("victron.battery_capacity_kwh must be greater than 0")
	}
	if c.Victron.BatteryCapacityKWh > 1000 {
		add("victron.battery_capacity_kwh must not exceed 1000 (the maximum /Settings/DynamicEss/BatteryCapacity accepts)")
	}
	if eff := c.SystemEfficiencyPercent(); eff < 50 || eff > 100 {
		add("victron.system_efficiency %.4g is out of range: use a fraction between 0.5 and 1.0 or a percentage between 50 and 100",
			c.Victron.SystemEfficiency)
	}
	for name, v := range map[string]*float64{
		"victron.grid_import_limit_kw": c.Victron.GridImportLimitKW,
		"victron.grid_export_limit_kw": c.Victron.GridExportLimitKW,
	} {
		switch {
		case v == nil:
			add("%s is required: the grid connection in kW (0 for none). Unset, Dynamic ESS on a Multi RS fails in every window that has to limit its grid setpoint", name)
		case math.IsNaN(*v) || math.IsInf(*v, 0) || *v < 0 || *v > 9999.9:
			add("%s must be between 0 and 9999.9 kW, got %v", name, *v)
		}
	}
	if c.Victron.FallbackMode != 0 && c.Victron.FallbackMode != -1 {
		add("victron.fallback_mode must be 0 (write mode off) or -1 (leave the mode alone); VRM modes are never written")
	}
	if c.Victron.DBusSettingsService == "" {
		add("victron.dbus_settings_service is required")
	}
	if c.Victron.ActualSocService == "" || c.Victron.ActualSocPath == "" {
		add("victron.actual_soc_service and victron.actual_soc_path are required")
	}

	// Battery.
	if c.Battery.MinSoc < 0 || c.Battery.MinSoc >= 100 {
		add("battery.min_soc must be in [0, 100)")
	}
	if c.Battery.MaxSoc <= 0 || c.Battery.MaxSoc > 100 {
		add("battery.max_soc must be in (0, 100]")
	}
	if c.Battery.MinSoc >= c.Battery.MaxSoc {
		add("battery.min_soc (%.1f) must be below battery.max_soc (%.1f)", c.Battery.MinSoc, c.Battery.MaxSoc)
	}
	if c.Battery.ReserveSoc < c.Battery.MinSoc || c.Battery.ReserveSoc > c.Battery.MaxSoc {
		add("battery.reserve_soc (%.1f) must be within [min_soc, max_soc]", c.Battery.ReserveSoc)
	}
	if c.Battery.MaxChargeKW <= 0 {
		add("battery.max_charge_kw must be greater than 0")
	}
	if c.Battery.MaxDischargeKW <= 0 {
		add("battery.max_discharge_kw must be greater than 0")
	}
	if c.Battery.ChargeEfficiency <= 0 || c.Battery.ChargeEfficiency > 1 {
		add("battery.charge_efficiency must be in (0, 1]")
	}
	if c.Battery.DischargeEfficiency <= 0 || c.Battery.DischargeEfficiency > 1 {
		add("battery.discharge_efficiency must be in (0, 1]")
	}
	if c.Battery.PowerToleranceKW < 0 {
		add("battery.power_tolerance_kw must not be negative")
	}

	// Policy.
	if c.Policy.StaleAfter.D() <= 0 {
		add("policy.stale_after must be positive")
	}
	if c.Policy.MinScheduleHorizon.D() <= 0 {
		add("policy.min_schedule_horizon must be positive")
	}
	if c.Policy.ScheduleTimeTolerance.D() < 0 {
		add("policy.schedule_time_tolerance must not be negative")
	}
	if c.Policy.ReevaluateInterval.D() <= 0 {
		add("policy.reevaluate_interval must be positive")
	}
	if len(c.Policy.AcceptedSolveStatuses) == 0 {
		add("policy.accepted_solve_statuses must list at least one status")
	}
	switch c.Policy.FallbackOnInvalid {
	case FallbackDisable, FallbackLeaveMode:
	default:
		add("policy.fallback_on_invalid must be %q or %q, got %q", FallbackDisable, FallbackLeaveMode, c.Policy.FallbackOnInvalid)
	}
	switch c.Policy.IdleStrategy {
	case "targetsoc", "selfconsume":
	default:
		add("policy.idle_strategy must be targetsoc or selfconsume, got %q", c.Policy.IdleStrategy)
	}
	if c.Policy.IdleThresholdKW < 0 {
		add("policy.idle_threshold_kw must not be negative")
	}
	if c.Policy.SocTolerancePct < 0 || c.Policy.SocTolerancePct > 50 {
		add("policy.soc_tolerance_pct must be in [0, 50]")
	}
	if c.Policy.TopOff.Enabled {
		if c.Policy.TopOff.FromSoc <= c.Battery.MinSoc || c.Policy.TopOff.FromSoc >= c.Battery.MaxSoc {
			add("policy.top_off.from_soc must lie between battery.min_soc and battery.max_soc")
		}
		if c.Policy.TopOff.Lookahead.D() <= 0 || c.Policy.TopOff.Lookahead.D() > 24*time.Hour {
			add("policy.top_off.lookahead must be positive and at most 24h")
		}
	}
	if c.Policy.MinScheduleHorizon.D() > 48*time.Hour {
		add("policy.min_schedule_horizon must not exceed 48h")
	}

	// State and HTTP.
	if c.State.Path == "" {
		add("state.path is required")
	} else if !filepath.IsAbs(c.State.Path) {
		add("state.path %q must be absolute", c.State.Path)
	}
	if c.HTTP.Enabled {
		if c.HTTP.Listen == "" {
			add("http.listen is required when http.enabled is true")
		} else if err := validateLoopback(c.HTTP.Listen, c.HTTP.AllowNonLoopback); err != nil {
			add("http.listen: %v", err)
		}
	}

	switch c.Logging.Level {
	case "debug", "info", "warn", "error":
	default:
		add("logging.level must be debug, info, warn or error, got %q", c.Logging.Level)
	}
	switch c.Logging.Format {
	case "text", "json":
	default:
		add("logging.format must be text or json, got %q", c.Logging.Format)
	}

	return errors.Join(errs...)
}

// validateLoopback keeps the HTTP endpoint on the loopback interface unless
// the operator opted out. The endpoint can disable the executor, so it must
// not be reachable from the LAN by accident.
func validateLoopback(addr string, allowNonLoopback bool) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("%q is not a host:port address: %w", addr, err)
	}
	if port == "" {
		return fmt.Errorf("%q has no port", addr)
	}
	if allowNonLoopback {
		return nil
	}
	if host == "" {
		return errors.New("binding to all interfaces is not allowed; use 127.0.0.1 or set http.allow_non_loopback")
	}
	if host == "localhost" {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return fmt.Errorf("%q is not an IP address", host)
	}
	if !ip.IsLoopback() {
		return fmt.Errorf("%s is not a loopback address; set http.allow_non_loopback to expose the endpoint", host)
	}
	return nil
}

// ResolvedPassword returns the MQTT password, reading password_file when set.
func (c Config) ResolvedPassword() (string, error) {
	if c.MQTT.PasswordFile == "" {
		return c.MQTT.Password, nil
	}
	data, err := os.ReadFile(c.MQTT.PasswordFile)
	if err != nil {
		return "", fmt.Errorf("read mqtt.password_file: %w", err)
	}
	return strings.TrimSpace(string(data)), nil
}
