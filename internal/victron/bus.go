package victron

import (
	"context"
	"errors"
	"fmt"
	"math"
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
	// ListServices returns the names of the services on the bus that start
	// with prefix, sorted.
	ListServices(ctx context.Context, prefix string) ([]string, error)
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

// ReadEssMinimumSoc returns the minimum state of charge the ESS enforces on
// the device venus-dynamicess drives.
//
// It matters in two places. venus-dynamicess will not discharge below it in
// any window, which the service warns about; and inside a SELFCONSUME window
// it is the only floor there is, because the controller then has no target at
// all. The second use is why an uncertain answer is reported as unknown
// rather than guessed.
//
// venus-dynamicess picks the connected device with the lowest DeviceInstance
// and publishes that device's floor as /DynamicEss/MinimumSoc, but only while
// it is active. Without it the selected device is unknown, and every floor it
// could have must agree:
//
//   - /Control/ActiveSocLimit on the system service, the floor of a VE.Bus
//     system (BatteryLife). It is empty on a Multi RS system.
//   - /Settings/Ess/MinimumSocLimit on each com.victronenergy.acsystem
//     service, the Multi RS devices venus-dynamicess drives. Each of them
//     could be the selected device, so one whose floor cannot be read makes
//     the answer unknown.
//
// Disagreement, for instance VE.Bus against Multi RS, means it cannot be told
// which one applies, and the answer is unknown.
func (c *Client) ReadEssMinimumSoc(ctx context.Context) (float64, bool, error) {
	// Both system paths live on the system service, whatever service the
	// measured state of charge is configured to come from.
	if f, ok, err := c.readSocLimit(ctx, DefaultSystemService, PathDynamicEssMinimumSoc); err != nil {
		return 0, false, err
	} else if ok {
		return f, true, nil
	}

	var candidates []float64
	if f, ok, err := c.readSocLimit(ctx, DefaultSystemService, PathActiveSocLimit); err != nil {
		return 0, false, err
	} else if ok {
		candidates = append(candidates, f)
	}
	services, err := c.bus.ListServices(ctx, AcSystemServicePrefix)
	if err != nil {
		return 0, false, err
	}
	for _, svc := range services {
		f, ok, err := c.readSocLimit(ctx, svc, PathEssMinimumSocLimit)
		if err != nil {
			return 0, false, err
		}
		if !ok {
			// This device may be the one Dynamic ESS drives, and its floor
			// cannot be read: the floor is unknown, not the others' value.
			return 0, false, nil
		}
		candidates = append(candidates, f)
	}
	if len(candidates) == 0 {
		return 0, false, nil
	}
	for _, f := range candidates[1:] {
		if math.Abs(f-candidates[0]) > essFloorAgreement {
			return 0, false, nil
		}
	}
	return candidates[0], true, nil
}

// ReadSelfConsumeGridSetpoint returns the grid setpoint, in W, that a
// SELFCONSUME window holds on this system, and whether it could be
// established.
//
// The controller behaves differently per device. On a Multi RS
// (MultiRsDevice.self_consume) the window writes /Ess/AcPowerSetpoint = 0, so
// it holds the grid at zero. On VE.Bus (VebusDevice.self_consume) it clears
// the setpoint override and lets plain ESS run with the user's own grid
// setpoint, which may be anything: with -1000 W the battery exports a
// kilowatt in a window the optimiser meant to hold at zero, and the
// restriction bits do not stop it. Which device Dynamic ESS drives is told
// apart the way ReadEssMinimumSoc does: acsystem services mean Multi RS,
// /Control/ActiveSocLimit without them means VE.Bus, and both at once cannot
// be told apart.
func (c *Client) ReadSelfConsumeGridSetpoint(ctx context.Context) (float64, bool, error) {
	services, err := c.bus.ListServices(ctx, AcSystemServicePrefix)
	if err != nil {
		return 0, false, err
	}
	_, vebus, err := c.readSocLimit(ctx, DefaultSystemService, PathActiveSocLimit)
	if err != nil {
		return 0, false, err
	}
	switch {
	case len(services) > 0 && vebus:
		return 0, false, nil
	case len(services) > 0:
		return 0, true, nil
	}
	v, err := c.bus.GetValue(ctx, c.settingsService, PathEssGridSetpoint)
	if err != nil {
		if errors.Is(err, ErrUnavailable) || errors.Is(err, ErrNoSuchPath) {
			return 0, false, nil
		}
		return 0, false, err
	}
	f, ok := v.AsFloat()
	if !ok || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false, nil
	}
	return f, true, nil
}

// essFloorAgreement is how far two candidate ESS floors may differ and still
// count as the same floor.
const essFloorAgreement = 0.01

// readSocLimit reads one state of charge limit. A missing, invalid or
// out-of-range value is reported as not available, not as an error.
func (c *Client) readSocLimit(ctx context.Context, service, path string) (float64, bool, error) {
	v, err := c.bus.GetValue(ctx, service, path)
	if err != nil {
		if errors.Is(err, ErrUnavailable) || errors.Is(err, ErrNoSuchPath) {
			return 0, false, nil
		}
		return 0, false, err
	}
	f, ok := v.AsFloat()
	if !ok || math.IsNaN(f) || f < 0 || f > 100 {
		return 0, false, nil
	}
	return f, true, nil
}

// Close closes the underlying bus.
func (c *Client) Close() error { return c.bus.Close() }
