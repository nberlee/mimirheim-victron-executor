package victron

import (
	"context"
	"sort"
	"strings"
	"sync"
)

// OpKind distinguishes recorded bus operations.
type OpKind string

const (
	OpSet  OpKind = "set"
	OpGet  OpKind = "get"
	OpTree OpKind = "tree"
)

// Op is a single recorded bus operation.
type Op struct {
	Kind    OpKind
	Service string
	Path    string
	Value   Value
}

// FakeBus is an in-memory Bus for tests. It records every operation in order,
// which is what makes the write-ordering requirements testable ("mode 4 is
// written only after all slots", "mode 1 is never written").
type FakeBus struct {
	mu      sync.Mutex
	values  map[string]Value
	ops     []Op
	missing map[string]bool
	// services is every service name a value was seeded for, which is what
	// ListServices reports.
	services map[string]bool

	// SetHook, when set, is consulted before a write is stored. A non-nil
	// error makes the write fail; the operation is still recorded.
	SetHook func(service, path string, v Value) error
	// GetHook, when set, is consulted before a read. A non-nil error makes
	// that single read fail, which is how a value that is momentarily
	// unreadable is modelled.
	GetHook func(service, path string) error
	// NotWritable makes Writable report false.
	NotWritable bool
	// TreeErr makes GetTree fail, to exercise the per-path fallback.
	TreeErr error
}

// NewFakeBus returns an empty fake bus.
func NewFakeBus() *FakeBus {
	return &FakeBus{values: map[string]Value{}, missing: map[string]bool{}, services: map[string]bool{}}
}

func key(service, path string) string { return service + path }

// Seed presets a value as if the GX already had it.
func (f *FakeBus) Seed(service, path string, v Value) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.values[key(service, path)] = v
	f.services[service] = true
}

// SeedMissing marks a path as non-existent, the way a firmware that does not
// register a setting behaves. It also removes any seeded value.
func (f *FakeBus) SeedMissing(service, path string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.missing[key(service, path)] = true
	delete(f.values, key(service, path))
}

// SetValue implements Bus.
func (f *FakeBus) SetValue(_ context.Context, service, path string, v Value) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, Op{Kind: OpSet, Service: service, Path: path, Value: v})
	if f.missing[key(service, path)] {
		return ErrNoSuchPath
	}
	if f.SetHook != nil {
		if err := f.SetHook(service, path, v); err != nil {
			return err
		}
	}
	f.values[key(service, path)] = v
	return nil
}

// GetValue implements Bus.
func (f *FakeBus) GetValue(_ context.Context, service, path string) (Value, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, Op{Kind: OpGet, Service: service, Path: path})
	if f.GetHook != nil {
		if err := f.GetHook(service, path); err != nil {
			return Value{}, err
		}
	}
	if f.missing[key(service, path)] {
		return Value{}, ErrNoSuchPath
	}
	v, ok := f.values[key(service, path)]
	if !ok {
		return Value{}, ErrUnavailable
	}
	return v, nil
}

// GetTree implements Bus.
func (f *FakeBus) GetTree(_ context.Context, service, path string) (map[string]Value, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, Op{Kind: OpTree, Service: service, Path: path})
	if f.TreeErr != nil {
		return nil, f.TreeErr
	}
	prefix := strings.TrimSuffix(path, "/") + "/"
	out := map[string]Value{}
	for k, v := range f.values {
		if !strings.HasPrefix(k, service) {
			continue
		}
		p := strings.TrimPrefix(k, service)
		if strings.HasPrefix(p, prefix) {
			out[strings.TrimPrefix(p, prefix)] = v
		}
	}
	return out, nil
}

// ListServices implements Bus. It reports the services values were seeded
// for.
func (f *FakeBus) ListServices(_ context.Context, prefix string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for s := range f.services {
		if strings.HasPrefix(s, prefix) {
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out, nil
}

// Writable implements Bus.
func (f *FakeBus) Writable() bool { return !f.NotWritable }

// Close implements Bus.
func (f *FakeBus) Close() error { return nil }

// Ops returns a copy of all recorded operations, in order.
func (f *FakeBus) Ops() []Op {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Op(nil), f.ops...)
}

// Writes returns only the recorded writes, in order.
func (f *FakeBus) Writes() []Op {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Op
	for _, o := range f.ops {
		if o.Kind == OpSet {
			out = append(out, o)
		}
	}
	return out
}

// WritePaths returns the paths of the recorded writes, in order.
func (f *FakeBus) WritePaths() []string {
	var out []string
	for _, o := range f.Writes() {
		out = append(out, o.Path)
	}
	return out
}

// Value returns the currently stored value for a path.
func (f *FakeBus) Value(service, path string) (Value, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.values[key(service, path)]
	return v, ok
}

// SortedPaths returns every stored path, sorted. Handy in test failure output.
func (f *FakeBus) SortedPaths() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.values))
	for k := range f.values {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Reset clears the recorded operations but keeps the stored values.
func (f *FakeBus) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = nil
}
