package victron

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// seedRegisteredSettings fills the fake bus with the settings
// venus-dynamicess registers, at their default values.
func seedRegisteredSettings(f *FakeBus, service string, slots int) {
	f.Seed(service, PathMode, Int(0))
	f.Seed(service, PathBatteryCapacity, Float(0))
	f.Seed(service, PathSystemEfficiency, Float(85))
	for i := 0; i < slots; i++ {
		f.Seed(service, SlotPath(i, FieldStart), Int(0))
		f.Seed(service, SlotPath(i, FieldDuration), Int(0))
		f.Seed(service, SlotPath(i, FieldTargetSoc), Float(0))
		f.Seed(service, SlotPath(i, FieldSoc), Int(0))
		f.Seed(service, SlotPath(i, FieldAllowGridFeedIn), Int(0))
		f.Seed(service, SlotPath(i, FieldRestrictions), Int(0))
		f.Seed(service, SlotPath(i, FieldStrategy), Int(0))
		f.Seed(service, SlotPath(i, FieldFlags), Int(0))
		f.Seed(service, SlotPath(i, FieldToEVBattery), String(EmptyToEVBattery))
	}
}

func twoSlots() []Slot {
	start := time.Date(2026, 9, 7, 12, 0, 0, 0, time.UTC)
	return []Slot{
		{Start: start, Duration: 30 * time.Minute, TargetSoc: 55.5, Strategy: StrategyTargetSoc,
			Restrictions: RestrictBatToGrid, AllowGridFeedIn: true},
		{Start: start.Add(30 * time.Minute), Duration: 45 * time.Minute, TargetSoc: 70,
			Strategy: StrategyTargetSoc, Restrictions: RestrictBatToGrid},
	}
}

func TestApplyWritesSlotsBeforeMode(t *testing.T) {
	f := NewFakeBus()
	seedRegisteredSettings(f, DefaultSettingsService, MaxSlots)
	c := NewClient(f, "", "", "")

	res, err := c.Apply(context.Background(), ApplyInput{
		Slots:                   twoSlots(),
		BatteryCapacityKWh:      32,
		SystemEfficiencyPercent: 92,
		SetLocalMode:            true,
		MaxSlots:                MaxSlots,
	}, testLogger())
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if res.SlotsWritten != 2 {
		t.Errorf("slots written = %d, want 2", res.SlotsWritten)
	}
	if !res.ModeWritten || res.ModeAfter != ModeLocal {
		t.Errorf("mode written = %t, mode after = %d", res.ModeWritten, res.ModeAfter)
	}
	if !res.Verified {
		t.Error("a live bus must be verified by reading back")
	}

	paths := f.WritePaths()
	modeIdx := -1
	lastSlotIdx := -1
	for i, p := range paths {
		if p == PathMode {
			modeIdx = i
		}
		if strings.HasPrefix(p, "/Settings/DynamicEss/Schedule/") {
			lastSlotIdx = i
		}
	}
	if modeIdx < 0 {
		t.Fatal("the mode was never written")
	}
	if lastSlotIdx > modeIdx {
		t.Errorf("a slot was written after the mode (slot at %d, mode at %d)", lastSlotIdx, modeIdx)
	}

	// Mode 4 and nothing else.
	for _, op := range f.Writes() {
		if op.Path != PathMode {
			continue
		}
		v, _ := op.Value.AsInt()
		if v != int64(ModeLocal) {
			t.Errorf("mode written as %d, want 4", v)
		}
	}
}

func TestApplyNeverWritesVRMModes(t *testing.T) {
	f := NewFakeBus()
	seedRegisteredSettings(f, DefaultSettingsService, MaxSlots)
	c := NewClient(f, "", "", "")

	for _, m := range []Mode{ModeAuto, ModeBuy, ModeSell} {
		if err := c.WriteMode(context.Background(), m); err == nil {
			t.Errorf("WriteMode(%d) must be refused", int(m))
		}
	}
	for _, op := range f.Writes() {
		if op.Path == PathMode {
			t.Fatalf("a refused mode write reached the bus: %v", op)
		}
	}
}

func TestApplyClearsUnusedSlots(t *testing.T) {
	f := NewFakeBus()
	seedRegisteredSettings(f, DefaultSettingsService, MaxSlots)
	// Slot 5 is left over from a previous run, including an EV instruction.
	f.Seed(DefaultSettingsService, SlotPath(5, FieldStart), Int(1000))
	f.Seed(DefaultSettingsService, SlotPath(5, FieldDuration), Int(900))
	f.Seed(DefaultSettingsService, SlotPath(5, FieldTargetSoc), Float(80))
	f.Seed(DefaultSettingsService, SlotPath(5, FieldToEVBattery), String(`{"ev_charger":5000}`))

	c := NewClient(f, "", "", "")
	if _, err := c.Apply(context.Background(), ApplyInput{
		Slots:              twoSlots(),
		BatteryCapacityKWh: 32,
		MaxSlots:           MaxSlots,
	}, testLogger()); err != nil {
		t.Fatalf("apply: %v", err)
	}

	if v, _ := f.Value(DefaultSettingsService, SlotPath(5, FieldDuration)); v.String() != "0" {
		t.Errorf("slot 5 duration = %s, want 0", v)
	}
	if v, _ := f.Value(DefaultSettingsService, SlotPath(5, FieldStart)); v.String() != "0" {
		t.Errorf("slot 5 start = %s, want 0", v)
	}
	if v, _ := f.Value(DefaultSettingsService, SlotPath(5, FieldToEVBattery)); v.String() != `"{}"` {
		t.Errorf("slot 5 ToEVBattery = %s, want an empty object: a reused slot must not replay an old EV instruction", v)
	}
}

func TestApplySkipsToEVBatteryWhenTheFirmwareHasNoSuchPath(t *testing.T) {
	// Venus OS v3.80 does not register ToEVBattery. Writing a path the
	// settings service does not have would fail the whole apply.
	f := NewFakeBus()
	seedRegisteredSettings(f, DefaultSettingsService, MaxSlots)
	for i := 0; i < MaxSlots; i++ {
		f.SeedMissing(DefaultSettingsService, SlotPath(i, FieldToEVBattery))
	}
	c := NewClient(f, "", "", "")

	res, err := c.Apply(context.Background(), ApplyInput{
		Slots:              twoSlots(),
		BatteryCapacityKWh: 32,
		SetLocalMode:       true,
		MaxSlots:           MaxSlots,
	}, testLogger())
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !res.ModeWritten {
		t.Error("the apply should have completed and enabled local mode")
	}
	for _, op := range f.Writes() {
		if strings.HasSuffix(op.Path, "/"+FieldToEVBattery) {
			t.Errorf("wrote %s although the firmware does not register it", op.Path)
		}
	}
}

func TestApplyDeactivatesBeforeChangingAnActiveSlot(t *testing.T) {
	f := NewFakeBus()
	seedRegisteredSettings(f, DefaultSettingsService, MaxSlots)
	// Slot 0 currently holds an active window.
	f.Seed(DefaultSettingsService, SlotPath(0, FieldStart), Int(1000))
	f.Seed(DefaultSettingsService, SlotPath(0, FieldDuration), Int(1800))
	f.Seed(DefaultSettingsService, SlotPath(0, FieldTargetSoc), Float(20))

	c := NewClient(f, "", "", "")
	if _, err := c.Apply(context.Background(), ApplyInput{
		Slots:              twoSlots(),
		BatteryCapacityKWh: 32,
		MaxSlots:           MaxSlots,
	}, testLogger()); err != nil {
		t.Fatalf("apply: %v", err)
	}

	var seq []string
	for _, op := range f.Writes() {
		if strings.HasPrefix(op.Path, SlotPath(0, "")) {
			seq = append(seq, op.Path+"="+op.Value.String())
		}
	}
	if len(seq) == 0 {
		t.Fatal("slot 0 was not written")
	}
	if seq[0] != SlotPath(0, FieldDuration)+"=0" {
		t.Errorf("first write to slot 0 = %s, want the duration set to 0 so the window is inactive while it changes", seq[0])
	}
	if last := seq[len(seq)-1]; last != SlotPath(0, FieldDuration)+"=1800" {
		t.Errorf("last write to slot 0 = %s, want the duration written last", last)
	}
}

func TestApplySkipsUnchangedSlots(t *testing.T) {
	f := NewFakeBus()
	seedRegisteredSettings(f, DefaultSettingsService, MaxSlots)
	c := NewClient(f, "", "", "")
	in := ApplyInput{Slots: twoSlots(), BatteryCapacityKWh: 32, SetLocalMode: true, MaxSlots: MaxSlots}

	if _, err := c.Apply(context.Background(), in, testLogger()); err != nil {
		t.Fatalf("first apply: %v", err)
	}
	f.Reset()
	res, err := c.Apply(context.Background(), in, testLogger())
	if err != nil {
		t.Fatalf("second apply: %v", err)
	}
	if n := len(f.Writes()); n != 0 {
		t.Errorf("the second apply made %d writes, want none: %v", n, f.WritePaths())
	}
	if res.SlotsSkipped != MaxSlots {
		t.Errorf("slots skipped = %d, want %d", res.SlotsSkipped, MaxSlots)
	}
	if res.ModeWritten {
		t.Error("the mode is already local, so it must not be written again")
	}
}

func TestApplyRefusesVRMControlledSystem(t *testing.T) {
	f := NewFakeBus()
	seedRegisteredSettings(f, DefaultSettingsService, MaxSlots)
	f.Seed(DefaultSettingsService, PathMode, Int(int64(ModeAuto)))
	c := NewClient(f, "", "", "")

	_, err := c.Apply(context.Background(), ApplyInput{Slots: twoSlots(), BatteryCapacityKWh: 32, MaxSlots: MaxSlots}, testLogger())
	if !errors.Is(err, ErrVRMModeActive) {
		t.Fatalf("error = %v, want ErrVRMModeActive", err)
	}
	if n := len(f.Writes()); n != 0 {
		t.Errorf("nothing may be written while VRM owns the schedule, got %d writes", n)
	}

	// With the opt-in the takeover is allowed.
	res, err := c.Apply(context.Background(), ApplyInput{
		Slots: twoSlots(), BatteryCapacityKWh: 32, SetLocalMode: true,
		TakeOverVRMMode: true, MaxSlots: MaxSlots,
	}, testLogger())
	if err != nil {
		t.Fatalf("apply with take over: %v", err)
	}
	if !res.ModeWritten {
		t.Error("the mode should have been switched to local")
	}
}

func TestApplyStopsBeforeModeWhenAWriteFails(t *testing.T) {
	f := NewFakeBus()
	seedRegisteredSettings(f, DefaultSettingsService, MaxSlots)
	f.SetHook = func(_, path string, _ Value) error {
		if path == SlotPath(1, FieldTargetSoc) {
			return &RejectedError{Path: path, Code: -1}
		}
		return nil
	}
	c := NewClient(f, "", "", "")

	_, err := c.Apply(context.Background(), ApplyInput{
		Slots: twoSlots(), BatteryCapacityKWh: 32, SetLocalMode: true, MaxSlots: MaxSlots,
	}, testLogger())
	if err == nil {
		t.Fatal("a rejected write must fail the apply")
	}
	for _, op := range f.Writes() {
		if op.Path == PathMode {
			t.Fatal("the mode must not be written after a failed slot write")
		}
	}
	// The half-written slot must be left inactive.
	if v, _ := f.Value(DefaultSettingsService, SlotPath(1, FieldDuration)); v.String() != "0" {
		t.Errorf("slot 1 duration = %s, want 0 so venus-dynamicess ignores the half-written window", v)
	}
}

func TestApplyRejectsBadInput(t *testing.T) {
	f := NewFakeBus()
	seedRegisteredSettings(f, DefaultSettingsService, MaxSlots)
	c := NewClient(f, "", "", "")
	start := time.Date(2026, 9, 7, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name string
		in   ApplyInput
	}{
		{"zero target soc", ApplyInput{Slots: []Slot{{Start: start, Duration: time.Hour, TargetSoc: 0}}, BatteryCapacityKWh: 32}},
		{"overlapping slots", ApplyInput{Slots: []Slot{
			{Start: start, Duration: time.Hour, TargetSoc: 50},
			{Start: start.Add(30 * time.Minute), Duration: time.Hour, TargetSoc: 60},
		}, BatteryCapacityKWh: 32}},
		{"efficiency out of range", ApplyInput{Slots: twoSlots(), BatteryCapacityKWh: 32, SystemEfficiencyPercent: 0.92}},
		{"capacity out of range", ApplyInput{Slots: twoSlots(), BatteryCapacityKWh: 20000}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := c.Apply(context.Background(), tc.in, testLogger()); err == nil {
				t.Fatal("want an error")
			}
		})
	}
}

func TestDryRunBusWritesNothing(t *testing.T) {
	f := NewFakeBus()
	seedRegisteredSettings(f, DefaultSettingsService, MaxSlots)
	f.Seed(DefaultSystemService, DefaultActualSocPath, Float(41.5))

	dry := NewDryRunBus(f, testLogger())
	c := NewClient(dry, "", "", "")
	if c.Live() {
		t.Error("a dry-run client must not report itself as live")
	}

	res, err := c.Apply(context.Background(), ApplyInput{
		Slots: twoSlots(), BatteryCapacityKWh: 32, SetLocalMode: true, MaxSlots: MaxSlots,
	}, testLogger())
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !res.DryRun {
		t.Error("the result must be marked as a dry run")
	}
	if res.Verified {
		t.Error("nothing was written, so nothing can be verified")
	}
	if n := len(f.Writes()); n != 0 {
		t.Errorf("the dry-run bus made %d writes on the underlying bus", n)
	}
	// Reads still work, so a dry run on a GX sees the real state.
	if soc, ok, err := c.ReadActualSoc(context.Background()); err != nil || !ok || soc != 41.5 {
		t.Errorf("actual soc = %v, %t, %v; want 41.5", soc, ok, err)
	}
}

func TestReadActualSocUnavailableIsNotZero(t *testing.T) {
	f := NewFakeBus()
	c := NewClient(f, "", "", "")
	soc, ok, err := c.ReadActualSoc(context.Background())
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if ok {
		t.Errorf("soc reported as available (%v) although the path has no value", soc)
	}
}

func TestDisableDynamicEss(t *testing.T) {
	f := NewFakeBus()
	seedRegisteredSettings(f, DefaultSettingsService, 1)
	f.Seed(DefaultSettingsService, PathMode, Int(int64(ModeLocal)))
	c := NewClient(f, "", "", "")

	changed, err := c.DisableDynamicEss(context.Background(), DisableOptions{})
	if err != nil || !changed {
		t.Fatalf("disable: changed=%t err=%v", changed, err)
	}
	if v, _ := f.Value(DefaultSettingsService, PathMode); v.String() != "0" {
		t.Errorf("mode = %s, want 0", v)
	}
	// Idempotent.
	changed, err = c.DisableDynamicEss(context.Background(), DisableOptions{})
	if err != nil || changed {
		t.Fatalf("second disable: changed=%t err=%v", changed, err)
	}

	// A VRM-controlled system is left alone.
	f.Seed(DefaultSettingsService, PathMode, Int(int64(ModeAuto)))
	if _, err := c.DisableDynamicEss(context.Background(), DisableOptions{}); !errors.Is(err, ErrVRMModeActive) {
		t.Fatalf("error = %v, want ErrVRMModeActive", err)
	}
	// With the force flag, which only the partial-write fail-safe uses, it
	// is switched off anyway.
	if changed, err := c.DisableDynamicEss(context.Background(), DisableOptions{OverrideVRM: true}); err != nil || !changed {
		t.Fatalf("forced disable: changed=%t err=%v", changed, err)
	}
	if v, _ := f.Value(DefaultSettingsService, PathMode); v.String() != "0" {
		t.Errorf("mode = %s, want 0", v)
	}
}

func TestSlotSettingsUseTheUpstreamTypes(t *testing.T) {
	s := twoSlots()[0]
	byPath := map[string]Value{}
	for _, set := range s.Settings(0) {
		byPath[set.Path] = set.Value
	}
	for _, set := range s.OptionalSettings(0) {
		byPath[set.Path] = set.Value
	}
	byPath[s.StartSetting(0).Path] = s.StartSetting(0).Value
	byPath[s.DurationSetting(0).Path] = s.DurationSetting(0).Value

	want := map[string]Kind{
		SlotPath(0, FieldStart):           KindInt,
		SlotPath(0, FieldDuration):        KindInt,
		SlotPath(0, FieldTargetSoc):       KindFloat,
		SlotPath(0, FieldSoc):             KindInt,
		SlotPath(0, FieldAllowGridFeedIn): KindInt,
		SlotPath(0, FieldRestrictions):    KindInt,
		SlotPath(0, FieldStrategy):        KindInt,
		SlotPath(0, FieldFlags):           KindInt,
		SlotPath(0, FieldToEVBattery):     KindString,
	}
	for path, kind := range want {
		v, ok := byPath[path]
		if !ok {
			t.Errorf("%s is never written", path)
			continue
		}
		if v.Kind() != kind {
			t.Errorf("%s has kind %v, want %v", path, v.Kind(), kind)
		}
	}
	// The legacy integer /Soc must agree with the float target.
	if v, _ := byPath[SlotPath(0, FieldSoc)].AsInt(); v != 56 {
		t.Errorf("/Soc = %d, want 56 (rounded from 55.5)", v)
	}
}

func TestApplyClearsSlotsAboveTheConfiguredLimit(t *testing.T) {
	f := NewFakeBus()
	seedRegisteredSettings(f, DefaultSettingsService, MaxSlots)
	// Slot 40 is an active window from a run that managed more slots.
	f.Seed(DefaultSettingsService, SlotPath(40, FieldStart), Int(1000))
	f.Seed(DefaultSettingsService, SlotPath(40, FieldDuration), Int(900))
	f.Seed(DefaultSettingsService, SlotPath(40, FieldTargetSoc), Float(80))

	c := NewClient(f, "", "", "")
	if _, err := c.Apply(context.Background(), ApplyInput{
		Slots:              twoSlots(),
		BatteryCapacityKWh: 32,
		MaxSlots:           4, // only four windows may be written
	}, testLogger()); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if v, _ := f.Value(DefaultSettingsService, SlotPath(40, FieldDuration)); v.String() != "0" {
		t.Errorf("slot 40 duration = %s, want 0: a window above the limit would still be executed", v)
	}
}

func TestApplyFallsBackWhenTheGroupReadIsNotSupported(t *testing.T) {
	f := NewFakeBus()
	seedRegisteredSettings(f, DefaultSettingsService, MaxSlots)
	// Firmware without a group object: GetValue on /Settings/DynamicEss
	// answers with an unknown-object error, while the leaves are fine.
	f.TreeErr = ErrNoSuchPath
	c := NewClient(f, "", "", "")

	res, err := c.Apply(context.Background(), ApplyInput{
		Slots:              twoSlots(),
		BatteryCapacityKWh: 32,
		SetLocalMode:       true,
		MaxSlots:           MaxSlots,
	}, testLogger())
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if res.SlotsWritten != 2 {
		t.Errorf("slots written = %d, want 2", res.SlotsWritten)
	}
	// The unchanged slots were still recognised as unchanged, so the fallback
	// really did read the current values.
	if res.SlotsSkipped == 0 {
		t.Error("no slot was skipped, so the per-path fallback did not read anything")
	}
}

func TestApplyFailsClearlyWhenTheSettingsAreAbsent(t *testing.T) {
	f := NewFakeBus()
	f.TreeErr = ErrNoSuchPath
	f.SeedMissing(DefaultSettingsService, PathMode)
	c := NewClient(f, "", "", "")

	_, err := c.Apply(context.Background(), ApplyInput{
		Slots: twoSlots(), BatteryCapacityKWh: 32, MaxSlots: MaxSlots,
	}, testLogger())
	if err == nil || !strings.Contains(err.Error(), "Dynamic ESS") {
		t.Fatalf("error = %v, want a hint that the firmware has no Dynamic ESS settings", err)
	}
}

func TestApplyWritesTheBatteryPowerLimits(t *testing.T) {
	f := NewFakeBus()
	seedRegisteredSettings(f, DefaultSettingsService, MaxSlots)
	// The registered default is -1, which venus-dynamicess feeds straight
	// into min(chargerate, limit * 1000 * efficiency).
	f.Seed(DefaultSettingsService, PathBatteryChargeLimit, Float(-1))
	f.Seed(DefaultSettingsService, PathBatteryDischargeLimit, Float(-1))
	c := NewClient(f, "", "", "")

	if _, err := c.Apply(context.Background(), ApplyInput{
		Slots:                   twoSlots(),
		BatteryCapacityKWh:      32,
		BatteryChargeLimitKW:    15,
		BatteryDischargeLimitKW: 12.5,
		MaxSlots:                MaxSlots,
	}, testLogger()); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if v, _ := f.Value(DefaultSettingsService, PathBatteryChargeLimit); v.String() != "15" {
		t.Errorf("charge limit = %s, want 15", v)
	}
	if v, _ := f.Value(DefaultSettingsService, PathBatteryDischargeLimit); v.String() != "12.5" {
		t.Errorf("discharge limit = %s, want 12.5", v)
	}
}

func TestApplyTakeoverSwitchesDynamicEssOffFirst(t *testing.T) {
	f := NewFakeBus()
	seedRegisteredSettings(f, DefaultSettingsService, MaxSlots)
	f.Seed(DefaultSettingsService, PathMode, Int(int64(ModeAuto)))
	c := NewClient(f, "", "", "")

	res, err := c.Apply(context.Background(), ApplyInput{
		Slots:              twoSlots(),
		BatteryCapacityKWh: 32,
		SetLocalMode:       true,
		TakeOverVRMMode:    true,
		MaxSlots:           MaxSlots,
	}, testLogger())
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if res.ModeAfter != ModeLocal {
		t.Errorf("mode after = %d, want 4", int(res.ModeAfter))
	}

	// The VRM mode must be switched off before the first slot is touched,
	// otherwise the cloud and this executor both own the slots for the
	// duration of the write burst.
	var modeWrites []string
	firstSlot := -1
	for i, op := range f.Writes() {
		if op.Path == PathMode {
			modeWrites = append(modeWrites, op.Value.String())
		}
		if firstSlot < 0 && strings.HasPrefix(op.Path, "/Settings/DynamicEss/Schedule/") {
			firstSlot = i
		}
	}
	if len(modeWrites) != 2 || modeWrites[0] != "0" || modeWrites[1] != "4" {
		t.Fatalf("mode writes = %v, want off then local", modeWrites)
	}
	for i, op := range f.Writes() {
		if op.Path == PathMode && op.Value.String() == "0" && i > firstSlot {
			t.Error("Dynamic ESS was switched off after the slots were already being rewritten")
		}
	}
}

func TestApplyFallbackReadsTheBatteryLimits(t *testing.T) {
	// The per-path fallback has to cover every setting that is written, or
	// the read-back reports a missing value, the apply fails, and the
	// compatibility path turns into a Dynamic ESS outage.
	f := NewFakeBus()
	seedRegisteredSettings(f, DefaultSettingsService, MaxSlots)
	f.Seed(DefaultSettingsService, PathBatteryChargeLimit, Float(-1))
	f.Seed(DefaultSettingsService, PathBatteryDischargeLimit, Float(-1))
	f.TreeErr = ErrNoSuchPath
	c := NewClient(f, "", "", "")

	res, err := c.Apply(context.Background(), ApplyInput{
		Slots:                   twoSlots(),
		BatteryCapacityKWh:      32,
		SystemEfficiencyPercent: 92,
		BatteryChargeLimitKW:    15,
		BatteryDischargeLimitKW: 12.5,
		SetLocalMode:            true,
		MaxSlots:                MaxSlots,
	}, testLogger())
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !res.ModeWritten || res.ModeAfter != ModeLocal {
		t.Errorf("mode written = %t, after = %d; want local mode enabled", res.ModeWritten, int(res.ModeAfter))
	}
	if !res.Verified {
		t.Error("the read-back should have verified the limits through the fallback")
	}
}

func TestApplyToleratesAnOptionalFieldDisappearing(t *testing.T) {
	// The group read says ToEVBattery is there, but the write is refused
	// because the path is not. That must not fail the apply.
	f := NewFakeBus()
	seedRegisteredSettings(f, DefaultSettingsService, MaxSlots)
	f.SetHook = func(_, path string, _ Value) error {
		if strings.HasSuffix(path, "/"+FieldToEVBattery) {
			return ErrNoSuchPath
		}
		return nil
	}
	c := NewClient(f, "", "", "")

	res, err := c.Apply(context.Background(), ApplyInput{
		Slots:              twoSlots(),
		BatteryCapacityKWh: 32,
		SetLocalMode:       true,
		MaxSlots:           MaxSlots,
	}, testLogger())
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !res.ModeWritten {
		t.Error("the apply should have completed")
	}
}

func TestApplyRefusesToWriteWithAnUnknownMode(t *testing.T) {
	// Without knowing the mode there is no way to tell whether VRM owns the
	// schedule, so a live apply must not touch anything.
	f := NewFakeBus()
	seedRegisteredSettings(f, DefaultSettingsService, MaxSlots)
	f.SeedMissing(DefaultSettingsService, PathMode)
	c := NewClient(f, "", "", "")

	_, err := c.Apply(context.Background(), ApplyInput{
		Slots: twoSlots(), BatteryCapacityKWh: 32, MaxSlots: MaxSlots,
	}, testLogger())
	if err == nil || !strings.Contains(err.Error(), "unknown whether VRM owns") {
		t.Fatalf("error = %v, want a refusal because the mode is unreadable", err)
	}
	if n := len(f.Writes()); n != 0 {
		t.Errorf("made %d writes with the mode unknown", n)
	}
}

func TestApplyRecoversTheModeFromTheGroupRead(t *testing.T) {
	// The individual Mode path is unreadable but the group read has it. The
	// ownership guard must use that rather than fail.
	f := NewFakeBus()
	seedRegisteredSettings(f, DefaultSettingsService, MaxSlots)
	f.GetHook = func(_, path string) error {
		if path == PathMode {
			return ErrUnavailable
		}
		return nil
	}
	f.Seed(DefaultSettingsService, PathMode, Int(int64(ModeAuto)))
	c := NewClient(f, "", "", "")

	_, err := c.Apply(context.Background(), ApplyInput{
		Slots: twoSlots(), BatteryCapacityKWh: 32, MaxSlots: MaxSlots,
	}, testLogger())
	if !errors.Is(err, ErrVRMModeActive) {
		t.Fatalf("error = %v, want the VRM guard to fire on the recovered mode", err)
	}
}

func TestDisableRefusesWithAnUnknownMode(t *testing.T) {
	f := NewFakeBus()
	f.SeedMissing(DefaultSettingsService, PathMode)
	c := NewClient(f, "", "", "")

	if _, err := c.DisableDynamicEss(context.Background(), DisableOptions{}); err == nil {
		t.Fatal("switching off a Dynamic ESS whose owner is unknown must be refused")
	}
	// Not even a takeover authorisation licences acting on a mode nobody can
	// read: OverrideVRM is about a mode that positively reads as VRM.
	if _, err := c.DisableDynamicEss(context.Background(), DisableOptions{OverrideVRM: true}); err == nil {
		t.Fatal("an unreadable mode must be refused whatever the options say")
	}
}

func TestDisableRecoversTheModeFromTheGroup(t *testing.T) {
	// The individual Mode path cannot be read but the group still has it, so
	// the fail-safe must act on that rather than refuse.
	f := NewFakeBus()
	seedRegisteredSettings(f, DefaultSettingsService, 1)
	f.Seed(DefaultSettingsService, PathMode, Int(int64(ModeLocal)))
	f.GetHook = func(_, path string) error {
		if path == PathMode {
			return ErrUnavailable
		}
		return nil
	}
	c := NewClient(f, "", "", "")

	changed, err := c.DisableDynamicEss(context.Background(), DisableOptions{})
	if err != nil || !changed {
		t.Fatalf("disable: changed=%t err=%v", changed, err)
	}
	if v, _ := f.Value(DefaultSettingsService, PathMode); v.String() != "0" {
		t.Errorf("mode = %s, want 0", v)
	}
}

func TestOverrideVRMDoesNotLicenceActingOnAnUnknownMode(t *testing.T) {
	// OverrideVRM is about a mode that positively reads as VRM. It cannot
	// stand in for knowing what the mode is.
	f := NewFakeBus()
	seedRegisteredSettings(f, DefaultSettingsService, 1)
	// The path exists and is writable, but cannot be read right now.
	f.GetHook = func(_, path string) error {
		if path == PathMode {
			return ErrUnavailable
		}
		return nil
	}
	f.TreeErr = ErrNoSuchPath
	c := NewClient(f, "", "", "")

	if _, err := c.DisableDynamicEss(context.Background(), DisableOptions{OverrideVRM: true}); err == nil {
		t.Fatal("with the mode unknown, nothing may be written")
	}
	if w := f.Writes(); len(w) != 0 {
		t.Errorf("writes = %v, want none", w)
	}
}

func TestModeReadReportsTransportFailures(t *testing.T) {
	// A broken bus must not look like "the mode is unknown"; it is an error.
	f := NewFakeBus()
	seedRegisteredSettings(f, DefaultSettingsService, MaxSlots)
	f.GetHook = func(_, path string) error {
		if path == PathMode {
			return ErrUnavailable
		}
		return nil
	}
	f.TreeErr = errors.New("connection reset")
	c := NewClient(f, "", "", "")

	if _, err := c.DisableDynamicEss(context.Background(), DisableOptions{}); err == nil {
		t.Fatal("a transport failure must be reported, not swallowed as an unknown mode")
	}
	_, err := c.Apply(context.Background(), ApplyInput{
		Slots: twoSlots(), BatteryCapacityKWh: 32, MaxSlots: MaxSlots,
	}, testLogger())
	if err == nil || !strings.Contains(err.Error(), "connection reset") {
		t.Fatalf("error = %v, want the transport failure surfaced", err)
	}
}

func TestWritingSlotsInLocalModeIsReportedAsImmediate(t *testing.T) {
	// set_mode_when_valid governs whether the mode is written, not whether
	// the schedule takes effect: with the GX already in local mode, new
	// slots are under live control the moment they land.
	f := NewFakeBus()
	seedRegisteredSettings(f, DefaultSettingsService, MaxSlots)
	f.Seed(DefaultSettingsService, PathMode, Int(int64(ModeLocal)))
	c := NewClient(f, "", "", "")

	res, err := c.Apply(context.Background(), ApplyInput{
		Slots:              twoSlots(),
		BatteryCapacityKWh: 32,
		SetLocalMode:       false,
		MaxSlots:           MaxSlots,
	}, testLogger())
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !res.TookEffectImmediately {
		t.Error("the apply should report that the schedule is already under live control")
	}

	// With Dynamic ESS off, the same apply changes nothing that executes.
	f.Seed(DefaultSettingsService, PathMode, Int(int64(ModeOff)))
	res, err = c.Apply(context.Background(), ApplyInput{
		Slots:              twoSlots(),
		BatteryCapacityKWh: 32,
		SetLocalMode:       false,
		MaxSlots:           MaxSlots,
	}, testLogger())
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if res.TookEffectImmediately {
		t.Error("with the mode off nothing takes effect")
	}
}

// TestApplyWritesGridLimits: the grid limits are written and read back,
// including an explicit 0 that replaces an earlier positive limit. Left at
// their -1 default, venus-dynamicess on a Multi RS raises a TypeError in
// every window that has to clamp its grid setpoint.
func TestApplyWritesGridLimits(t *testing.T) {
	f := NewFakeBus()
	seedRegisteredSettings(f, DefaultSettingsService, MaxSlots)
	f.Seed(DefaultSettingsService, PathGridImportLimit, Float(-1))
	f.Seed(DefaultSettingsService, PathGridExportLimit, Float(5))
	c := NewClient(f, "", "", "")
	imp, exp := 17.25, 0.0

	res, err := c.Apply(context.Background(), ApplyInput{
		Slots:              twoSlots(),
		BatteryCapacityKWh: 32,
		GridImportLimitKW:  &imp,
		GridExportLimitKW:  &exp,
		MaxSlots:           MaxSlots,
	}, testLogger())
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !res.Verified {
		t.Error("not verified")
	}
	for path, want := range map[string]float64{PathGridImportLimit: 17.25, PathGridExportLimit: 0} {
		v, err := f.GetValue(context.Background(), DefaultSettingsService, path)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if got, _ := v.AsFloat(); got != want {
			t.Errorf("%s = %v, want %v", path, got, want)
		}
	}

	// Without a limit nothing is written to the path.
	f2 := NewFakeBus()
	seedRegisteredSettings(f2, DefaultSettingsService, MaxSlots)
	if _, err := NewClient(f2, "", "", "").Apply(context.Background(), ApplyInput{
		Slots: twoSlots(), BatteryCapacityKWh: 32, MaxSlots: MaxSlots,
	}, testLogger()); err != nil {
		t.Fatalf("apply without limits: %v", err)
	}
	for _, p := range f2.WritePaths() {
		if p == PathGridImportLimit || p == PathGridExportLimit {
			t.Errorf("%s written without a configured limit", p)
		}
	}

	tooHigh := 10000.0
	if _, err := c.Apply(context.Background(), ApplyInput{
		Slots: twoSlots(), BatteryCapacityKWh: 32, GridExportLimitKW: &tooHigh, MaxSlots: MaxSlots,
	}, testLogger()); err == nil {
		t.Error("a grid limit above what Dynamic ESS accepts was not refused")
	}
}
