package victron

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
)

// dynamicEssGroup is the settings group that holds everything this executor
// writes. Reading it in one call gives the current value of every slot.
const dynamicEssGroup = "/Settings/DynamicEss"

// ApplyInput describes one complete schedule application.
type ApplyInput struct {
	// Slots are the windows to write, in chronological order. Every other
	// slot of the 48 that venus-dynamicess registers is cleared.
	Slots []Slot
	// BatteryCapacityKWh is written to /Settings/DynamicEss/BatteryCapacity
	// when greater than zero.
	BatteryCapacityKWh float64
	// SystemEfficiencyPercent is written to
	// /Settings/DynamicEss/SystemEfficiency when greater than zero. Note the
	// unit: venus-dynamicess registers this setting as a percentage in the
	// range 50..100, not as a fraction.
	SystemEfficiencyPercent float64
	// BatteryChargeLimitKW and BatteryDischargeLimitKW are written when
	// greater than zero. See PathBatteryChargeLimit for why leaving them at
	// their -1 default is a trap.
	BatteryChargeLimitKW    float64
	BatteryDischargeLimitKW float64
	// GridImportLimitKW and GridExportLimitKW are written when not nil; 0
	// is a valid limit. See PathGridImportLimit for why leaving them at
	// their -1 default breaks a Multi RS.
	GridImportLimitKW *float64
	GridExportLimitKW *float64
	// SetLocalMode requests /Settings/DynamicEss/Mode = 4 after all writes
	// succeeded.
	SetLocalMode bool
	// TakeOverVRMMode allows switching away from a VRM mode (1, 2 or 3).
	// When it is false, a VRM-controlled system is left completely alone.
	TakeOverVRMMode bool
	// QuiesceMode switches Dynamic ESS off for the duration of the write
	// burst. It makes the whole update atomic from the point of view of
	// venus-dynamicess at the cost of a short gap in Dynamic ESS control and
	// two extra writes of the mode setting per cycle. Off by default: the
	// per-slot fencing below already prevents half-updated windows, and
	// toggling the mode makes venus-dynamicess tear down and rebuild its
	// control loop (and its EVCS delegates) every cycle.
	QuiesceMode bool
	// MaxSlots limits how many windows may be written. The remaining slots
	// up to the 48 that venus-dynamicess registers are always cleared: a
	// window left active above the limit would still be executed.
	MaxSlots int
}

// ApplyResult reports what an Apply call did.
type ApplyResult struct {
	ModeBefore Mode
	// ModeBeforeOK reports that ModeBefore was actually read. A false here
	// means the mode is unknown, which is why the write was refused.
	ModeBeforeOK bool
	ModeAfter    Mode
	ModeWritten  bool
	SlotsWritten int
	SlotsCleared int
	SlotsSkipped int
	// Writes counts the writes the settings service acknowledged.
	Writes int
	// Attempted counts the writes that were sent. It is the number that
	// matters after a failure: localsettings applies a value before it
	// answers, so a write whose reply never arrived may well have taken
	// effect. Anything above zero means the schedule on the GX may already
	// have changed.
	Attempted int
	Verified  bool
	DryRun    bool
	// TookEffectImmediately reports that the slots were written while
	// Dynamic ESS was already in local mode, so they are under live control
	// even though this apply did not write the mode itself.
	TookEffectImmediately bool
}

// ErrVRMModeActive is returned when the GX is under VRM Dynamic ESS control.
var ErrVRMModeActive = errors.New("victron: VRM Dynamic ESS mode is active")

// Apply writes a validated schedule to the local Dynamic ESS settings.
//
// The order is deliberate and is the safety property of this package:
//
//  1. refuse to touch anything while a VRM mode owns the schedule, unless
//     TakeOverVRMMode says the operator authorised taking it over;
//  2. read the current state of the whole DynamicEss settings group;
//  3. switch Dynamic ESS off first when taking over from VRM, or when
//     QuiesceMode asks for it, so that nothing executes a mixture of two
//     plans while the slots are being rewritten;
//  4. write BatteryCapacity, SystemEfficiency and the battery power limits;
//  5. write the used slots; a slot whose payload changes is first deactivated
//     by setting Duration to 0, so that venus-dynamicess (which polls the
//     settings every few seconds) can never act on a half-updated window,
//     and a write that fails leaves that window inactive rather than wrong;
//  6. clear every remaining slot;
//  7. read the settings group back and verify every value that was written;
//  8. only then set Mode to 4 (local) and read it back.
//
// Any failure returns before step 8, so mode 4 is never set on top of a
// schedule that was not fully written.
func (c *Client) Apply(ctx context.Context, in ApplyInput, log *slog.Logger) (ApplyResult, error) {
	if log == nil {
		log = slog.Default()
	}
	res := ApplyResult{DryRun: !c.Live()}

	maxSlots := in.MaxSlots
	if maxSlots <= 0 || maxSlots > MaxSlots {
		maxSlots = MaxSlots
	}
	if len(in.Slots) > maxSlots {
		return res, fmt.Errorf("%d slots exceed the %d managed slots", len(in.Slots), maxSlots)
	}
	for i, s := range in.Slots {
		if err := ValidateSlot(s); err != nil {
			return res, fmt.Errorf("slot %d invalid: %w", i, err)
		}
		if i > 0 && s.Start.Before(in.Slots[i-1].End()) {
			return res, fmt.Errorf("slot %d starts before slot %d ends", i, i-1)
		}
	}
	if in.BatteryCapacityKWh < 0 || in.BatteryCapacityKWh > MaxBatteryCapacityKWh {
		return res, fmt.Errorf("battery capacity %.3f kWh out of range", in.BatteryCapacityKWh)
	}
	for name, v := range map[string]float64{
		"battery charge limit":    in.BatteryChargeLimitKW,
		"battery discharge limit": in.BatteryDischargeLimitKW,
	} {
		if v < 0 || v > MaxBatteryPowerLimitKW {
			return res, fmt.Errorf("%s %.3f kW out of range", name, v)
		}
	}
	for name, v := range map[string]*float64{
		"grid import limit": in.GridImportLimitKW,
		"grid export limit": in.GridExportLimitKW,
	} {
		if v != nil && (math.IsNaN(*v) || *v < 0 || *v > MaxBatteryPowerLimitKW) {
			return res, fmt.Errorf("%s %.3f kW out of range", name, *v)
		}
	}
	if in.SystemEfficiencyPercent != 0 &&
		(in.SystemEfficiencyPercent < MinSystemEfficiencyPercent || in.SystemEfficiencyPercent > MaxSystemEfficiencyPercent) {
		return res, fmt.Errorf("system efficiency %.2f%% outside the range Dynamic ESS accepts (%.0f..%.0f)",
			in.SystemEfficiencyPercent, MinSystemEfficiencyPercent, MaxSystemEfficiencyPercent)
	}

	// Step 1: who owns the schedule?
	mode, modeOK, err := c.readModeWithFallback(ctx)
	res.ModeBefore, res.ModeBeforeOK = mode, modeOK
	res.ModeAfter = mode
	if err != nil {
		return res, fmt.Errorf("read %s: %w", PathMode, err)
	}

	// Step 2: current state of every managed setting.
	current, err := c.readCurrent(ctx, modeOK, log)
	if err != nil {
		return res, err
	}

	// Writing without knowing who owns the schedule would mean overwriting a
	// VRM-controlled system by accident, so a live apply refuses. A dry run
	// carries on: it writes nothing and its whole purpose is to show what it
	// would do.
	switch {
	case modeOK && mode.IsVRM() && !in.TakeOverVRMMode:
		return res, fmt.Errorf("%w: mode is %d (%s); set victron.take_over_vrm_mode to allow switching to local mode",
			ErrVRMModeActive, int(mode), mode)
	case !modeOK && c.Live():
		return res, fmt.Errorf("refusing to write: %s could not be read, so it is unknown whether VRM owns the schedule", PathMode)
	}

	// Take Dynamic ESS out of the picture for the write burst when asked to,
	// and always when taking the schedule over from VRM: rewriting slots that
	// the cloud still owns would leave a mixture of both plans running until
	// the last write lands.
	quiesced := false
	takingOverVRM := modeOK && mode.IsVRM() && in.TakeOverVRMMode
	if modeOK && (mode == ModeLocal || mode.IsVRM()) && (in.QuiesceMode || takingOverVRM) {
		res.Attempted++
		if err := c.WriteMode(ctx, ModeOff); err != nil {
			return res, fmt.Errorf("quiesce dynamic ess: %w", err)
		}
		res.Writes++
		quiesced = true
		log.Info("dynamic ess switched off for the schedule write",
			"previous_mode", int(mode), "taking_over_vrm", takingOverVRM)
	}

	write := func(s Setting) error {
		if cur, ok := current[relPath(s.Path)]; ok && cur.Equal(s.Value) {
			return nil
		}
		res.Attempted++
		if err := c.SetSetting(ctx, s.Path, s.Value); err != nil {
			return err
		}
		res.Writes++
		current[relPath(s.Path)] = s.Value
		return nil
	}

	// Step 3: system parameters.
	if in.BatteryCapacityKWh > 0 {
		if err := write(Setting{PathBatteryCapacity, Float(in.BatteryCapacityKWh)}); err != nil {
			return res, fmt.Errorf("write battery capacity: %w", err)
		}
	}
	if in.SystemEfficiencyPercent > 0 {
		if err := write(Setting{PathSystemEfficiency, Float(in.SystemEfficiencyPercent)}); err != nil {
			return res, fmt.Errorf("write system efficiency: %w", err)
		}
	}
	if in.BatteryChargeLimitKW > 0 {
		if err := write(Setting{PathBatteryChargeLimit, Float(in.BatteryChargeLimitKW)}); err != nil {
			return res, fmt.Errorf("write battery charge limit: %w", err)
		}
	}
	if in.BatteryDischargeLimitKW > 0 {
		if err := write(Setting{PathBatteryDischargeLimit, Float(in.BatteryDischargeLimitKW)}); err != nil {
			return res, fmt.Errorf("write battery discharge limit: %w", err)
		}
	}
	if in.GridImportLimitKW != nil {
		if err := write(Setting{PathGridImportLimit, Float(*in.GridImportLimitKW)}); err != nil {
			return res, fmt.Errorf("write grid import limit: %w", err)
		}
	}
	if in.GridExportLimitKW != nil {
		if err := write(Setting{PathGridExportLimit, Float(*in.GridExportLimitKW)}); err != nil {
			return res, fmt.Errorf("write grid export limit: %w", err)
		}
	}

	// Writing slots while Dynamic ESS is already in local mode puts them
	// under live control immediately, whatever SetLocalMode says: that
	// option governs whether the mode is written, not whether the schedule
	// takes effect.
	if !in.SetLocalMode && modeOK && mode == ModeLocal {
		log.Warn("the schedule takes effect immediately: Dynamic ESS is already in local mode",
			"set_mode_when_valid", false)
		res.TookEffectImmediately = true
	}

	// Steps 4 and 5: slots. Every slot venus-dynamicess registers is either
	// written or cleared, never left alone.
	for i := 0; i < MaxSlots; i++ {
		used := i < len(in.Slots)
		var desired []Setting
		if used {
			s := in.Slots[i]
			desired = append([]Setting{s.StartSetting(i)}, s.Settings(i)...)
			desired = append(desired, optionalSettings(current, s.OptionalSettings(i))...)
			desired = append(desired, s.DurationSetting(i))
		} else {
			desired = append(ClearedSlotSettings(i), optionalSettings(current, Slot{}.OptionalSettings(i))...)
		}

		if slotUnchanged(current, desired) {
			res.SlotsSkipped++
			continue
		}

		// Deactivate the window before changing its payload.
		durPath := SlotPath(i, FieldDuration)
		if cur, ok := current[relPath(durPath)]; ok {
			if n, ok := cur.AsInt(); ok && n != 0 {
				if err := write(Setting{durPath, Int(0)}); err != nil {
					return res, fmt.Errorf("deactivate slot %d: %w", i, err)
				}
			}
		}
		for _, s := range desired {
			if err := write(s); err != nil {
				if isOptionalField(s.Path) && errors.Is(err, ErrNoSuchPath) {
					// The firmware does not have this field after all.
					res.Attempted--
					log.Debug("skipping a setting this firmware does not register", "path", s.Path)
					continue
				}
				return res, fmt.Errorf("write %s: %w", s.Path, err)
			}
		}
		if used {
			res.SlotsWritten++
		} else {
			res.SlotsCleared++
		}
	}

	// Step 6: verify.
	if c.Live() {
		if err := c.verify(ctx, in, log); err != nil {
			return res, err
		}
		res.Verified = true
	}

	// Step 7: hand execution to venus-dynamicess.
	if in.SetLocalMode {
		if !modeOK || mode != ModeLocal || quiesced {
			res.Attempted++
			if err := c.WriteMode(ctx, ModeLocal); err != nil {
				return res, fmt.Errorf("write local mode: %w", err)
			}
			res.Writes++
			res.ModeWritten = true
		}
		res.ModeAfter = ModeLocal
		if c.Live() && res.ModeWritten {
			after, ok, err := c.ReadMode(ctx)
			switch {
			case err != nil:
				return res, fmt.Errorf("read back %s: %w", PathMode, err)
			case !ok || after != ModeLocal:
				return res, fmt.Errorf("read back %s: got %d, want %d (local)", PathMode, int(after), int(ModeLocal))
			}
		}
	} else if quiesced && !takingOverVRM {
		// The caller does not want us to own the mode, but we switched it off
		// to write safely. Put it back where it was. A takeover is not put
		// back: handing the slots we just rewrote to VRM again would be worse
		// than leaving Dynamic ESS off.
		res.Attempted++
		if err := c.WriteMode(ctx, ModeLocal); err != nil {
			return res, fmt.Errorf("restore local mode after quiesce: %w", err)
		}
		res.Writes++
		res.ModeAfter = ModeLocal
	} else if quiesced {
		res.ModeAfter = ModeOff
	}

	log.Debug("victron apply finished",
		"slots_written", res.SlotsWritten,
		"slots_cleared", res.SlotsCleared,
		"slots_skipped", res.SlotsSkipped,
		"writes", res.Writes,
		"mode_written", res.ModeWritten,
		"dry_run", res.DryRun)
	return res, nil
}

// readCurrent returns the current value of every setting this executor
// manages, keyed the way GetTree keys them.
//
// The fast path is one group read: Victron group objects answer GetValue with
// a dictionary of everything below them. Firmware that does not implement
// that falls back to reading the paths one by one, which is slower but still
// only happens once per cycle. If the mode was readable, the settings exist,
// so a failing group read is a missing feature and not a missing service.
func (c *Client) readCurrent(ctx context.Context, modeOK bool, log *slog.Logger) (map[string]Value, error) {
	current, err := c.bus.GetTree(ctx, c.settingsService, dynamicEssGroup)
	if err == nil {
		return current, nil
	}

	switch {
	case !c.Live():
		// A dry run must work on a machine that has no Victron bus at all.
		// Without the current values every write looks necessary, which is
		// exactly what a dry run wants to show.
		log.Warn("the Dynamic ESS settings are not readable; showing every write as new",
			"service", c.settingsService, "path", dynamicEssGroup, "error", err)
		return map[string]Value{}, nil
	case errors.Is(err, ErrNoSuchPath) && !modeOK:
		return nil, fmt.Errorf("%w: %s%s is missing; does this firmware have Dynamic ESS?",
			ErrNoSuchPath, c.settingsService, dynamicEssGroup)
	}

	log.Warn("reading the Dynamic ESS settings as a group failed; falling back to one read per path",
		"error", err)
	current = map[string]Value{}
	read := func(path string) error {
		v, err := c.GetSetting(ctx, path)
		switch {
		case errors.Is(err, ErrUnavailable), errors.Is(err, ErrNoSuchPath):
			return nil
		case err != nil:
			return fmt.Errorf("read %s: %w", path, err)
		}
		current[relPath(path)] = v
		return nil
	}
	for _, path := range []string{PathMode, PathBatteryCapacity, PathSystemEfficiency,
		PathBatteryChargeLimit, PathBatteryDischargeLimit, PathGridImportLimit, PathGridExportLimit} {
		if err := read(path); err != nil {
			return nil, err
		}
	}
	for i := 0; i < MaxSlots; i++ {
		for _, field := range []string{FieldStart, FieldDuration, FieldTargetSoc, FieldSoc,
			FieldAllowGridFeedIn, FieldRestrictions, FieldStrategy, FieldFlags, FieldToEVBattery} {
			if err := read(SlotPath(i, field)); err != nil {
				return nil, err
			}
		}
	}
	return current, nil
}

// DisableOptions relaxes the two guards of DisableDynamicEss. They are
// deliberately separate: they answer different questions.
type DisableOptions struct {
	// OverrideVRM allows switching off a mode that positively reads as VRM.
	// It is meant for one case only: the operator authorised taking the
	// schedule over from VRM, our own write failed part way through, and the
	// slots the cloud owns now hold a mixture of both plans.
	OverrideVRM bool
}

// DisableDynamicEss sets the Dynamic ESS mode to off. It is the fallback used
// when no trustworthy schedule is available. It never touches the slots: the
// controller stops acting on them as soon as the mode is 0.
func (c *Client) DisableDynamicEss(ctx context.Context, opts DisableOptions) (changed bool, err error) {
	mode, ok, err := c.readModeWithFallback(ctx)
	if err != nil {
		return false, err
	}
	if ok && mode == ModeOff {
		return false, nil
	}
	if ok && mode.IsVRM() && !opts.OverrideVRM {
		// VRM owns Dynamic ESS. Turning it off would fight the cloud, and
		// knowing that we once set local mode does not change that: the
		// operator may have handed the site back to VRM since.
		return false, fmt.Errorf("%w: refusing to disable mode %d (%s)", ErrVRMModeActive, int(mode), mode)
	}
	if !ok && c.Live() {
		// Ownership unknown: switching Dynamic ESS off might be switching off
		// the cloud's, which is not ours to stop.
		return false, fmt.Errorf("refusing to disable Dynamic ESS: %s could not be read", PathMode)
	}
	if err := c.WriteMode(ctx, ModeOff); err != nil {
		return false, err
	}
	return true, nil
}

// readModeWithFallback reads the Dynamic ESS mode, falling back to the
// settings group when the individual path cannot be read. Firmware that does
// not answer a leaf read often still answers the group one, and refusing to
// act on a mode that is right there would be the wrong kind of caution.
func (c *Client) readModeWithFallback(ctx context.Context) (Mode, bool, error) {
	mode, ok, err := c.ReadMode(ctx)
	if err != nil && !errors.Is(err, ErrUnavailable) && !errors.Is(err, ErrNoSuchPath) {
		return ModeOff, false, err
	}
	if ok {
		return mode, true, nil
	}
	tree, treeErr := c.bus.GetTree(ctx, c.settingsService, dynamicEssGroup)
	if treeErr != nil {
		// A group read the firmware does not support, or a value it has no
		// answer for, genuinely means "cannot tell". Anything else is a
		// transport failure and must be reported as one rather than quietly
		// becoming an unknown mode.
		if errors.Is(treeErr, ErrNoSuchPath) || errors.Is(treeErr, ErrUnavailable) {
			return ModeOff, false, nil
		}
		return ModeOff, false, fmt.Errorf("read %s: %w", dynamicEssGroup, treeErr)
	}
	if v, present := tree[relPath(PathMode)]; present {
		if i, numeric := v.AsInt(); numeric {
			return Mode(i), true, nil
		}
	}
	return ModeOff, false, nil
}

// verify re-reads the settings group and compares the values that matter.
func (c *Client) verify(ctx context.Context, in ApplyInput, log *slog.Logger) error {
	after, err := c.readCurrent(ctx, true, log)
	if err != nil {
		return fmt.Errorf("read back %s: %w", dynamicEssGroup, err)
	}
	check := func(path string, want Value) error {
		got, ok := after[relPath(path)]
		if !ok {
			return fmt.Errorf("read back %s: value missing", path)
		}
		if !valuesClose(got, want) {
			return fmt.Errorf("read back %s: got %s, want %s", path, got, want)
		}
		return nil
	}
	if in.BatteryCapacityKWh > 0 {
		if err := check(PathBatteryCapacity, Float(in.BatteryCapacityKWh)); err != nil {
			return err
		}
	}
	if in.SystemEfficiencyPercent > 0 {
		if err := check(PathSystemEfficiency, Float(in.SystemEfficiencyPercent)); err != nil {
			return err
		}
	}
	if in.BatteryChargeLimitKW > 0 {
		if err := check(PathBatteryChargeLimit, Float(in.BatteryChargeLimitKW)); err != nil {
			return err
		}
	}
	if in.BatteryDischargeLimitKW > 0 {
		if err := check(PathBatteryDischargeLimit, Float(in.BatteryDischargeLimitKW)); err != nil {
			return err
		}
	}
	if in.GridImportLimitKW != nil {
		if err := check(PathGridImportLimit, Float(*in.GridImportLimitKW)); err != nil {
			return err
		}
	}
	if in.GridExportLimitKW != nil {
		if err := check(PathGridExportLimit, Float(*in.GridExportLimitKW)); err != nil {
			return err
		}
	}
	for i, slot := range in.Slots {
		// Everything that was written is read back. Verifying only the times
		// and the target would leave the bits that decide where the energy
		// may flow unchecked.
		want := append([]Setting{slot.StartSetting(i), slot.DurationSetting(i)}, slot.Settings(i)...)
		want = append(want, optionalSettings(after, slot.OptionalSettings(i))...)
		for _, s := range want {
			if err := check(s.Path, s.Value); err != nil {
				return err
			}
		}
	}
	for i := len(in.Slots); i < MaxSlots; i++ {
		if err := check(SlotPath(i, FieldDuration), Int(0)); err != nil {
			return err
		}
	}
	return nil
}

// optionalSettings keeps only the settings whose path the settings service
// actually has. Venus OS v3.80 does not register ToEVBattery, and writing a
// path that does not exist would fail the whole apply.
//
// Filtering here rather than tolerating the error at write time is
// deliberate: an absent field must also be left out of the comparison that
// decides whether a slot changed, or every slot would look different on every
// cycle and be rewritten forever.
//
// A path that exists but currently holds no value is also absent from the
// group read, and is skipped too. That is harmless for the only optional
// field there is: a slot with no EV instruction has nothing stale to replay.
func optionalSettings(current map[string]Value, candidates []Setting) []Setting {
	out := make([]Setting, 0, len(candidates))
	for _, s := range candidates {
		if _, ok := current[relPath(s.Path)]; ok {
			out = append(out, s)
		}
	}
	return out
}

// isOptionalField reports whether a path is one of the fields that only some
// firmware versions register.
func isOptionalField(path string) bool {
	return strings.HasSuffix(path, "/"+FieldToEVBattery)
}

// slotUnchanged reports whether every desired setting already holds its value.
func slotUnchanged(current map[string]Value, desired []Setting) bool {
	for _, s := range desired {
		cur, ok := current[relPath(s.Path)]
		if !ok || !cur.Equal(s.Value) {
			return false
		}
	}
	return true
}

// relPath turns an absolute settings path into the key GetTree uses.
func relPath(path string) string {
	return strings.TrimPrefix(strings.TrimPrefix(path, dynamicEssGroup), "/")
}

// valuesClose compares read-back values, tolerating the float rounding
// localsettings applies when it stores a double.
func valuesClose(got, want Value) bool {
	if got.Equal(want) {
		return true
	}
	gf, gok := got.AsFloat()
	wf, wok := want.AsFloat()
	if gok && wok {
		return math.Abs(gf-wf) < 0.01
	}
	return false
}
