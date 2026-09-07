package victron

import (
	"fmt"
	"math"
)

// Kind is the concrete D-Bus type a Victron setting expects.
//
// The type matters: localsettings stores a setting with the type it was
// registered with and rejects (or silently coerces) a variant of another type.
// venus-dynamicess registers, per schedule slot, Start and Duration as
// integers, TargetSoc as a double, Soc/AllowGridFeedIn/Restrictions/Strategy/
// Flags as integers and ToEVBattery as a string.
type Kind int

const (
	// KindInvalid is the zero Value: no value at all.
	KindInvalid Kind = iota
	KindInt
	KindFloat
	KindString
)

// Value is a typed Victron setting value. It is deliberately a small tagged
// union instead of `any` so that a wrong D-Bus type cannot slip through
// unnoticed and so that values are comparable for change detection.
type Value struct {
	kind Kind
	i    int64
	f    float64
	s    string
}

// Int returns an integer Value (written as a D-Bus int32).
func Int(v int64) Value { return Value{kind: KindInt, i: v} }

// Float returns a floating point Value (written as a D-Bus double).
func Float(v float64) Value { return Value{kind: KindFloat, f: v} }

// String returns a text Value.
func String(v string) Value { return Value{kind: KindString, s: v} }

// Bool returns an integer Value of 0 or 1, the encoding Victron uses for
// boolean settings such as AllowGridFeedIn.
func Bool(v bool) Value {
	if v {
		return Int(1)
	}
	return Int(0)
}

// Kind reports the concrete type of the value.
func (v Value) Kind() Kind { return v.kind }

// Valid reports whether the value holds anything. An invalid Value is what a
// reader returns for a Victron path whose value is unavailable: velib encodes
// "invalid" as an empty array variant, which must never be read as 0.
func (v Value) Valid() bool { return v.kind != KindInvalid }

// AsInt returns the value as an int64. Floats are rounded.
func (v Value) AsInt() (int64, bool) {
	switch v.kind {
	case KindInt:
		return v.i, true
	case KindFloat:
		return int64(math.Round(v.f)), true
	default:
		return 0, false
	}
}

// AsFloat returns the value as a float64.
func (v Value) AsFloat() (float64, bool) {
	switch v.kind {
	case KindInt:
		return float64(v.i), true
	case KindFloat:
		return v.f, true
	default:
		return 0, false
	}
}

// AsString returns the value as a string.
func (v Value) AsString() (string, bool) {
	if v.kind == KindString {
		return v.s, true
	}
	return "", false
}

// Equal reports whether two values are of the same kind and numerically equal.
// It is used to skip writes that would not change anything, which matters
// because localsettings persists every write to the GX flash.
func (v Value) Equal(o Value) bool {
	if v.kind != o.kind {
		return false
	}
	switch v.kind {
	case KindInt:
		return v.i == o.i
	case KindFloat:
		return v.f == o.f
	case KindString:
		return v.s == o.s
	default:
		return true
	}
}

// String implements fmt.Stringer for logging.
func (v Value) String() string {
	switch v.kind {
	case KindInt:
		return fmt.Sprintf("%d", v.i)
	case KindFloat:
		return fmt.Sprintf("%g", v.f)
	case KindString:
		return fmt.Sprintf("%q", v.s)
	default:
		return "<invalid>"
	}
}
