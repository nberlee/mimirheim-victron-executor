package victron

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strings"
	"sync"

	"github.com/godbus/dbus/v5"
)

// busItemInterface is the Victron D-Bus interface every value on the Victron
// bus implements.
const busItemInterface = "com.victronenergy.BusItem"

const (
	methodGetValue = busItemInterface + ".GetValue"
	methodSetValue = busItemInterface + ".SetValue"
)

// DBusBus is the real Bus, talking to the Victron D-Bus.
//
// All Victron values implement com.victronenergy.BusItem with GetValue()
// returning a variant and SetValue(variant) returning an int32 completion
// code: 0 means accepted, -1 means refused (unknown type, or outside the
// min/max range localsettings registered for the setting). A refused write is
// reported as a *RejectedError, because D-Bus itself reports no error for it.
type DBusBus struct {
	mu   sync.Mutex
	conn *dbus.Conn
	// own reports whether this type owns conn and therefore may close it.
	own bool
}

// DialSystemBus connects to the D-Bus that carries the Victron services.
//
// On Venus OS this is the system bus. When DBUS_SYSTEM_BUS_ADDRESS or
// DBUS_SESSION_BUS_ADDRESS point somewhere else (a test harness, an ssh
// tunnel), godbus honours them.
func DialSystemBus() (*DBusBus, error) {
	conn, err := dbus.SystemBus()
	if err != nil {
		return nil, fmt.Errorf("connect to system d-bus: %w", err)
	}
	// dbus.SystemBus returns a shared connection; it must not be closed.
	return &DBusBus{conn: conn, own: false}, nil
}

// NewDBusBus wraps an existing connection. The connection is not closed by
// Close.
func NewDBusBus(conn *dbus.Conn) *DBusBus { return &DBusBus{conn: conn, own: false} }

// SetValue implements Bus.
func (b *DBusBus) SetValue(ctx context.Context, service, path string, v Value) error {
	variant, err := toVariant(v)
	if err != nil {
		return fmt.Errorf("%s%s: %w", service, path, err)
	}

	b.mu.Lock()
	obj := b.conn.Object(service, dbus.ObjectPath(path))
	b.mu.Unlock()

	var code int32
	call := obj.CallWithContext(ctx, methodSetValue, 0, variant)
	if call.Err != nil {
		return translateDBusError(service, path, call.Err)
	}
	if err := call.Store(&code); err != nil {
		return fmt.Errorf("%s%s: decode SetValue reply: %w", service, path, err)
	}
	if code != 0 {
		return &RejectedError{Service: service, Path: path, Value: v, Code: int64(code)}
	}
	return nil
}

// GetValue implements Bus.
func (b *DBusBus) GetValue(ctx context.Context, service, path string) (Value, error) {
	b.mu.Lock()
	obj := b.conn.Object(service, dbus.ObjectPath(path))
	b.mu.Unlock()

	var variant dbus.Variant
	call := obj.CallWithContext(ctx, methodGetValue, 0)
	if call.Err != nil {
		return Value{}, translateDBusError(service, path, call.Err)
	}
	if err := call.Store(&variant); err != nil {
		return Value{}, fmt.Errorf("%s%s: decode GetValue reply: %w", service, path, err)
	}
	v, err := fromVariant(variant)
	if err != nil {
		return Value{}, fmt.Errorf("%s%s: %w", service, path, err)
	}
	return v, nil
}

// GetTree implements Bus.
//
// A Victron group object (any non-leaf settings path) answers GetValue with a
// dictionary of every setting below it, keyed by the relative path.
func (b *DBusBus) GetTree(ctx context.Context, service, path string) (map[string]Value, error) {
	b.mu.Lock()
	obj := b.conn.Object(service, dbus.ObjectPath(path))
	b.mu.Unlock()

	var variant dbus.Variant
	call := obj.CallWithContext(ctx, methodGetValue, 0)
	if call.Err != nil {
		return nil, translateDBusError(service, path, call.Err)
	}
	if err := call.Store(&variant); err != nil {
		return nil, fmt.Errorf("%s%s: decode GetValue reply: %w", service, path, err)
	}
	dict, ok := variantAsDict(variant)
	if !ok {
		return nil, fmt.Errorf("%s%s: GetValue did not return a dictionary (got %s)", service, path, variant.Signature())
	}
	out := make(map[string]Value, len(dict))
	for k, raw := range dict {
		v, err := fromVariant(raw)
		if err != nil {
			// Individual invalid values are simply absent from the map.
			continue
		}
		out[strings.TrimPrefix(k, "/")] = v
	}
	return out, nil
}

// ListServices implements Bus.
func (b *DBusBus) ListServices(ctx context.Context, prefix string) ([]string, error) {
	b.mu.Lock()
	obj := b.conn.BusObject()
	b.mu.Unlock()

	var names []string
	if err := obj.CallWithContext(ctx, "org.freedesktop.DBus.ListNames", 0).Store(&names); err != nil {
		return nil, fmt.Errorf("list d-bus services: %w", err)
	}
	out := make([]string, 0, len(names))
	for _, n := range names {
		if strings.HasPrefix(n, prefix) {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out, nil
}

// Writable implements Bus.
func (b *DBusBus) Writable() bool { return true }

// Close implements Bus.
func (b *DBusBus) Close() error {
	if !b.own {
		return nil
	}
	return b.conn.Close()
}

// toVariant converts a Value into the D-Bus variant to send.
//
// localsettings converts whatever it receives to the type the setting was
// registered with, so the mapping only has to be lossless: integers are sent
// as int32 (int64 above the int32 range, matching localsettings' own
// behaviour) and floats as doubles.
func toVariant(v Value) (dbus.Variant, error) {
	switch v.Kind() {
	case KindInt:
		i, _ := v.AsInt()
		if i > math.MaxInt32 || i < math.MinInt32 {
			return dbus.MakeVariant(i), nil
		}
		return dbus.MakeVariant(int32(i)), nil
	case KindFloat:
		f, _ := v.AsFloat()
		return dbus.MakeVariant(f), nil
	case KindString:
		s, _ := v.AsString()
		return dbus.MakeVariant(s), nil
	default:
		return dbus.Variant{}, errors.New("refusing to write an invalid value")
	}
}

// fromVariant converts a received variant into a Value.
//
// Victron encodes "no valid value" as an empty array variant. That must never
// be read as a zero number: for the battery SOC it would mean "0%".
func fromVariant(variant dbus.Variant) (Value, error) {
	inner := variant.Value()
	// Unwrap nested variants (velib sometimes wraps values twice).
	for {
		nested, ok := inner.(dbus.Variant)
		if !ok {
			break
		}
		inner = nested.Value()
	}
	if inner == nil {
		return Value{}, ErrUnavailable
	}
	switch x := inner.(type) {
	case bool:
		if x {
			return Int(1), nil
		}
		return Int(0), nil
	case uint8:
		return Int(int64(x)), nil
	case int16:
		return Int(int64(x)), nil
	case uint16:
		return Int(int64(x)), nil
	case int32:
		return Int(int64(x)), nil
	case uint32:
		return Int(int64(x)), nil
	case int64:
		return Int(x), nil
	case uint64:
		return Int(int64(x)), nil
	case float64:
		return Float(x), nil
	case string:
		return String(x), nil
	}
	rv := reflect.ValueOf(inner)
	if rv.Kind() == reflect.Slice && rv.Len() == 0 {
		// The Victron "invalid value" encoding.
		return Value{}, ErrUnavailable
	}
	return Value{}, fmt.Errorf("unsupported d-bus value of type %T", inner)
}

// variantAsDict extracts a map[string]dbus.Variant from a variant.
func variantAsDict(variant dbus.Variant) (map[string]dbus.Variant, bool) {
	inner := variant.Value()
	for {
		nested, ok := inner.(dbus.Variant)
		if !ok {
			break
		}
		inner = nested.Value()
	}
	switch m := inner.(type) {
	case map[string]dbus.Variant:
		return m, true
	case map[string]interface{}:
		out := make(map[string]dbus.Variant, len(m))
		for k, v := range m {
			out[k] = dbus.MakeVariant(v)
		}
		return out, true
	}
	return nil, false
}

// translateDBusError maps the D-Bus errors that mean "this path is not there"
// onto ErrNoSuchPath, so callers can tell a missing setting (venus-dynamicess
// has never run) from a transport problem.
func translateDBusError(service, path string, err error) error {
	var dErr dbus.Error
	if errors.As(err, &dErr) {
		switch dErr.Name {
		case "org.freedesktop.DBus.Error.UnknownObject",
			"org.freedesktop.DBus.Error.UnknownMethod",
			"org.freedesktop.DBus.Error.UnknownInterface",
			"org.freedesktop.DBus.Error.ServiceUnknown",
			"org.freedesktop.DBus.Error.NameHasNoOwner":
			return fmt.Errorf("%w: %s%s: %s", ErrNoSuchPath, service, path, dErr.Name)
		}
	}
	return fmt.Errorf("%s%s: %w", service, path, err)
}
