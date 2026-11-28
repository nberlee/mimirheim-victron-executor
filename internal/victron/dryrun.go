package victron

import (
	"context"
	"log/slog"
)

// DryRunBus logs the writes it would perform and never touches the bus.
//
// Reads are passed through to an underlying bus when one is available, so that
// a dry run on a real GX device still sees the true battery SOC and the true
// Dynamic ESS mode. On a development machine there is no Victron D-Bus at all;
// the underlying bus is then nil and every read reports "unavailable".
type DryRunBus struct {
	under Bus
	log   *slog.Logger
}

// NewDryRunBus wraps under, which may be nil.
func NewDryRunBus(under Bus, log *slog.Logger) *DryRunBus {
	if log == nil {
		log = slog.Default()
	}
	return &DryRunBus{under: under, log: log}
}

// SetValue implements Bus by logging the intended write.
func (d *DryRunBus) SetValue(_ context.Context, service, path string, v Value) error {
	d.log.Info("dry-run write skipped", "service", service, "path", path, "value", v.String())
	return nil
}

// GetValue implements Bus.
func (d *DryRunBus) GetValue(ctx context.Context, service, path string) (Value, error) {
	if d.under == nil {
		return Value{}, ErrUnavailable
	}
	return d.under.GetValue(ctx, service, path)
}

// GetTree implements Bus.
func (d *DryRunBus) GetTree(ctx context.Context, service, path string) (map[string]Value, error) {
	if d.under == nil {
		return map[string]Value{}, nil
	}
	return d.under.GetTree(ctx, service, path)
}

// ListServices implements Bus.
func (d *DryRunBus) ListServices(ctx context.Context, prefix string) ([]string, error) {
	if d.under == nil {
		return nil, nil
	}
	return d.under.ListServices(ctx, prefix)
}

// Writable implements Bus and always reports false.
func (d *DryRunBus) Writable() bool { return false }

// Close closes the underlying bus, if any.
func (d *DryRunBus) Close() error {
	if d.under == nil {
		return nil
	}
	return d.under.Close()
}
