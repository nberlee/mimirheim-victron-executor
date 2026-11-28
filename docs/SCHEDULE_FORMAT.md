# Schedule format

The executor reads one JSON document from the MQTT topic `mqtt.schedule_topic` (by default `mimir/strategy/schedule`). It accepts two shapes:

- **Mimirheim's own result**, with a top-level `schedule` array. This is what you get when Mimirheim is the optimiser, and you do not need anything in this document to use it.
- **A generic shape**, with a top-level `steps` array and the battery power on each step. Use this to drive the executor from any other optimiser, or from a script.

Whichever shape arrives, it goes through the same validation, conversion and fail-safe; see [FLOW.md](FLOW.md). The parser is `internal/mimirheim/parse.go`; unknown fields are ignored, so a newer publisher does not break the executor.

## The generic shape

```json
{
  "solve_time_utc": "2026-09-07T10:00:00Z",
  "solve_status": "optimal",
  "step_seconds": 900,
  "steps": [
    { "start_utc": "2026-09-07T10:00:00Z", "duration_seconds": 900, "battery_kw": -2.5 },
    { "start_utc": "2026-09-07T10:15:00Z", "duration_seconds": 900, "battery_kw": -2.5 },
    { "start_utc": "2026-09-07T10:30:00Z", "duration_seconds": 900, "battery_kw": 0.0 },
    { "start_utc": "2026-09-07T10:45:00Z", "duration_seconds": 900, "battery_kw": 3.0, "grid_export_kw": 2.0 }
  ]
}
```

A complete example is [examples/schedule-generic.json](../examples/schedule-generic.json). Try it without a GX:

```sh
./dist/mimirheim-victron-executor print-plan --config deploy/example-config.yaml \
    --schedule-file examples/schedule-generic.json --soc 50 --now 2026-09-07T10:05:00Z
```

### Top level

| field | required | meaning |
| ----- | -------- | ------- |
| `solve_time_utc` | yes | when the plan was made, RFC 3339. Freshness is measured from this, never from when the message arrived: a retained message replayed hours later is judged by its real age. `triggered_at_utc` is accepted as the solve time when `solve_time_utc` is absent, but it is not used to place steps (see below). A payload with neither is refused. |
| `solve_status` | yes | the optimiser's verdict. It must be one of `policy.accepted_solve_statuses` (by default `optimal` and `feasible`). |
| `steps` | yes | the plan, see below. |
| `step_seconds` | no | the step length for steps without `duration_seconds`. Default `victron.schedule_step_seconds` (900). |
| `horizon_start_utc` | no | the start of step 0, for steps that carry no timestamp of their own. Without it, step 0 starts at `solve_time_utc` floored to the step length. |

**Step timestamps.** Give every step a `start_utc`; that is the unambiguous form. Once the first step has one, every later step must have one too, and a step without one is refused rather than placed by position. When the first step has none, steps without a timestamp are placed by position from `horizon_start_utc`, or failing that from `solve_time_utc`; `triggered_at_utc` alone is not enough to place them, and such a payload is refused with `schedule_has_no_time_anchor`.

### Per step

| field | required | meaning |
| ----- | -------- | ------- |
| `battery_kw` | yes | the planned battery power in kW. **Positive is discharging** (the battery produces power), negative is charging. Set `mimirheim.sign_convention: positive_charge` if your optimiser uses the opposite sign. |
| `start_utc` | recommended | the start of the step, RFC 3339. Steps are sorted by start time and must not overlap. See *step timestamps* above. |
| `duration_seconds` | no | the length of the step; defaults to `step_seconds`. |
| `grid_export_kw` | no | planned export to the grid. A discharging step that exports becomes an export window with grid feed-in allowed, and the battery's share of it is checked against `policy.allow_battery_export`. Without it, a discharge is treated as covering the house. |
| `grid_import_kw` | no | planned import from the grid. On a charging step it is how the executor tells grid charging from solar charging, for `policy.allow_grid_charge`. |
| `soc` or `target_soc` | no | the state of charge in **percent** the optimiser expects at the end of the step. When present, the executor follows it where its own projection drifts; see [ARCHITECTURE.md](ARCHITECTURE.md#soc-conversion). |
| `price_import_eur_per_kwh` | no | shown per step in `/last-plan`; it does not change what is written. |
| `price_export_eur_per_kwh`, `confidence` | no | accepted and ignored. |

The executor projects the state of charge itself, from the battery's measured SOC and `battery_kw`. You do not have to send a SOC trajectory, but if you do, it is used to stop small modelling differences (capacity, efficiency) from accumulating over the horizon.

## What makes a schedule rejected

A rejected schedule is not written. The plan already on the GX keeps running until it is older than `policy.stale_after`, and then the fail-safe switches Dynamic ESS off. The reason is in the log and in `/state` as `last_reject_reason`.

Reasons that come from the schedule itself:

| reason | cause |
| ------ | ----- |
| `schedule_unparsable` | the JSON cannot be read, it has no steps, a step has no battery power, a step has a duration of zero or less, or a later step lacks the timestamp the first one has |
| `schedule_has_no_time_anchor` | the payload has no `solve_time_utc` (or `triggered_at_utc`), or its steps cannot be placed in time (see *step timestamps* above) |
| `solve_status_not_accepted` | `solve_status` is not in `policy.accepted_solve_statuses` |
| `schedule_stale` | `solve_time_utc` is older than `policy.stale_after` |
| `schedule_in_the_future` | `solve_time_utc` or the first step lies further in the future than `policy.schedule_time_tolerance`; check the clocks |
| `schedule_exhausted` | every step has already ended |
| `horizon_too_short` | the plan reaches less than `policy.min_schedule_horizon` ahead |
| `steps_not_monotonic` | a step overlaps the previous one |
| `battery_power_exceeds_limit` | a step still ahead charges or discharges faster than `battery.max_charge_kw` / `max_discharge_kw` plus `battery.power_tolerance_kw` |
| `grid_charge_not_allowed`, `battery_export_not_allowed` | a step charges from the grid or exports from the battery while `policy.allow_grid_charge` or `policy.allow_battery_export` forbids it |
| `conversion_failed` | the projected state of charge leaves `battery.min_soc` .. `battery.max_soc` by more than `policy.soc_tolerance_pct`; set `policy.clamp_soc: true` to clamp instead |

Reasons that come from the state of the GX rather than the schedule, so the same schedule may be written on a later cycle:

| reason | cause |
| ------ | ----- |
| `no_schedule_received` | nothing has arrived on the schedule topic since the start |
| `starting_soc_unavailable` | the measured state of charge cannot be read, and the schedule offers no predicted one to start from |
| `write_failed` | a D-Bus write or read-back failed, or the state file could not be updated before writing |
| `write_unaccounted_for` | an earlier write was never recorded as finished; Dynamic ESS is switched off before anything new is written |
| `solve_already_partially_written` | this solve already failed part way through once, and is not written again until a new solve arrives |

## Mimirheim's shape

For reference, the fields the executor reads from a Mimirheim result. Mimirheim publishes them; you do not configure them.

| field | meaning |
| ----- | ------- |
| `solve_time_utc`, `solve_status` | as above |
| `schedule[]` | the steps; each has an integer index `t` and its start as `ts` |
| `schedule[].devices.<name>.kw` | per-device power. The battery is the single device with `type: "battery"`, or the one named in `mimirheim.battery_device` |
| `schedule[].devices.<name>.soc_kwh` | the predicted battery state of charge at the end of the step, in kWh |
| `schedule[].devices.<name>.zero_exchange_active` | `true` on steps where the battery holds the grid at zero; written as a zero-exchange window. See [ARCHITECTURE.md](ARCHITECTURE.md#zero-exchange-windows) |
| `battery_care.<name>` | which steps hold a full charge, so they are not mistaken for idle steps |
