package victron

import (
	"context"
	"errors"
	"fmt"
)

// ErrUnavailable is returned when a path exists but currently has no valid
// value (velib encodes this as an empty array variant).
var ErrUnavailable = errors.New("victron: value unavailable")

// ErrNoSuchPath is returned when the settings path does not exist. On a GX
// device the /Settings/DynamicEss/* paths only exist after venus-dynamicess
// has started at least once, because it registers them.
var ErrNoSuchPath = errors.New("victron: no such path")

// RejectedError reports a SetValue call that reached the item but was refused
// by it. The Victron BusItem interface signals this with a non-zero int32
// return code rather than a D-Bus error.
type RejectedError struct {
	Service string
	Path    string
	Value   Value
	Code    int64
}

func (e *RejectedError) Error() string {
	return fmt.Sprintf("victron: %s%s rejected value %s (retcode %d)", e.Service, e.Path, e.Value, e.Code)
}

// Bus is the minimal view of the Victron D-Bus that this executor needs.
// Everything Victron-specific that touches the bus goes through it, so the
// scheduling logic can be tested without any D-Bus at all.
type Bus interface {
	// SetValue writes a value to a BusItem. It must return a non-nil error
	// when the item refused the value.
	SetValue(ctx context.Context, service, path string, v Value) error
	// GetValue reads a BusItem. An unavailable value must be reported as
	// ErrUnavailable, never as a zero Value.
	GetValue(ctx context.Context, service, path string) (Value, error)
	// GetTree reads every value below a group path in one call and returns
	// them keyed by the path relative to that group (for example "0/Start"
	// for /Settings/DynamicEss/Schedule/0/Start when path is
	// /Settings/DynamicEss/Schedule). Victron's localsettings implements this
	// as GetValue on the group object.
	GetTree(ctx context.Context, service, path string) (map[string]Value, error)
	// Writable reports whether SetValue actually reaches the bus. It is false
	// for the dry-run bus.
	Writable() bool
	// Close releases the underlying connection.
	Close() error
}

// Client binds a Bus to the configured Victron service names.
type Client struct {
	bus             Bus
	settingsService string
	socService      string
	socPath         string
}

// NewClient wraps bus. Empty service names fall back to the Victron defaults.
func NewClient(bus Bus, settingsService, socService, socPath string) *Client {
	if settingsService == "" {
		settingsService = DefaultSettingsService
	}
	if socService == "" {
		socService = DefaultSystemService
	}
	if socPath == "" {
		socPath = DefaultActualSocPath
	}
	return &Client{bus: bus, settingsService: settingsService, socService: socService, socPath: socPath}
}

// Bus returns the underlying bus.
func (c *Client) Bus() Bus { return c.bus }

// Live reports whether writes reach the real bus.
func (c *Client) Live() bool { return c.bus.Writable() }

// SetSetting writes one path under the settings service.
func (c *Client) SetSetting(ctx context.Context, path string, v Value) error {
	return c.bus.SetValue(ctx, c.settingsService, path, v)
}

// GetSetting reads one path under the settings service.
func (c *Client) GetSetting(ctx context.Context, path string) (Value, error) {
	return c.bus.GetValue(ctx, c.settingsService, path)
}

// ReadMode returns the current Dynamic ESS mode. The second result is false
// when the mode could not be read at all.
func (c *Client) ReadMode(ctx context.Context) (Mode, bool, error) {
	v, err := c.GetSetting(ctx, PathMode)
	if err != nil {
		return ModeOff, false, err
	}
	i, ok := v.AsInt()
	if !ok {
		return ModeOff, false, fmt.Errorf("%w: %s is not numeric", ErrUnavailable, PathMode)
	}
	return Mode(i), true, nil
}

// WriteMode writes the Dynamic ESS mode.
//
// It refuses to write any VRM mode. Writing mode 1, 2 or 3 would hand control
// of the schedule to the VRM cloud, which is exactly what this executor must
// never do; the guard is here, at the lowest level, so that no caller can get
// it wrong.
func (c *Client) WriteMode(ctx context.Context, m Mode) error {
	if m.IsVRM() {
		return fmt.Errorf("refusing to write Dynamic ESS mode %d (%s): VRM modes are never written by this executor", int(m), m)
	}
	if m != ModeOff && m != ModeLocal {
		return fmt.Errorf("refusing to write unknown Dynamic ESS mode %d", int(m))
	}
	return c.SetSetting(ctx, PathMode, Int(int64(m)))
}

// ReadActualSoc returns the measured battery state of charge in percent.
// The second result is false when the value is not available, which must be
// treated as "unknown", never as 0.
func (c *Client) ReadActualSoc(ctx context.Context) (float64, bool, error) {
	v, err := c.bus.GetValue(ctx, c.socService, c.socPath)
	if err != nil {
		if errors.Is(err, ErrUnavailable) || errors.Is(err, ErrNoSuchPath) {
			return 0, false, nil
		}
		return 0, false, err
	}
	f, ok := v.AsFloat()
	if !ok {
		return 0, false, nil
	}
	if f < 0 || f > 100 {
		return 0, false, fmt.Errorf("implausible actual soc %.2f%% from %s%s", f, c.socService, c.socPath)
	}
	return f, true, nil
}

// ReadActiveSocLimit returns the minimum state of charge the ESS is currently
// enforcing, as published by the BatteryLife delegate on the system service.
//
// venus-dynamicess uses this value as its own floor, so a plan that aims
// below it will simply not be executed. The executor only reads it, to be
// able to warn about that.
func (c *Client) ReadActiveSocLimit(ctx context.Context) (float64, bool, error) {
	v, err := c.bus.GetValue(ctx, c.socService, PathActiveSocLimit)
	if err != nil {
		if errors.Is(err, ErrUnavailable) || errors.Is(err, ErrNoSuchPath) {
			return 0, false, nil
		}
		return 0, false, err
	}
	f, ok := v.AsFloat()
	if !ok || f < 0 || f > 100 {
		return 0, false, nil
	}
	return f, true, nil
}

// Close closes the underlying bus.
func (c *Client) Close() error { return c.bus.Close() }
