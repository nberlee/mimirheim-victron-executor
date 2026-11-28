package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nberlee/mimirheim-victron-executor/internal/config"
	"github.com/nberlee/mimirheim-victron-executor/internal/victron"
)

// exampleConfig copies the shipped example configuration into a temporary
// directory with a writable state path, so the commands can be run for real.
func exampleConfig(t *testing.T, replace ...string) string {
	t.Helper()
	data, err := os.ReadFile("../../deploy/example-config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	out := strings.Replace(string(data),
		`path: "/data/mimirheim-victron-executor/state.json"`,
		`path: "`+filepath.Join(dir, "state.json")+`"`, 1)
	for i := 0; i+1 < len(replace); i += 2 {
		if !strings.Contains(out, replace[i]) {
			t.Fatalf("example config has no %q to replace", replace[i])
		}
		out = strings.Replace(out, replace[i], replace[i+1], 1)
	}
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(out), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func runCmd(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestVersion(t *testing.T) {
	code, out, _ := runCmd(t, "version")
	if code != 0 || !strings.Contains(out, "commit") {
		t.Errorf("version = %d, %q", code, out)
	}
}

func TestNoArgsAndUnknownCommand(t *testing.T) {
	if code, _, err := runCmd(t); code != 2 || !strings.Contains(err, "Usage") {
		t.Errorf("no arguments = %d, %q", code, err)
	}
	if code, _, err := runCmd(t, "explode"); code != 2 || !strings.Contains(err, "unknown command") {
		t.Errorf("unknown command = %d, %q", code, err)
	}
}

func TestValidateConfig(t *testing.T) {
	code, out, errOut := runCmd(t, "validate-config", "--config", exampleConfig(t))
	if code != 0 {
		t.Fatalf("validate-config = %d: %s", code, errOut)
	}
	for _, want := range []string{"is valid", "dry run               true", "Dynamic ESS mode 4"} {
		if !strings.Contains(out, want) {
			t.Errorf("output does not mention %q:\n%s", want, out)
		}
	}
}

func TestValidateConfigRequiresTheFlag(t *testing.T) {
	if code, _, errOut := runCmd(t, "validate-config"); code != 1 || !strings.Contains(errOut, "--config is required") {
		t.Errorf("missing --config = %d, %q", code, errOut)
	}
}

func TestPrintPlan(t *testing.T) {
	code, out, errOut := runCmd(t, "print-plan",
		"--config", exampleConfig(t),
		"--schedule-file", "../../examples/schedule-mimirheim.json",
		"--soc", "45",
		"--now", "2026-09-07T11:50:00Z")
	if code != 0 {
		t.Fatalf("print-plan = %d: %s", code, errOut)
	}
	for _, want := range []string{"mimirheim_solve_result", "home_battery", "targetsoc", "final target soc"} {
		if !strings.Contains(out, want) {
			t.Errorf("output does not mention %q:\n%s", want, out)
		}
	}
}

func TestPrintPlanRejectsAStaleFile(t *testing.T) {
	// The same file, evaluated a day later, must be refused.
	code, _, errOut := runCmd(t, "print-plan",
		"--config", exampleConfig(t),
		"--schedule-file", "../../examples/schedule-mimirheim.json",
		"--soc", "45",
		"--now", "2026-09-08T11:50:00Z")
	if code != 1 || !strings.Contains(errOut, "not acceptable") {
		t.Errorf("stale schedule = %d, %q", code, errOut)
	}
}

func TestPrintPlanNeedsASoc(t *testing.T) {
	code, _, errOut := runCmd(t, "print-plan",
		"--config", exampleConfig(t),
		"--schedule-file", "../../examples/schedule-generic.json",
		"--now", "2026-09-07T10:05:00Z")
	if code != 1 || !strings.Contains(errOut, "state of charge") {
		t.Errorf("missing soc = %d, %q", code, errOut)
	}
}

// TestExampleConfigStartsSafe: the shipped configuration writes nothing, and
// once dry_run is turned off it writes the windows but not the mode, so the
// windows can be checked on the GX before Dynamic ESS is handed them.
func TestExampleConfigStartsSafe(t *testing.T) {
	data, err := os.ReadFile("../../deploy/example-config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"\n  dry_run: true\n", "\n  set_mode_when_valid: false\n"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("example config does not contain %q", strings.TrimSpace(want))
		}
	}
}

func TestDryRunMakesNoLiveWrites(t *testing.T) {
	// The dry run reports what it would do and never touches a bus. On a
	// machine without the Victron settings it still has to succeed. Mode
	// writing is enabled so the preview covers every setting a live run
	// writes.
	code, out, errOut := runCmd(t, "dry-run",
		"--config", exampleConfig(t, "set_mode_when_valid: false", "set_mode_when_valid: true"),
		"--schedule-file", "../../examples/schedule-mimirheim.json",
		"--soc", "45",
		"--now", "2026-09-07T11:50:00Z")
	if code != 0 {
		t.Fatalf("dry-run = %d: %s", code, errOut)
	}
	if !strings.Contains(out, "dry run:") || !strings.Contains(out, "mode would end at 4") {
		t.Errorf("output does not report the dry run:\n%s", out)
	}
	// The preview must show every setting the live executor writes,
	// including the two battery power limits.
	for _, want := range []string{"BatteryChargeLimit", "BatteryDischargeLimit", "SystemEfficiency", "Mode"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("the logged writes do not include %s:\n%s", want, errOut)
		}
	}
}

// stubVictron is enough to see whether the startup fail-safe wrote anything.
type stubVictron struct {
	disables int
	err      error
}

func (s *stubVictron) Live() bool { return true }
func (s *stubVictron) ReadActualSoc(context.Context) (float64, bool, error) {
	return 0, false, nil
}
func (s *stubVictron) ReadMode(context.Context) (victron.Mode, bool, error) {
	return victron.ModeLocal, true, nil
}
func (s *stubVictron) ReadEssMinimumSoc(context.Context) (float64, bool, error) {
	return 0, false, nil
}
func (s *stubVictron) ReadSelfConsumeGridSetpoint(context.Context) (float64, bool, error) {
	return 0, false, nil
}
func (s *stubVictron) Apply(context.Context, victron.ApplyInput, *slog.Logger) (victron.ApplyResult, error) {
	return victron.ApplyResult{}, errors.New("not used")
}
func (s *stubVictron) DisableDynamicEss(context.Context, victron.DisableOptions) (bool, error) {
	s.disables++
	return true, s.err
}

func TestAnUnreadableStateFileStillSwitchesDynamicEssOff(t *testing.T) {
	// The executor cannot start, so nothing would be driving Dynamic ESS. It
	// must not be left executing whatever an earlier run put in the settings.
	cfg := config.Default()
	cfg.Victron.DryRun = false
	vc := &stubVictron{}

	failSafeDisable(cfg, vc, slog.New(slog.NewTextHandler(io.Discard, nil)), errors.New("state file is corrupt"), false)

	if vc.disables != 1 {
		t.Errorf("Dynamic ESS disabled %d times, want once", vc.disables)
	}
}

func TestTheStartupFailSafeHonoursTheConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*config.Config)
	}{
		{"dry run writes nothing", func(c *config.Config) { c.Victron.DryRun = true }},
		{"fallback_mode -1 leaves the mode alone", func(c *config.Config) {
			c.Victron.DryRun = false
			c.Victron.FallbackMode = -1
		}},
		{"leave_mode leaves the mode alone", func(c *config.Config) {
			c.Victron.DryRun = false
			c.Policy.FallbackOnInvalid = config.FallbackLeaveMode
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Default()
			tc.edit(&cfg)
			vc := &stubVictron{}

			failSafeDisable(cfg, vc, slog.New(slog.NewTextHandler(io.Discard, nil)), errors.New("state file is corrupt"), false)

			if vc.disables != 0 {
				t.Errorf("Dynamic ESS disabled %d times, want none", vc.disables)
			}
		})
	}
}

func TestTheStartupFailSafeCoversEveryWayOfNotRunning(t *testing.T) {
	// A state file that cannot be read is not the only way to end up with a
	// GX executing an old schedule and nothing driving it: an HTTP port that
	// is taken or an MQTT client that cannot be built do it too, and they
	// fail after the state file was opened.
	cfg := config.Default()
	cfg.Victron.DryRun = false
	vc := &stubVictron{}

	failSafeDisable(cfg, vc, slog.New(slog.NewTextHandler(io.Discard, nil)),
		errors.New("listen tcp 127.0.0.1:8080: bind: address already in use"), false)

	if vc.disables != 1 {
		t.Errorf("Dynamic ESS disabled %d times, want once", vc.disables)
	}
}

func TestTheStartupFailSafeHonoursTheManualOverride(t *testing.T) {
	// The override promised that nothing would be written. Failing to start
	// is not a reason to break that promise.
	cfg := config.Default()
	cfg.Victron.DryRun = false
	vc := &stubVictron{}

	failSafeDisable(cfg, vc, slog.New(slog.NewTextHandler(io.Discard, nil)),
		errors.New("listen tcp 127.0.0.1:8080: bind: address already in use"), true)

	if vc.disables != 0 {
		t.Errorf("Dynamic ESS disabled %d times under an override, want none", vc.disables)
	}
}
