package mimirheim

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"time"
)

// Anchor supplies the absolute time information that a payload lacks.
//
// A Mimirheim SolveResult that predates the solve_time_utc and per-step ts
// fields identifies its steps by index only, and nothing in the MQTT stream
// can say when such a payload was produced: a republish after a broker
// reconnect renews every timestamp around it. The executor therefore does not
// guess. The only anchor it accepts comes from an operator who states the
// solve time explicitly, which the print-plan and dry-run commands offer for
// working with a saved payload.
type Anchor struct {
	// Step0Start is the absolute start of the step with index 0.
	Step0Start time.Time
	// Step0Source names where Step0Start came from.
	Step0Source string
	// SolveTime is when the schedule was produced.
	SolveTime time.Time
	// SolveTimeSource names where SolveTime came from.
	SolveTimeSource string
}

// ParseOptions controls how a payload is turned into a Schedule.
type ParseOptions struct {
	// BatteryDevice selects the entry of the per-step "devices" map that
	// holds the home battery. When empty, the single device with
	// type == "battery" is used and an ambiguous payload is rejected.
	BatteryDevice string
	// Sign is the battery power sign convention of the payload.
	Sign SignConvention
	// StepSeconds is the nominal step length used when a payload gives no
	// per-step duration.
	StepSeconds int
	// Anchor supplies absolute time information for payloads without
	// timestamps.
	Anchor Anchor
}

// ErrNoAnchor is returned when a payload has no timestamps and no anchor could
// be established. It is deliberately fatal: a retained schedule of unknown age
// must never be executed.
var ErrNoAnchor = errors.New("mimirheim: schedule has no timestamps and no time anchor is available")

type rawDevice struct {
	KW   *float64 `json:"kw"`
	Type string   `json:"type"`
	// SocKWh is the state of charge the optimiser predicts for a storage
	// device. Only Mimirheim releases that publish it fill it in.
	SocKWh *float64 `json:"soc_kwh"`
	// ZeroExchangeActive is Mimirheim's per-step control authority flag:
	// null when the device has no zero-exchange capability, true on the steps
	// where it is the closed-loop zero-exchange enforcer.
	ZeroExchangeActive *bool `json:"zero_exchange_active"`
}

type rawStep struct {
	T               json.RawMessage      `json:"t"`
	TS              string               `json:"ts"`
	StartUTC        string               `json:"start_utc"`
	DurationSeconds *float64             `json:"duration_seconds"`
	BatteryKW       *float64             `json:"battery_kw"`
	GridImportKW    *float64             `json:"grid_import_kw"`
	GridExportKW    *float64             `json:"grid_export_kw"`
	PriceImport     *float64             `json:"price_import_eur_per_kwh"`
	PriceExport     *float64             `json:"price_export_eur_per_kwh"`
	Confidence      *float64             `json:"confidence"`
	Soc             *float64             `json:"soc"`
	TargetSoc       *float64             `json:"target_soc"`
	Devices         map[string]rawDevice `json:"devices"`
}

// rawBatteryCare is the per-battery full-charge status Mimirheim publishes
// alongside the schedule, for batteries that configure its soc_ratchet policy.
//
// Only the three fields that say which steps were constrained are read. They
// are what tells this executor that a run of steps is a deliberate hold rather
// than a stretch where nothing much happens, which it cannot infer from the
// power alone: the optimiser constrains the hold as "at or above the target",
// so the state of charge may still creep up inside it.
type rawBatteryCare struct {
	EnforcedTargetKWh *float64 `json:"enforced_target_kwh"`
	EnforcedStep      *int     `json:"enforced_step"`
	EnforcedHoldSteps *int     `json:"enforced_hold_steps"`
}

type rawSchedule struct {
	SolveTimeUTC       string    `json:"solve_time_utc"`
	TriggeredAtUTC     string    `json:"triggered_at_utc"`
	HorizonStartUTC    string    `json:"horizon_start_utc"`
	SolveStatus        string    `json:"solve_status"`
	Strategy           string    `json:"strategy"`
	StepSeconds        *int      `json:"step_seconds"`
	DispatchSuppressed bool      `json:"dispatch_suppressed"`
	Steps              []rawStep `json:"steps"`
	Schedule           []rawStep `json:"schedule"`

	BatteryCare map[string]rawBatteryCare `json:"battery_care"`
}

// Parse turns an MQTT payload into a canonical Schedule.
//
// Parsing is intentionally strict about anything that affects timing or
// power, and tolerant about everything else: unknown fields are ignored so
// that a new Mimirheim release does not break the executor.
func Parse(payload []byte, opts ParseOptions) (Schedule, error) {
	if opts.Sign == "" {
		opts.Sign = SignPositiveDischarge
	}
	if !opts.Sign.Valid() {
		return Schedule{}, fmt.Errorf("unknown battery sign convention %q", opts.Sign)
	}
	if opts.StepSeconds <= 0 {
		opts.StepSeconds = 900
	}

	var raw rawSchedule
	if err := json.Unmarshal(payload, &raw); err != nil {
		return Schedule{}, fmt.Errorf("decode schedule json: %w", err)
	}

	steps := raw.Steps
	format := FormatGenericSteps
	if len(steps) == 0 {
		steps = raw.Schedule
		format = FormatSolveResult
	}
	if len(steps) == 0 {
		return Schedule{}, errors.New("schedule contains no steps")
	}

	stepDur := time.Duration(opts.StepSeconds) * time.Second
	if raw.StepSeconds != nil {
		if *raw.StepSeconds <= 0 {
			return Schedule{}, fmt.Errorf("step_seconds %d must be positive", *raw.StepSeconds)
		}
		stepDur = time.Duration(*raw.StepSeconds) * time.Second
	}

	sch := Schedule{
		SolveStatus:        raw.SolveStatus,
		Strategy:           raw.Strategy,
		DispatchSuppressed: raw.DispatchSuppressed,
		StepSeconds:        int(stepDur / time.Second),
		Format:             format,
	}

	// Where does the absolute time come from?
	origin, originSource, err := resolveOrigin(raw, steps, stepDur, opts.Anchor)
	if err != nil {
		return Schedule{}, err
	}
	sch.TimeSource = originSource

	sch.SolveTime, sch.SolveTimeSource, err = resolveSolveTime(raw, opts.Anchor)
	if err != nil {
		return Schedule{}, err
	}

	battery, err := selectBatteryDevice(steps, opts.BatteryDevice)
	if err != nil {
		return Schedule{}, err
	}
	sch.BatteryDevice = battery

	careFirst, careLast, careTarget := careHold(raw, battery, len(steps))
	// Which key the care marks are matched on is decided once, for the whole
	// payload, and a payload that does not answer the question consistently
	// gets no marks at all.
	horizonSteps, keyed := horizonIndices(steps)
	if !keyed {
		careTarget = nil
	}

	sch.Steps = make([]Step, 0, len(steps))
	for i, rs := range steps {
		st, err := convertStep(i, rs, origin, stepDur, battery, opts.Sign)
		if err != nil {
			return Schedule{}, fmt.Errorf("step %d: %w", i, err)
		}
		if careTarget != nil && horizonSteps[i] >= careFirst && horizonSteps[i] <= careLast {
			kwh := *careTarget
			st.CareTargetKWh = &kwh
		}
		if st.ZeroExchange != nil {
			sch.ZeroExchangeCapable = true
		}
		sch.Steps = append(sch.Steps, st)
	}
	sort.SliceStable(sch.Steps, func(a, b int) bool { return sch.Steps[a].Start.Before(sch.Steps[b].Start) })
	return sch, nil
}

// horizonIndices returns the horizon step to match each entry on, and whether
// the payload answered that question at all.
//
// Upstream documents enforced_step as a horizon step rather than an offset into
// the array, and these steps are sorted by start time before they are used, so
// the name is the right key whenever it is there.
//
// There are only two payloads that can be read: one that names every step, read
// by name, and one that names none, where the position in the array is all
// there is and is the natural reading of it. A payload that names only some is
// ambiguous and returns false. Position is not a safe fallback there, because
// the same payload that omitted a name may also have reordered the array, and
// then the position of the unnamed entries means nothing; marking by it would
// put the constraint on a step the optimiser never held while leaving the one
// it did hold bare. Refusing to mark loses the hold's own window and falls back
// to the flatness rule, which is what the executor did before it read this
// field at all - worse than knowing, but honest, and it fails towards a plan
// that is merely less precise rather than one that is wrong.
func horizonIndices(steps []rawStep) ([]int, bool) {
	out := make([]int, len(steps))
	named := make([]int, len(steps))
	names := 0
	for i, rs := range steps {
		out[i] = i
		n, _, kind, err := decodeT(rs.T)
		if err != nil || kind != tIndex {
			continue
		}
		named[i] = n
		names++
	}
	switch names {
	case len(steps):
		copy(out, named)
		return out, true
	case 0:
		return out, true
	default:
		return out, false
	}
}

// careHold returns the range of step indices the battery-care policy held the
// state of charge over, and the target it held it at.
//
// enforced_step is the step the target was pinned to and enforced_hold_steps
// how many whole intervals followed it, so the last constrained boundary is
// their sum. Upstream notes that it is one less when the battery was already
// at the target as the horizon began; the range is deliberately not narrowed
// for that, because including one step too many costs at most one extra
// window while excluding one could hand a held step back to the merge.
//
// A nil target means nothing was imposed: the policy is off, not due, or its
// probe could not settle a trajectory.
func careHold(raw rawSchedule, battery string, steps int) (first, last int, target *float64) {
	if battery == "" || len(raw.BatteryCare) == 0 {
		return 0, -1, nil
	}
	care, ok := raw.BatteryCare[battery]
	if !ok || care.EnforcedTargetKWh == nil || care.EnforcedStep == nil {
		return 0, -1, nil
	}
	if *care.EnforcedTargetKWh <= 0 || math.IsNaN(*care.EnforcedTargetKWh) ||
		math.IsInf(*care.EnforcedTargetKWh, 0) {
		return 0, -1, nil
	}
	first = *care.EnforcedStep
	if first < 0 || first >= steps {
		return 0, -1, nil
	}
	last = first
	if care.EnforcedHoldSteps != nil && *care.EnforcedHoldSteps > 0 {
		last = first + *care.EnforcedHoldSteps
	}
	if last >= steps {
		last = steps - 1
	}
	return first, last, care.EnforcedTargetKWh
}

// convertStep turns one raw step into a canonical Step.
func convertStep(index int, rs rawStep, origin time.Time, stepDur time.Duration, battery string, sign SignConvention) (Step, error) {
	st := Step{
		PriceImport: rs.PriceImport,
		PriceExport: rs.PriceExport,
		Confidence:  rs.Confidence,
	}

	// Start: an explicit timestamp always wins over the derived one.
	switch {
	case rs.StartUTC != "":
		t, err := parseTime(rs.StartUTC)
		if err != nil {
			return st, fmt.Errorf("start_utc: %w", err)
		}
		st.Start = t
	case rs.TS != "":
		// Mimirheim publishes the absolute step start as "ts" alongside the
		// integer step index "t".
		t, err := parseTime(rs.TS)
		if err != nil {
			return st, fmt.Errorf("ts: %w", err)
		}
		st.Start = t
	default:
		idx, iso, kind, err := decodeT(rs.T)
		if err != nil {
			return st, err
		}
		if kind != tISO && origin.IsZero() {
			// The schedule carries its own per-step timestamps, so a step
			// without one is a hole, not something to derive. Deriving it
			// from a zero origin would place it in 1970, where it is
			// silently dropped as expired and leaves a gap in the middle of
			// the control horizon.
			return st, errors.New("step has no timestamp while the rest of the schedule has one")
		}
		switch kind {
		case tISO:
			st.Start = iso
		case tIndex:
			st.Start = origin.Add(time.Duration(idx) * stepDur)
		default:
			st.Start = origin.Add(time.Duration(index) * stepDur)
		}
	}

	st.Duration = stepDur
	if rs.DurationSeconds != nil {
		secs := *rs.DurationSeconds
		if secs <= 0 {
			return st, fmt.Errorf("duration_seconds %.3f must be positive", secs)
		}
		st.Duration = time.Duration(secs * float64(time.Second))
	}

	switch {
	case rs.BatteryKW != nil:
		st.BatteryKW = *rs.BatteryKW
	case battery != "":
		dev, ok := rs.Devices[battery]
		if !ok {
			return st, fmt.Errorf("battery device %q missing from devices map", battery)
		}
		if dev.KW == nil {
			return st, fmt.Errorf("battery device %q has no kw value", battery)
		}
		// Mimirheim repeats the device type in every step, so it is checked
		// in every step: a payload where the name changes class part way
		// through would otherwise have PV power or household load integrated
		// as battery power.
		if dev.Type != "battery" {
			return st, fmt.Errorf("device %q has type %q in this step, not \"battery\"", battery, dev.Type)
		}
		st.BatteryKW = *dev.KW
		if dev.ZeroExchangeActive != nil {
			v := *dev.ZeroExchangeActive
			st.ZeroExchange = &v
		}
	default:
		return st, errors.New("no battery power: neither battery_kw nor a battery device is present")
	}
	if math.IsNaN(st.BatteryKW) || math.IsInf(st.BatteryKW, 0) {
		return st, fmt.Errorf("battery power is not a finite number")
	}
	if sign == SignPositiveCharge {
		st.BatteryKW = -st.BatteryKW
	}

	if len(rs.Devices) > 0 {
		st.HasDeviceBreakdown = true
		for name, dev := range rs.Devices {
			if name == battery || dev.KW == nil {
				continue
			}
			st.NonBatteryNetKW += *dev.KW
		}
		if sign == SignPositiveCharge {
			// The payload convention was inverted, so invert the device sum
			// too: it must stay "positive means producing".
			st.NonBatteryNetKW = -st.NonBatteryNetKW
		}
	}
	if rs.GridImportKW != nil {
		st.GridImport = *rs.GridImportKW
	}
	if rs.GridExportKW != nil {
		st.GridExport = *rs.GridExportKW
	}
	if math.IsNaN(st.GridImport) || math.IsInf(st.GridImport, 0) ||
		math.IsNaN(st.GridExport) || math.IsInf(st.GridExport, 0) ||
		math.IsNaN(st.NonBatteryNetKW) || math.IsInf(st.NonBatteryNetKW, 0) {
		return st, fmt.Errorf("grid or device power is not a finite number")
	}
	switch {
	case rs.Soc != nil:
		st.PredictedSoc = rs.Soc
	case rs.TargetSoc != nil:
		st.PredictedSoc = rs.TargetSoc
	case battery != "":
		if dev, ok := rs.Devices[battery]; ok && dev.SocKWh != nil {
			kwh := *dev.SocKWh
			st.PredictedSocKWh = &kwh
		}
	}
	return st, nil
}

type tKind int

const (
	tAbsent tKind = iota
	tIndex
	tISO
)

// decodeT reads the "t" field, which Mimirheim writes as an integer step index
// on the schedule topic and as an ISO 8601 string on the current-step topic.
func decodeT(raw json.RawMessage) (int, time.Time, tKind, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return 0, time.Time{}, tAbsent, nil
	}
	var idx int
	if err := json.Unmarshal(raw, &idx); err == nil {
		if idx < 0 {
			return 0, time.Time{}, tAbsent, fmt.Errorf("step index t=%d is negative", idx)
		}
		return idx, time.Time{}, tIndex, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		t, err := parseTime(s)
		if err != nil {
			return 0, time.Time{}, tAbsent, fmt.Errorf("t: %w", err)
		}
		return 0, t, tISO, nil
	}
	return 0, time.Time{}, tAbsent, fmt.Errorf("cannot decode step field t=%s", string(raw))
}

// resolveOrigin determines the absolute start of step index 0.
func resolveOrigin(raw rawSchedule, steps []rawStep, stepDur time.Duration, anchor Anchor) (time.Time, string, error) {
	// A payload with per-step timestamps needs no origin at all.
	if steps[0].StartUTC != "" {
		return time.Time{}, "payload:steps[].start_utc", nil
	}
	if steps[0].TS != "" {
		return time.Time{}, "payload:steps[].ts", nil
	}
	if _, iso, kind, err := decodeT(steps[0].T); err == nil && kind == tISO {
		return iso, "payload:t", nil
	}
	if raw.HorizonStartUTC != "" {
		t, err := parseTime(raw.HorizonStartUTC)
		if err != nil {
			return time.Time{}, "", fmt.Errorf("horizon_start_utc: %w", err)
		}
		return t, "payload:horizon_start_utc", nil
	}
	if raw.SolveTimeUTC != "" {
		t, err := parseTime(raw.SolveTimeUTC)
		if err != nil {
			return time.Time{}, "", fmt.Errorf("solve_time_utc: %w", err)
		}
		// Mimirheim floors the solve time to the step grid and anchors step 0
		// there.
		return floorTo(t, stepDur), "payload:solve_time_utc", nil
	}
	if !anchor.Step0Start.IsZero() {
		return floorTo(anchor.Step0Start, stepDur), anchor.Step0Source, nil
	}
	if !anchor.SolveTime.IsZero() {
		return floorTo(anchor.SolveTime, stepDur), anchor.SolveTimeSource, nil
	}
	return time.Time{}, "", ErrNoAnchor
}

// resolveSolveTime determines when the schedule was produced.
func resolveSolveTime(raw rawSchedule, anchor Anchor) (time.Time, string, error) {
	if raw.SolveTimeUTC != "" {
		t, err := parseTime(raw.SolveTimeUTC)
		if err != nil {
			return time.Time{}, "", fmt.Errorf("solve_time_utc: %w", err)
		}
		return t, "payload:solve_time_utc", nil
	}
	if raw.TriggeredAtUTC != "" {
		t, err := parseTime(raw.TriggeredAtUTC)
		if err != nil {
			return time.Time{}, "", fmt.Errorf("triggered_at_utc: %w", err)
		}
		return t, "payload:triggered_at_utc", nil
	}
	if !anchor.SolveTime.IsZero() {
		return anchor.SolveTime, anchor.SolveTimeSource, nil
	}
	if !anchor.Step0Start.IsZero() {
		return anchor.Step0Start, anchor.Step0Source, nil
	}
	return time.Time{}, "", ErrNoAnchor
}

// selectBatteryDevice picks the device that represents the home battery.
func selectBatteryDevice(steps []rawStep, configured string) (string, error) {
	// The generic shape carries battery_kw directly; no device needed.
	if steps[0].BatteryKW != nil {
		return "", nil
	}
	if len(steps[0].Devices) == 0 {
		return "", errors.New("no battery power: the step has neither battery_kw nor a devices map")
	}
	if configured != "" {
		dev, ok := steps[0].Devices[configured]
		if !ok {
			return "", fmt.Errorf("configured battery device %q is not in the schedule (devices: %v)",
				configured, deviceNames(steps[0].Devices))
		}
		// The type is authoritative in Mimirheim, and the power of another
		// device class means something else entirely: a hybrid inverter
		// reports total AC exchange including its PV, a PV array reports
		// generation. Using either as battery power would drive the battery
		// in the wrong direction.
		if dev.Type != "battery" {
			return "", fmt.Errorf("configured battery device %q has type %q, not \"battery\"",
				configured, dev.Type)
		}
		return configured, nil
	}
	var candidates []string
	for name, dev := range steps[0].Devices {
		if dev.Type == "battery" {
			candidates = append(candidates, name)
		}
	}
	sort.Strings(candidates)
	switch len(candidates) {
	case 0:
		return "", fmt.Errorf("no device of type \"battery\" in the schedule (devices: %v)", deviceNames(steps[0].Devices))
	case 1:
		return candidates[0], nil
	default:
		return "", fmt.Errorf("schedule contains %d battery devices %v: set mimirheim.battery_device", len(candidates), candidates)
	}
}

func deviceNames(devices map[string]rawDevice) []string {
	out := make([]string, 0, len(devices))
	for name := range devices {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}
