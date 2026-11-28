package main

import (
	"errors"
	"fmt"
	"log/slog"

	"github.com/nberlee/mimirheim-victron-executor/internal/config"
	"github.com/nberlee/mimirheim-victron-executor/internal/scheduler"
	"github.com/nberlee/mimirheim-victron-executor/internal/victron"
)

// loadConfig loads and validates the configuration file.
func loadConfig(path string) (config.Config, error) {
	if path == "" {
		return config.Config{}, errors.New("--config is required")
	}
	return config.Load(path)
}

// newVictronClient builds the Victron client the configuration asks for.
//
// In dry-run mode the real bus is still opened when it is available, so that
// a dry run on a GX device reads the true battery SOC and the true Dynamic
// ESS mode while writing nothing. On a development machine there is no
// Victron bus and the client simply reports every value as unavailable.
func newVictronClient(cfg config.Config, log *slog.Logger) (*victron.Client, error) {
	if cfg.Victron.DryRun {
		return newDryRunClient(cfg, log)
	}
	bus, err := victron.DialSystemBus()
	if err != nil {
		return nil, fmt.Errorf("victron.dry_run is false but the D-Bus is not reachable: %w", err)
	}
	return victron.NewClient(bus, cfg.Victron.DBusSettingsService, cfg.Victron.ActualSocService, cfg.Victron.ActualSocPath), nil
}

// newDryRunClient builds a client that never writes.
func newDryRunClient(cfg config.Config, log *slog.Logger) (*victron.Client, error) {
	var under victron.Bus
	if bus, err := victron.DialSystemBus(); err != nil {
		log.Info("no Victron D-Bus available; dry-run reads will report unavailable", "error", err)
	} else {
		under = bus
	}
	return victron.NewClient(victron.NewDryRunBus(under, log),
		cfg.Victron.DBusSettingsService, cfg.Victron.ActualSocService, cfg.Victron.ActualSocPath), nil
}

// applyInputFor builds the write request for a plan. It must stay in step
// with what the service sends, because the dry-run command is what an
// operator reads before going live.
func applyInputFor(cfg config.Config, plan scheduler.Plan) victron.ApplyInput {
	var chargeLimit, dischargeLimit float64
	if cfg.Victron.WriteBatteryLimits {
		chargeLimit = cfg.Battery.MaxChargeKW
		dischargeLimit = cfg.Battery.MaxDischargeKW
	}
	return victron.ApplyInput{
		Slots:                   plan.Slots,
		BatteryCapacityKWh:      cfg.Victron.BatteryCapacityKWh,
		SystemEfficiencyPercent: cfg.SystemEfficiencyPercent(),
		BatteryChargeLimitKW:    chargeLimit,
		BatteryDischargeLimitKW: dischargeLimit,
		GridImportLimitKW:       cfg.Victron.GridImportLimitKW,
		GridExportLimitKW:       cfg.Victron.GridExportLimitKW,
		SetLocalMode:            cfg.Victron.SetModeWhenValid,
		TakeOverVRMMode:         cfg.Victron.TakeOverVRMMode,
		QuiesceMode:             cfg.Victron.QuiesceModeDuringWrite,
		MaxSlots:                cfg.Victron.MaxSlots,
	}
}
