# Architecture

## Data flow

```
                    MQTT (remote broker, retained topics)
  mimir/strategy/schedule ─┐
  mimir/strategy/current   │   internal/mqttclient   keeps the retain flag and the arrival time
  mimir/status/last_solve  ├──────────────────────►  internal/service   caches the last payload per topic
  mimir/input/prices     ──┘                                │
                                                            ▼
                                              internal/mimirheim   parse into one canonical, timestamped model
                                                            │
                                                            ▼
                                              internal/policy      is this schedule trustworthy?
                                                            ▼
                                              internal/scheduler   SOC projection, window mapping, slot packing
                                                            │
                                                            ▼
                                              internal/victron     ordered, verified D-Bus writes
                                                            │
                                                            ▼
                                       com.victronenergy.settings /Settings/DynamicEss/*
                                                            │
                                                            ▼
                                     the stock Victron Dynamic ESS controller executes it
```

Throughout this document "the controller" means the stock Victron process that executes the local Dynamic ESS schedule: the Python `venus-dynamicess` on older firmware, and `hub4control` on Venus OS v3.80, which has no `com.victronenergy.dynamicess` service. Where `venus-dynamicess` is named explicitly it refers to the upstream source this executor was built against.

## Packages

| package | responsibility |
| ------------------- | ------------------------------------------------------------------------------------ |
| `internal/config` | YAML configuration, defaults and validation. Leaf package, no dependencies. |
| `internal/logging` | the structured logger (`log/slog`). |
| `internal/mqttclient` | subscribe, reconnect, hand messages over with their retain flag and arrival time. |
| `internal/mimirheim` | parse the schedule and the companion topics into one canonical model. |
| `internal/policy` | validation rules. Writes nothing. |
| `internal/scheduler` | kW plan to target-SOC windows, window semantics, packing into 48 slots. Pure. |
| `internal/victron` | Victron constants, the slot model, the `Bus` interface and its three implementations. |
| `internal/state` | the JSON state file, written atomically. |
| `internal/service` | the evaluation loop, the fail-safe path and the HTTP endpoint. |
| `internal/version` | build identity, set with `-ldflags`. |

The dependency direction is one way: `service` uses everything, `policy` and `scheduler` use `config`, `mimirheim` and `victron`, and `config`, `mimirheim`, `victron`, `state` and `logging` depend on nothing of ours. There is no interface with a single implementation except where a test genuinely needs a second one.

## The input model

Mimirheim publishes a `SolveResult` on `<prefix>/strategy/schedule`, retained, QoS 1. The fields that matter here:

```json
{
  "solve_time_utc": "2026-09-07T11:45:00Z",
  "solve_status": "optimal",
  "dispatch_suppressed": false,
  "schedule": [
    {
      "t": 0,
      "ts": "2026-09-07T11:45:00Z",
      "grid_import_kw": 0.0,
      "grid_export_kw": 3.8781,
      "devices": {
        "home_battery": {"kw": -3.0, "type": "battery", "soc_kwh": 16.7},
        "roof_pv": {"kw": 3.972, "type": "pv"},
        "base_load": {"kw": -2.34, "type": "static_load"}
      }
    }
  ]
}
```

The parser also accepts the generic shape with `steps[]`, `start_utc`, `duration_seconds` and `battery_kw`, which is what `examples/schedule-generic.json` shows.

Three things are extracted per step:

- **Battery power**, from `battery_kw` or from the `devices` entry of the home battery. The battery device is the one named in `mimirheim.battery_device`, or the single device with `type: "battery"`. Two batteries and no configuration is an error, not a guess: summing them would produce a target SOC for a battery that does not exist.
- **The sign convention**. Mimirheim's `DeviceSetpoint.kw` is positive when the device produces power, so positive means discharging. That is the default and the internal convention; `mimirheim.sign_convention: positive_charge` inverts the input.
- **The non-battery net power**, the sum of every other device. It is what makes it possible to tell PV export from battery export, and household import from grid charging, instead of guessing from the grid flow alone.

## Time, and why it is the hard part

Everything about safety depends on knowing when a schedule was solved. A retained MQTT message is delivered on every subscribe and can be arbitrarily old.

There is exactly one source of truth: `solve_time_utc` and the per-step `ts` inside the schedule payload. They are produced by the optimiser and travel with the data, so a republish cannot renew them.

Nothing else in the MQTT stream can establish when a payload was produced, so nothing else is used. The `<prefix>/strategy/current` topic timestamps itself at publish time, `<prefix>/status/last_solve` carries a publish time, and a message's arrival time is fresh again after every reconnect - and Mimirheim re-publishes its last result when the broker returns. Correlating those payloads against the schedule cannot fix it, because none of them says which solve it belongs to. A payload without its own timestamps is rejected.

Upstream states the same rule: `solve_time_utc` is "the single time origin for the whole result; consumers must not substitute the current clock", and the publisher injects the per-step `ts` from it rather than from the clock, precisely because a republish after a reconnect would otherwise relabel an old schedule as starting now. Note that `solve_time_utc` is optional upstream, and the publisher falls back to the clock for `ts` when it is missing, so a payload with `ts` and no `solve_time_utc` is refused here.

The status topic is still subscribed, for one purpose: logging that the optimiser itself reported a failed solve.

For working with a saved payload offline, `print-plan` and `dry-run` accept `--solve-time`, where an operator states the time explicitly rather than the executor guessing it.

## SOC conversion

The starting point is the measured SOC from `com.victronenergy.system /Dc/Battery/Soc`. It is the only number that reflects what the battery actually did since the optimiser ran. When it is unavailable, the optimiser's own prediction (`soc_kwh` on the battery device, or `soc` in the generic shape) is used, and when neither exists the schedule is rejected.

Per step, with `h` the duration in hours:

```
charging    (battery_kw < 0):  soc += -battery_kw * h * charge_efficiency    / capacity_kwh * 100
discharging (battery_kw > 0):  soc -=  battery_kw * h / discharge_efficiency / capacity_kwh * 100
idle        (|battery_kw| <= policy.idle_threshold_kw): the optimiser's own soc_kwh
                                                       for the step, or the running
                                                       projection when it published
                                                       none or the two disagree
```

The efficiency sits on the side where the loss happens: charging puts less into the cells than it takes from the AC side, discharging takes more out of the cells than it delivers. The deadband is applied before the integration, so optimiser noise does not make the target of an idle window drift.

Idle windows are the exception that takes its target from the optimiser rather than from the projection. An idle window is where the optimiser parks the battery on purpose, and the point of parking it is the SOC it sits at: a planned hold for cell balancing usually arrives as this shape, though it is constrained upstream as "at or above the target" rather than exactly, so a trickle can keep flowing through it. Carrying the projection's running SOC into those targets would carry every accumulated efficiency error with it, so a hold the optimiser meant for 100% could be written as 97% and never balance the pack. Charging and discharging steps still go through the conversion above, which keeps them inside the SOC window this executor enforces.

That only holds while the two models agree. Taking the optimiser's number re-anchors the projection from there on, and only one of the two numbers was measured, so the swap happens only when they are within `policy.soc_tolerance_pct` of each other, capped at 5 points. The cap matters because that setting may be configured as high as 50, which is reasonable slack for accepting a schedule and absurd for re-anchoring a target on: at 50 a stale prediction of 100% would be adopted over a measured 50%, and a window planning no battery power at all would charge the pack. Beyond the limit the measured projection wins and the plan carries a warning naming the largest disagreement: a prediction that far out is a stale or wrongly scaled model - most often `victron.battery_capacity_kwh` set to something other than the capacity the optimiser uses - and the battery must not be sent to chase it.

The step in progress gets the same treatment, more tightly bounded. Its measured projection is the measured SOC plus the planned power for the time left, and the time left shrinks every evaluation: with a SOC reported in whole percent the target would move every minute, and every move rewrites the active window (deactivating it first) and the windows chained from it. So when the step is not idle and not a zero-exchange window, and the optimiser's end-of-step SOC is within `min(reanchor limit, 2)` points of the measured projection and does not reverse the planned direction, that end point becomes the target (`reanchored` on the step). It is constant for the whole solve. The controller then catches up within the time left, capped by `BatteryChargeLimit` and `BatteryDischargeLimit`; the step records the average power that takes (`catch_up_kw`), and a catch-up beyond `max_charge_kw` / `max_discharge_kw` with five minutes or more left is reported. The re-anchored step is never merged with the next one, so the catch-up is not spread over a longer window, and its target still goes through the min/max rule. Later steps integrate from it, which moves them to the optimiser's trajectory in either direction.

The step that contains `now` is only counted for the part that is still ahead. Its window keeps its original start (the controller accepts a window that started in the past) but its target SOC is computed from the measured SOC now.

The target SOC of a window is the SOC at the end of the window. Values outside `battery.min_soc .. battery.max_soc`, widened by `policy.soc_tolerance_pct`, reject the schedule; `policy.clamp_soc` clamps instead. The tolerance exists because the optimiser's SOC estimate and the measured SOC always differ a little, and a 1% difference must not reject every schedule.

## Window semantics

The controller decides what to do with excess and missing energy from the strategy (upstream `dynamicess.py`, `_determine_reactive_strategy`):

| strategy | value | excess energy | missing energy |
| ------------- | ----- | ------------- | -------------- |
| `TARGETSOC` | 0 | grid | grid |
| `SELFCONSUME` | 1 | battery | battery |
| `PROBATTERY` | 2 | battery | grid |
| `PROGRID` | 3 | grid | battery |

`TARGETSOC` is therefore the faithful execution of a plan that already decided how much the battery should do: deviations go to the grid instead of silently changing the battery trajectory. It is what every window uses, except idle windows when `policy.idle_strategy: selfconsume` is chosen, which lets the battery follow the house and ignore the target.

That exception is narrower than it looks. The controller clears `TargetSoc` outright for a `SELFCONSUME` window, so applying it to a window where the optimiser deliberately parked the battery at a particular SOC would throw that instruction away - a planned hold at the top would be discharged into the household load, and the cells would never balance. So `selfconsume` is used only for idle windows the optimiser published no SOC for. Where it published one, that is an instruction and `TARGETSOC` executes it. Mimirheim publishes one for every step, so against its schedules the setting has no effect at all; the executor logs that at startup rather than leaving it looking active.

### Zero-exchange windows

The second exception comes from the optimiser. When Mimirheim plans a step at (near) zero grid exchange and picks the home battery to hold it there, the battery's device entry carries `zero_exchange_active: true`. Such a step is written as `SELFCONSUME`: the ESS loop then follows the grid meter and the battery absorbs the forecast error, which under `TARGETSOC` would have gone to the grid. There is no executor setting for it: Mimirheim publishes the flag only when the battery's `zero_exchange` capability is on, so that capability is the switch.

What the controller does in that window was read from `dynamicess.py` on Venus OS v3.85:

- The SELFCONSUME branch sets its internal target and charge rate to `None` and calls the device's `self_consume`. The `TargetSoc` setting itself is not cleared, so read-back verification is unaffected, and a valid target is still written because a window whose target resolves to `None` is rejected before the strategy is looked at (`w.soc is None`).
- A following SELFCONSUME window is ignored by the look-ahead, so the window before it does not ramp towards its target.
- On a Multi RS (`MultiRsDevice.self_consume`) the window writes `/Ess/DisableFeedIn = not AllowGridFeedIn` and `/Ess/AcPowerSetpoint = 0`, and applies **neither the restriction bits nor the Dynamic ESS charge, discharge and grid limits**. The bounds are the ESS minimum SOC (`/Settings/Ess/MinimumSocLimit` on the acsystem service), DVCC and the BMS, and the inverter rating.
- On VE.Bus (`VebusDevice.self_consume`) the window does **not** write a setpoint of 0: it clears the Dynamic ESS setpoint override, so plain ESS runs with the user's own grid setpoint (`/Settings/CGwacs/AcPowerSetPoint`). With a setpoint of -1000 W the battery exports a kilowatt in a window the optimiser meant to hold at zero, and the restriction bits do not stop it.

That shapes the rules (`scheduler.go`, `zeroExchangeGate`, `isTopHold`, `window`):

- **Gate.** Zero exchange is used only when the schedule carries flags at all, the ESS minimum SOC of the driven device is known (`victron.Client.ReadEssMinimumSoc`: `/DynamicEss/MinimumSoc` when Dynamic ESS publishes it, otherwise every candidate floor must agree), it is at or above `battery.min_soc - policy.soc_tolerance_pct`, `battery.max_soc` is 100, and the grid setpoint a SELFCONSUME window holds is known and within 100 W of zero (`victron.Client.ReadSelfConsumeGridSetpoint`: 0 on a Multi RS, the ESS grid setpoint on VE.Bus, unknown when both kinds of device are present). Inside a SELFCONSUME window the ESS floor is the only floor and 100% the only maximum. A schedule without flags is the normal case and is not reported; a schedule with flags that fails the gate is written entirely as `TARGETSOC`, and the reason is logged.
- **Guards.** A care-hold step, and a top hold (idle or charging, with the measured start or the planned end at or above 99.9%), is never self-consumed: the window would discard the target and let the house drain the hold, and a full battery cannot absorb a surplus anyway. A discharge from full may self-consume; it absorbs a surplus by discharging less.
- **Precedence.** A flagged step is decided only by these rules. When it is declined, it is a `TARGETSOC` window that executes the plan, and `idle_strategy` is not consulted. The flag outranks the intent: a flagged step that this executor's idle threshold classifies as an export still self-consumes, with the policy's own restriction bits and `default_allow_grid_feed_in` as feed-in.
- **Projection.** The planned power is integrated as for any step: in a zero-exchange step it is the expected imbalance, and replacing it with the optimiser's own SOC would re-anchor every later target without the bound the idle windows use. The projection is then stopped where the hardware stops a self-consuming battery, in the direction of travel only: at the ESS minimum on the way down, at 100% on the way up. A step that starts below the floor is not lifted to it, because nothing in the window charges it back. If the step is still outside the allowed SOC window, it is demoted to `TARGETSOC` and the normal reject-or-clamp rule applies. Zero-exchange steps do not feed the drift warning, because under SELFCONSUME the measured SOC leaves the prediction by design.
- **Packing.** Neighbouring zero-exchange steps merge whatever their power, intent or hold state, as long as restrictions and feed-in agree; the controller uses none of those in SELFCONSUME.

Every plan reports `zero_exchange_steps`, `zero_exchange_slots` and the steps that were declined, and the service logs once per solve why zero exchange was not used or which flagged steps were declined. A declined flagged step means the optimiser and this executor disagree about where the battery may self-consume.

Two restriction bits are household policy, so they are applied to every window regardless of intent:

- `policy.allow_grid_charge: false` sets `GRID2BAT` (no grid-to-battery) everywhere.
- `policy.allow_battery_export: false` sets `BAT2GRID` (no battery-to-grid) everywhere.

`AllowGridFeedIn` follows the schedule's own export intent: it is true when the step exports, and otherwise `policy.default_allow_grid_feed_in`. This deviates from a literal "discharging for the household means no feed-in": on a PV system the same window usually exports solar surplus, and denying feed-in would make the controller curtail the array. The battery is kept out of the grid by the restriction bit, which is the part the policy actually cares about. `Flags` is always 0.

## Packing into 48 slots

`venus-dynamicess` registers 48 windows (`constants.py`, `NUM_SCHEDULES`). A Mimirheim horizon is dynamic and often longer than that in 15-minute steps, so neighbouring steps are merged when their window parameters are identical **and** their battery power is nearly the same (`battery.power_tolerance_kw / 2`).

The equal-power condition matters: the controller ramps towards `TargetSoc` linearly across a window, so merging steps of equal power reproduces the plan exactly, while merging steps of different power would flatten the trajectory and move energy into the wrong price interval.

The same ramp is why a step with no battery power that *changes* the SOC is not merged with one that holds it. Both look identical otherwise, but folding the step that climbs to a target into the hold that follows would stretch that climb across the whole merged window: a battery entering a two-hour hold at 98% would be walked up to 100% over those two hours and arrive exactly as the window ends. Dwelling at the top is the only thing that balances the cells, so that dwell would be zero. Kept apart, the arrival gets its own short window and the hold that follows is flat.

The rule is about flatness, not about where the hold sits. A window whose steps hold the SOC exactly - which is what the optimiser plans when it parks the battery somewhere - never merges with one that moves, however small the movement. A drifting window may absorb up to 0.1%, measured from the start of the window so a slow drift cannot accumulate across a long one; splitting on less would spend slots out of the 48 on differences nothing depends on.

Window boundaries must not follow a hundredth of a percent of SOC telemetry: every flip in the number of windows moves every later slot one index, and the GX is rewritten in full. Until a hold takes its target from the optimiser's `soc_kwh`, every target is the measured SOC carried forward - through the step in progress, zero-exchange windows, idle steps without a prediction and powered steps - so whether the first planned hold merges with the window behind it would follow the measurement. The optimiser's prediction is often the very float32 reading it was solved from, so before this rule an idle step in progress flipped between exactly flat and not once a minute. So, while the projection still follows the measurement, a TARGETSOC step with a `soc_kwh` that is in progress, or holds and takes that `soc_kwh` as its target, is always a window of its own: at most the step in progress and the first hold that takes its prediction, a slot or two. A hold whose prediction is not taken keeps the measured projection, which is flat by construction, so a run of them merges as before. Top-off engages at `from_soc` on the measured SOC and rewrites the whole climb, so with top-off applied the steps are kept apart exactly where the same plan without top-off keeps them; the climb's targets change, its window boundaries and everything after them do not. Only if that plan cannot be projected at all does the top-off projection decide on its own. A start SOC taken from the optimiser's own prediction is the plan already, so nothing is kept apart for it; and when a plan does not fit the slot budget, coverage comes first and it is packed without these boundaries if that drops fewer steps. A zero-exchange step declined because of where the measured SOC is (a top hold the measurement triggered, or a demotion) is a SELFCONSUME window on the next reading, so it is neither kept apart nor ends the tracking; a top hold the optimiser itself planned is declined on every reading and is an ordinary planned hold. Its target is reached by the end of the step, so an arrival is never stretched across the window behind it. A window kept apart is never merged with the window in front of it either, and the run behind it is merged on its own first step's power, as the run behind a re-anchored step always was, so it is cut the same way whether or not the step in progress took its prediction. Six thresholds stay measurement-dependent, all on a measurement rather than an equality the plan builds in: the re-anchor limit, where a disagreement that large is reported as drift and the targets and windows behind it can change on either side; a threshold a powered step's integrated projection crosses, such as the care target, where the SOC is a genuine forecast and a different forecast is allowed a different window; top-off's `from_soc`, which rewrites the whole climb and merges it on its own terms; `clamp_soc`, which turns a flat step that leaves the allowed range into a recovery with its own deadline; and the two guards on a flagged step - the top hold, and the demotion of a step that would self-consume below the allowed range - which switch the window itself between SELFCONSUME and TARGETSOC (keeping that step apart instead would leave a SELFCONSUME window whose ignored target moves every evaluation). Greedy packing also has power and drift patterns that split one step per window whatever the boundary in front of them; those are packing limits, not measurement effects.

Keying it on flatness is what makes it independent of the target. The optimiser's care target is its own setting: it need not be `battery.max_soc`, or 100 at all - a pack whose reported SOC never reaches 100 is held at 99 instead. Since the controller reaches `TargetSoc` only at the end of a window, a hold entered even a twentieth of a percent low would spend its whole length climbing and dwell for none of it, wherever that hold sits.

Flatness is not enough for the optimiser's periodic full charge, though, because it constrains that hold as *at or above* the target rather than as equality: a small surplus can keep trickling in throughout, and then no step is flat and the arrival has nothing to distinguish it. For that one case the executor does not infer anything - `battery_care` in the payload names the step the target was pinned to and how many intervals were held after it, and the steps the battery enters already at or above the target are the dwell. Being inside that constrained range is part of the window shape on its own, which is what a hold of zero length needs: upstream calls that a touch, the target simply has to be reached by the end of one particular step, and there is no dwell to mark. The steps are matched on the horizon step the payload names rather than on their position in the array, because they are sorted by start time here and upstream documents the field as a horizon step. That key is chosen for the whole payload at once. There are two readable shapes: every step named, read by name, and no step named, where the array position is all there is. A payload that names only some is ambiguous - it may have been reordered too, and then the position of the unnamed entries means nothing - so it gets no marks at all and the flatness rule governs, which is what the executor did before it read the field. A payload whose policy is off or was not due carries none of this, and the flatness rule governs as before.

If more windows remain than slots, the tail is dropped and a warning is logged. The near future is what matters, and the executor re-applies on the next cycle, by which time the dropped part has moved closer and fits.

## Write ordering

`internal/victron/apply.go` performs the write in this order, and the order is the safety property:

1. Read `/Settings/DynamicEss/Mode`. A VRM mode (1, 2 or 3) means the cloud owns the slots; the apply is refused unless `victron.take_over_vrm_mode` is set. When it is set, Dynamic ESS is switched off before anything else is written, so that the cloud and this executor never own the slots at the same time.
2. Read the whole `/Settings/DynamicEss` group in one call. Victron group objects answer `GetValue` with a dictionary of everything below them, so this is one round trip rather than 400. It is used to skip writes that would not change anything. Firmware that does not implement the group read falls back to one read per path, and only a failing group read together with an unreadable `/Settings/DynamicEss/Mode` is treated as "this firmware has no Dynamic ESS settings".
3. Write `BatteryCapacity`, `SystemEfficiency` and, unless `victron.write_battery_limits` is off, `BatteryChargeLimit` and `BatteryDischargeLimit`, and `GridImportLimit` and `GridExportLimit`.
4. Write the used slots. A slot whose contents change is first deactivated by setting `Duration` to 0, then filled in, then reactivated by writing `Duration` last. The controller polls the settings every few seconds, so without this fence it could act on a window that is half old and half new. It also means a failed write leaves the window inactive rather than wrong.
5. Clear the unused slots (`Start` 0, `Duration` 0, and the rest at their defaults).
6. Read the group back and verify every value that was written: start, duration, target SOC, the legacy SOC, the feed-in flag, the restrictions, the strategy, the flags and the EV field, plus the capacity and the efficiency. Cleared slots are verified to have a duration of 0.
7. Only now write `/Settings/DynamicEss/Mode = 4` and read it back.

Any failure returns before step 7, so mode 4 is never set on top of a schedule that was not fully written.

`ToEVBattery` is written as `{}` for every slot the executor owns, used or cleared, **on the firmware versions that register it**. It is a per-window EV charging instruction that the EVCS delegate acts on; leaving a value from a VRM-populated slot in place would replay an old EV instruction at the new window time. Venus OS v3.80 does not register it, and writing a path the settings service does not have would fail the whole apply, so it is skipped where it is absent. That also keeps it out of the comparison that decides whether a slot changed.

`victron.quiesce_mode_during_write` switches Dynamic ESS off for the duration of the write burst and back to local mode afterwards. It makes the update atomic from the point of view of the controller, at the price of a short control gap and of the controller tearing down and rebuilding its control loop (including its EVCS delegates) on every cycle. It is off by default because the per-slot fence already prevents half-updated windows.

## The bus abstraction

```go
type Bus interface {
	SetValue(ctx context.Context, service, path string, v Value) error
	GetValue(ctx context.Context, service, path string) (Value, error)
	GetTree(ctx context.Context, service, path string) (map[string]Value, error)
	Writable() bool
	Close() error
}
```

Three implementations:

- `DBusBus`, the real one, over `github.com/godbus/dbus/v5` and the `com.victronenergy.BusItem` interface. `SetValue` returns an int32 completion code, and localsettings answers -1 for a value it refuses (wrong type, or outside the registered range) without raising a D-Bus error, so the return code is checked and surfaced as a `RejectedError`.
- `DryRunBus`, which logs every intended write and passes reads through to a real bus when there is one. A dry run on a GX therefore sees the true SOC and the true mode while writing nothing, and a dry run on a laptop reports every value as unavailable.
- `FakeBus`, in-memory, which records every operation in order. That ordering is what makes "mode 4 only after the slots" and "mode 1 is never written" testable.

`Value` is a small tagged union rather than `any`, because the D-Bus type of a setting matters: Dynamic ESS registers `Start`, `Duration`, `Soc`, `AllowGridFeedIn`, `Restrictions`, `Strategy` and `Flags` as integers, `TargetSoc` as a double and `ToEVBattery` as a string. An unavailable value is its own state and is never read as 0, because for the battery SOC that would mean "empty".

## The evaluation loop

One goroutine owns every apply. MQTT messages and the HTTP endpoints only cache data, update the state file and ask for a re-evaluation, so there is never more than one write burst in flight.

Each cycle:

1. If the manual override is set, do nothing at all beyond reporting.
2. If the state file says an earlier write was never accounted for, switch Dynamic ESS off and stop there.
3. Assemble the schedule from the cached payloads and the allowed time anchors.
4. Validate it (`internal/policy`), and refuse a solve that already failed part way through a write.
5. Read the starting SOC.
6. Convert to slots (`internal/scheduler`).
7. Commit the state file, including the write-in-flight marker. Nothing reaches the GX before this succeeds.
8. Write, verify, set mode 4 (`internal/victron`).
9. Record the result, which is what clears the markers, and log one line with everything needed to audit the decision later.

Any failure in steps 3 to 7 goes to the fail-safe path described in [SAFETY.md](SAFETY.md).

Steps 2, 7 and 9 are the recovery model. Two durable markers carry what a fresh process cannot remember: `write_in_flight_utc`, meaning the GX may hold something no record describes, and `partially_written_solve_utc`, meaning this particular solve already changed part of the GX and must not be sent again until the optimiser publishes a new one. Everything else about failure handling follows from those two.
