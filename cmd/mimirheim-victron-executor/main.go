// Command mimirheim-victron-executor bridges Mimirheim schedules from MQTT
// into the local Victron Dynamic ESS schedule settings on a GX device.
//
// It does not replace venus-dynamicess: it only writes
// /Settings/DynamicEss/Schedule/* and sets /Settings/DynamicEss/Mode to 4
// (local), after which stock venus-dynamicess executes the schedule.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/nberlee/mimirheim-victron-executor/internal/config"
	"github.com/nberlee/mimirheim-victron-executor/internal/logging"
	"github.com/nberlee/mimirheim-victron-executor/internal/mimirheim"
	"github.com/nberlee/mimirheim-victron-executor/internal/policy"
	"github.com/nberlee/mimirheim-victron-executor/internal/scheduler"
	"github.com/nberlee/mimirheim-victron-executor/internal/service"
	"github.com/nberlee/mimirheim-victron-executor/internal/state"
	"github.com/nberlee/mimirheim-victron-executor/internal/version"
	"github.com/nberlee/mimirheim-victron-executor/internal/victron"
)

// failSafeStartupTimeout bounds the one write the executor makes when it
// cannot start at all.
const failSafeStartupTimeout = 10 * time.Second

const usage = `mimirheim-victron-executor - bridge Mimirheim MQTT schedules to Victron local Dynamic ESS

Usage:
  mimirheim-victron-executor run             --config <file>
  mimirheim-victron-executor validate-config --config <file>
  mimirheim-victron-executor print-plan      --config <file> --schedule-file <file> [--soc <percent>] [--now <rfc3339>]
  mimirheim-victron-executor dry-run         --config <file> --schedule-file <file> [--soc <percent>] [--now <rfc3339>]
  mimirheim-victron-executor version

Commands:
  run              Subscribe to MQTT and keep the Victron schedule up to date.
  validate-config  Load and validate the configuration, then exit.
  print-plan       Convert a schedule file into a plan and print it. Touches nothing.
  dry-run          Same as print-plan, and log the D-Bus writes that would be made.
  version          Print the build version.
`

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	cmd, rest := args[0], args[1:]

	var err error
	switch cmd {
	case "run":
		err = cmdRun(rest, stderr)
	case "validate-config":
		err = cmdValidateConfig(rest, stdout)
	case "print-plan":
		err = cmdPlan(rest, stdout, stderr, false)
	case "dry-run":
		err = cmdPlan(rest, stdout, stderr, true)
	case "version":
		fmt.Fprintln(stdout, version.String())
		return 0
	case "-h", "--help", "help":
		fmt.Fprint(stdout, usage)
		return 0
	default:
		fmt.Fprintf(stderr, "unknown command %q\n\n%s", cmd, usage)
		return 2
	}

	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	return 0
}

// cmdRun runs the service.
func cmdRun(args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "", "path to the configuration file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := loadConfig(*configPath)
	if err != nil {
		return err
	}
	log, err := logging.New(stderr, cfg.Logging.Level, cfg.Logging.Format)
	if err != nil {
		return err
	}

	log.Info("starting",
		"version", version.Version,
		"commit", version.Commit,
		"config", cfg.SourcePath(),
		"dry_run", cfg.Victron.DryRun,
		"broker", cfg.MQTT.Broker,
		"schedule_topic", cfg.MQTT.ScheduleTopic,
		"battery_capacity_kwh", cfg.Victron.BatteryCapacityKWh,
		"max_slots", cfg.Victron.MaxSlots)
	if cfg.Policy.IdleStrategy == "selfconsume" {
		log.Warn("policy.idle_strategy is selfconsume, which only applies to idle windows the optimiser published no state of charge for; Mimirheim publishes one for every step, so in practice every window is written as targetsoc")
	}
	if cfg.Victron.DryRun {
		log.Warn("dry run: no Victron setting will be written; set victron.dry_run to false to go live")
	}

	client, err := newVictronClient(cfg, log)
	if err != nil {
		return err
	}
	defer client.Close()

	store, err := state.Open(cfg.State.Path, log)
	if err != nil {
		// Without the state file there is no way to know what an earlier run
		// left on the GX, and a Dynamic ESS that nothing is driving must not
		// keep executing whatever is in the settings. The supervisor will
		// restart this process, so nothing here retries: it switches off what
		// it safely can and reports why it stopped.
		// The state file is what records the manual override, so when it
		// cannot be read the override cannot be honoured. Switching off is
		// the safer of the two unknowns.
		failSafeDisable(cfg, client, log, err, false)
		return err
	}
	if st := store.Get(); st.OverrideDisabled {
		log.Warn("manual override is active in the state file; nothing will be written until it is cleared",
			"state_file", store.Path())
	}

	svc, err := service.New(cfg, log, client, store)
	if err != nil {
		failSafeDisable(cfg, client, log, err, store.Get().OverrideDisabled)
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := svc.Run(ctx); err != nil {
		// Run only fails where it could not get going at all - an MQTT client
		// it could not build, an HTTP address it could not bind. It may have
		// failed before its first evaluation, so nothing has judged what the
		// GX is executing, and the settings still hold whatever an earlier
		// run left there.
		failSafeDisable(cfg, client, log, err, store.Get().OverrideDisabled)
		return err
	}
	log.Info("stopped")
	return nil
}

// cmdValidateConfig loads the configuration and reports what it means.
func cmdValidateConfig(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("validate-config", flag.ContinueOnError)
	fs.SetOutput(stdout)
	configPath := fs.String("config", "", "path to the configuration file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := loadConfig(*configPath)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "configuration %s is valid\n\n", cfg.SourcePath())
	fmt.Fprintf(stdout, "  broker                %s\n", cfg.MQTT.Broker)
	fmt.Fprintf(stdout, "  schedule topic        %s (qos %d)\n", cfg.MQTT.ScheduleTopic, cfg.MQTT.QoS)
	fmt.Fprintf(stdout, "  dry run               %t\n", cfg.Victron.DryRun)
	fmt.Fprintf(stdout, "  set local mode        %t (Dynamic ESS mode 4)\n", cfg.Victron.SetModeWhenValid)
	fmt.Fprintf(stdout, "  battery capacity      %.2f kWh\n", cfg.Victron.BatteryCapacityKWh)
	fmt.Fprintf(stdout, "  system efficiency     %.1f%% (written to /Settings/DynamicEss/SystemEfficiency)\n", cfg.SystemEfficiencyPercent())
	fmt.Fprintf(stdout, "  grid limits           import %.2f kW / export %.2f kW\n", *cfg.Victron.GridImportLimitKW, *cfg.Victron.GridExportLimitKW)
	fmt.Fprintf(stdout, "  soc window            %.1f%% .. %.1f%% (reserve %.1f%%, tolerance %.1f%%)\n",
		cfg.Battery.MinSoc, cfg.Battery.MaxSoc, cfg.Battery.ReserveSoc, cfg.Policy.SocTolerancePct)
	fmt.Fprintf(stdout, "  grid charge / export  %t / %t\n", cfg.Policy.AllowGridCharge, cfg.Policy.AllowBatteryExport)
	fmt.Fprintf(stdout, "  stale after           %s (fallback: %s)\n", cfg.Policy.StaleAfter, cfg.Policy.FallbackOnInvalid)
	fmt.Fprintf(stdout, "  state file            %s\n", cfg.State.Path)
	if cfg.HTTP.Enabled {
		fmt.Fprintf(stdout, "  http endpoint         %s\n", cfg.HTTP.Listen)
	}
	return nil
}

// cmdPlan converts a schedule file into a plan. With dryRun it also runs the
// write path against the dry-run bus, so the intended D-Bus writes are logged.
func cmdPlan(args []string, stdout, stderr io.Writer, dryRun bool) error {
	name := "print-plan"
	if dryRun {
		name = "dry-run"
	}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "", "path to the configuration file")
	schedulePath := fs.String("schedule-file", "", "path to a schedule payload as published on MQTT")
	socFlag := fs.Float64("soc", -1, "starting state of charge in percent; required when no GX is reachable")
	nowFlag := fs.String("now", "", "evaluate as if it were this RFC3339 time (default: the current time)")
	solveTimeFlag := fs.String("solve-time", "", "solve time to assume when the payload carries none (RFC3339)")
	essMinSocFlag := fs.Float64("ess-min-soc", -1, "ESS minimum state of charge in percent, as the GX enforces it; without it, dry-run reads it from the GX when one is reachable, and the zero-exchange flags are not used when it stays unknown")
	gridSetpointFlag := fs.Float64("selfconsume-grid-setpoint", math.NaN(), "grid setpoint in W that a selfconsume window holds: 0 on a Multi RS, the ESS grid setpoint on VE.Bus; without it, dry-run reads it from the GX when one is reachable, and the zero-exchange flags are not used when it stays unknown")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *schedulePath == "" {
		return errors.New("--schedule-file is required")
	}
	cfg, err := loadConfig(*configPath)
	if err != nil {
		return err
	}
	log, err := logging.New(stderr, cfg.Logging.Level, cfg.Logging.Format)
	if err != nil {
		return err
	}

	now := time.Now().UTC()
	if *nowFlag != "" {
		now, err = time.Parse(time.RFC3339, *nowFlag)
		if err != nil {
			return fmt.Errorf("--now: %w", err)
		}
		now = now.UTC()
	}

	payload, err := os.ReadFile(*schedulePath)
	if err != nil {
		return fmt.Errorf("read schedule file: %w", err)
	}

	var anchor mimirheim.Anchor
	if *solveTimeFlag != "" {
		t, err := time.Parse(time.RFC3339, *solveTimeFlag)
		if err != nil {
			return fmt.Errorf("--solve-time: %w", err)
		}
		anchor.SolveTime = t.UTC()
		anchor.SolveTimeSource = "flag:--solve-time"
		anchor.Step0Start = t.UTC()
		anchor.Step0Source = "flag:--solve-time"
	}

	sch, err := mimirheim.Parse(payload, mimirheim.ParseOptions{
		BatteryDevice: cfg.Mimirheim.BatteryDevice,
		Sign:          mimirheim.SignConvention(cfg.Mimirheim.SignConvention),
		StepSeconds:   cfg.Victron.ScheduleStepSeconds,
		Anchor:        anchor,
	})
	if err != nil {
		return err
	}

	if err := policy.Validate(sch, cfg, now); err != nil {
		return fmt.Errorf("the schedule is not acceptable: %w", err)
	}

	soc := *socFlag
	socSource := scheduler.StartSocOperator
	if soc < 0 {
		if v, ok := scheduler.PredictedStartSoc(sch, now, cfg.Battery, cfg.Victron.BatteryCapacityKWh); ok {
			soc, socSource = v, scheduler.StartSocPredicted
		} else {
			return errors.New("no starting state of charge: pass --soc, or use a schedule that predicts one")
		}
	}
	if soc > 100 {
		return fmt.Errorf("--soc %.2f is not a percentage", soc)
	}
	var essMinSoc *float64
	if *essMinSocFlag >= 0 {
		if *essMinSocFlag > 100 {
			return fmt.Errorf("--ess-min-soc %.2f is not a percentage", *essMinSocFlag)
		}
		v := *essMinSocFlag
		essMinSoc = &v
	}
	var gridSetpoint *float64
	if !math.IsNaN(*gridSetpointFlag) {
		v := *gridSetpointFlag
		gridSetpoint = &v
	}

	// dry-run talks to the GX anyway, so it asks for the floor the service
	// would use. print-plan touches nothing and relies on the flag.
	var client *victron.Client
	if dryRun {
		client, err = newDryRunClient(cfg, log)
		if err != nil {
			return err
		}
		defer client.Close()
		if essMinSoc == nil {
			if v, ok, err := client.ReadEssMinimumSoc(context.Background()); err != nil {
				log.Warn("reading the ESS minimum state of charge failed", "error", err)
			} else if ok {
				essMinSoc = &v
			}
		}
		if gridSetpoint == nil {
			if v, ok, err := client.ReadSelfConsumeGridSetpoint(context.Background()); err != nil {
				log.Warn("reading the self-consume grid setpoint failed", "error", err)
			} else if ok {
				gridSetpoint = &v
			}
		}
	}

	plan, err := scheduler.Build(sch, scheduler.Options{
		Now:                      now,
		StartSoc:                 soc,
		StartSocSource:           socSource,
		CapacityKWh:              cfg.Victron.BatteryCapacityKWh,
		Battery:                  cfg.Battery,
		Policy:                   cfg.Policy,
		MaxSlots:                 cfg.Victron.MaxSlots,
		MergePowerToleranceKW:    cfg.Battery.PowerToleranceKW / 2,
		EssMinSoc:                essMinSoc,
		SelfConsumeGridSetpointW: gridSetpoint,
	})
	if err != nil {
		return err
	}

	printPlan(stdout, plan, sch, now)

	if dryRun {
		res, err := client.Apply(context.Background(), applyInputFor(cfg, plan), log)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "\ndry run: %d writes would have been made, mode would end at %d (%s)\n",
			res.Writes, int(res.ModeAfter), res.ModeAfter)
	}
	return nil
}

// printPlan renders a plan for a human.
func printPlan(w io.Writer, plan scheduler.Plan, sch mimirheim.Schedule, now time.Time) {
	fmt.Fprintf(w, "schedule solved at %s (%s old), status %q, format %s, time source %s\n",
		sch.SolveTime.Format(time.RFC3339), now.Sub(sch.SolveTime).Round(time.Second), sch.SolveStatus, sch.Format, sch.TimeSource)
	if sch.BatteryDevice != "" {
		fmt.Fprintf(w, "battery device %q\n", sch.BatteryDevice)
	}
	fmt.Fprintf(w, "start soc %.2f%% (%s), %d input steps, %d dropped as past, %d slots\n",
		plan.StartSoc, plan.StartSocSource, plan.InputSteps, plan.DroppedPastSteps, len(plan.Slots))
	fmt.Fprintln(w)

	fmt.Fprintf(w, "%-3s %-20s %-9s %-8s %-11s %-24s %s\n", "#", "start (utc)", "duration", "target", "strategy", "restrictions", "feed-in")
	for i, s := range plan.Slots {
		fmt.Fprintf(w, "%-3d %-20s %-9s %7.2f%% %-11s %-24s %t\n",
			i, s.Start.Format("2006-01-02 15:04:05"), s.Duration.String(), s.TargetSoc, s.Strategy, s.Restrictions, s.AllowGridFeedIn)
	}
	fmt.Fprintf(w, "\nfirst slot %s, last slot ends %s, final target soc %.2f%%\n",
		plan.FirstSlotStart.Format(time.RFC3339), plan.LastSlotEnd.Format(time.RFC3339), plan.FinalTargetSoc)
	if plan.ZeroExchangeSteps > 0 || plan.ZeroExchangeDeclinedSteps > 0 {
		fmt.Fprintf(w, "zero exchange: %d steps in %d selfconsume slots, %d flagged steps declined\n",
			plan.ZeroExchangeSteps, plan.ZeroExchangeSlots, plan.ZeroExchangeDeclinedSteps)
	}
	if plan.ZeroExchangeDisabledReason != "" {
		fmt.Fprintf(w, "zero exchange not used: %s\n", plan.ZeroExchangeDisabledReason)
	}
	if plan.TopOffUntil != nil {
		fmt.Fprintf(w, "top-off: %d steps charge to full without a break until %s\n",
			plan.TopOffSteps, plan.TopOffUntil.Format(time.RFC3339))
	}
	for _, warn := range plan.Warnings {
		fmt.Fprintf(w, "warning: %s\n", warn)
	}
}

// failSafeDisable switches Dynamic ESS off when the executor cannot run.
//
// Every way of failing to get going leads here, because they share one
// consequence: the GX keeps executing what is in its settings and nothing is
// driving it. The supervisor restarts the process, so nothing here retries.
//
// The client's own refusals are the guards that matter: it will not touch a
// mode it cannot read, and it will not switch off a mode that belongs to VRM.
// The operator's choice not to have anything switched off is honoured too.
func failSafeDisable(cfg config.Config, client service.VictronClient, log *slog.Logger, cause error, overridden bool) {
	log.Error("the executor cannot run", "error", cause)
	switch {
	case overridden:
		log.Warn("manual override is active: Dynamic ESS is left as it is; check by hand whether it is still executing an old schedule")
		return
	case cfg.Victron.DryRun:
		log.Warn("dry run: Dynamic ESS is left as it is")
		return
	case !cfg.FallbackDisables():
		log.Warn("Dynamic ESS is left as it is by configuration; check by hand whether it is still executing an old schedule")
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), failSafeStartupTimeout)
	defer cancel()
	changed, err := client.DisableDynamicEss(ctx, victron.DisableOptions{})
	switch {
	case err != nil:
		log.Error("could not switch Dynamic ESS off; it may still be executing an old schedule", "error", err)
	case changed:
		log.Warn("Dynamic ESS switched off: the executor cannot run and nothing would be driving it")
	default:
		log.Info("Dynamic ESS was already off")
	}
}
