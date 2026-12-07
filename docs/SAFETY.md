# Safety

This service moves real energy through a real battery. Everything below is about what can go wrong, what the executor does about it, and what it deliberately does not promise.

Throughout this document "the controller" means the stock Victron process that executes the local Dynamic ESS schedule: `venus-dynamicess` on older firmware, `hub4control` on Venus OS v3.80.

## The two risks that shape the design

### A stale schedule

A schedule is a plan for a specific hour, based on a specific price forecast and a specific PV forecast. Executing a plan from four hours ago is not conservative, it is wrong: it can discharge into the cheapest hour of the day or charge from the grid during a peak.

The executor judges freshness only by the solve time that travels with the payload:

- `solve_status` must be in `policy.accepted_solve_statuses` (`optimal` or `feasible` by default). `infeasible` is refused.
- The solve time must exist. A schedule whose age cannot be established is never executed.
- The solve time must be no older than `policy.stale_after` (45 minutes by default).
- A solve time in the future beyond `policy.schedule_time_tolerance` is refused as well, because it means the clocks disagree and the age is meaningless.
- The horizon must reach at least `policy.min_schedule_horizon` (2 hours) beyond now, the steps must be monotonic with positive durations, and at least one step must still end in the future.
- Steps that are already over are dropped rather than rejected: a violation in a step that cannot be executed any more must not make a good schedule unusable.

### A retained MQTT message

Mimirheim publishes retained, which is exactly right for a schedule: a subscriber gets the current plan immediately. It also means the broker hands out that message on every subscribe, including after a restart of this executor, and MQTT carries no age with it.

Freshness is therefore judged by `solve_time_utc` inside the payload, never by when the message arrived. A retained message from three hours ago is rejected on age like any other.

A payload that carries no timestamps of its own is refused outright, and there is no option to work around that. It is worth being explicit about why, because the alternatives look reasonable until you look closer. The current-step topic carries a timestamp generated at publish time; the solve-status topic carries a publish time too; the arrival time of a message is just as new after a reconnect. Mimirheim re-publishes its last result when the broker comes back, so every one of those would hand an old schedule a fresh age. Correlating the companion payloads against the schedule does not rescue them either: none of them identifies which solve it belongs to, and the fields they share - the solve status, the suppression flag, even the objective costs - repeat across solves.

Upstream agrees, and says so in the code. `SolveResult.solve_time_utc` is documented as "the single time origin for the whole result; consumers must not substitute the current clock", and the publisher deliberately does not read the clock when it injects the per-step `ts`, because "republish_last_result() re-runs this method whenever the broker connection is restored, potentially hours later. Reading the clock here would relabel an old schedule as starting now, and every consumer of the schedule and current-step topics would act on it."

That last point has a sharp edge worth knowing: `solve_time_utc` is optional, and when it is absent the publisher *does* fall back to the current clock for `ts`. A payload with per-step timestamps but no `solve_time_utc` therefore carries times that may have been relabelled at publish time. This executor refuses such a payload, because the solve time is what freshness is judged by and there is none.

## Why mode 4 comes last

`/Settings/DynamicEss/Mode = 4` tells the Dynamic ESS controller "the local schedule is yours to execute". If it were set before the slots were written, the controller would start executing whatever the slots happened to contain: the previous run's plan, VRM's last dispatch, or a half-written window.

So the mode is written only after every slot has been written, cleared and read back. Any failure returns first, leaving the mode where it was. And because each slot is deactivated (`Duration = 0`) before its contents change and reactivated afterwards, a write that fails halfway leaves that window inactive rather than wrong: the controller finds no matching window and falls back to self-consumption.

## Why mode 1 is never used

Modes 1, 2 and 3 hand the schedule to the VRM cloud. VRM then rewrites the same 48 slots on its own dispatch cycle, which would overwrite everything this executor computes, at unpredictable moments, with a plan built from different assumptions.

The refusal is implemented at the lowest level: `Client.WriteMode` rejects any VRM mode, so no future caller can get it wrong by accident. The executor also refuses to write anything while it finds mode 1, 2 or 3 active, and reports itself unhealthy, unless `victron.take_over_vrm_mode` is set explicitly. Turn official VRM Dynamic ESS off for the site before enabling that.

## Fail-safe behaviour

| situation | what happens |
| ------------------------------- | ------------------------------------------------------------------------------------------- |
| fresh valid schedule | slots written, verified, mode 4 set |
| schedule stale or invalid | no slot is written; once the last written schedule is older than `policy.stale_after`, the fallback runs |
| MQTT disconnected | the last written schedule keeps running until it passes `policy.stale_after`, then the fallback runs |
| GX rebooted | the executor starts, reads its state file, finds no recent write, and applies the fallback immediately; it waits for a fresh schedule before writing anything |
| the same solve fails part way through twice | it is written once, then left alone until the optimiser publishes a new solve; retrying it every cycle is what would switch Dynamic ESS on and off repeatedly |
| executor crashed mid-write | the write-in-flight marker is left on disk; the next cycle, in this process or its successor, switches Dynamic ESS off before writing anything new |
| the executor cannot start at all | an unreadable state file, an HTTP address in use, an MQTT client that cannot be built: it switches Dynamic ESS off and exits rather than leave it executing with nothing driving it |
| the configuration is invalid | the executor exits **without** touching Dynamic ESS, because it cannot know whether it is in dry run, under a manual override, or configured to leave the mode alone. The last plan keeps running until its windows end. `just deploy` therefore validates the configuration with the new binary before replacing the old one, and refuses to deploy a version that would reject it; by hand, run `validate-config` with the new binary first (see docs/INSTALL_VENUS.md, section 9) |
| D-Bus write fails before anything changed | mode 4 is not set, the failure is logged, `/healthz` reports unhealthy |
| D-Bus write fails part way through | the same, and Dynamic ESS is switched off immediately rather than after `stale_after`, because the schedule on the GX is now a mixture of the new plan, one inactive window and the old plan (`victron.disable_on_partial_write`). That same solve is then not written again until the optimiser publishes a new one |
| VRM mode found active | nothing is written, unhealthy status |
| manual override set | nothing is written at all, and the override survives a restart |

The fallback itself is `policy.fallback_on_invalid`:

- `disable_dynamic_ess` (default) writes `/Settings/DynamicEss/Mode = 0`. The controller stops acting on the schedule and the system returns to plain ESS with its normal setpoints and its minimum SOC. The slots are left in place; they are simply not followed.
- `leave_mode` leaves the mode alone. The old schedule keeps running until its last window ends, after which the controller self-consumes because no window matches. Choose this only if a stale plan is preferable to plain ESS for your site.

The reference for "how old is the plan the GX is executing" is `last_schedule_solve_utc`, the solve time of the schedule that was last written, not the moment of the write. The two differ by up to `stale_after`, and measuring from the write would let a plan that was already 44 minutes old when it was accepted keep running for another 45. A dry run writes neither timestamp, so switching to live mode cannot inherit a fictitious one. After a reboot the slots and mode 4 are still in the settings, and these timestamps are the only thing that can fail them closed, which is why they are persisted.

### Whose mode is it

Writing without knowing who owns the schedule would mean overwriting a VRM-controlled system by accident, so a live apply refuses when `/Settings/DynamicEss/Mode` cannot be read at all (it is first recovered from the settings group, where it usually still is). Nothing stands in for that read: the executor keeps no record of "the local mode is mine" that could authorise a write to a mode nobody can read. If the mode is unknown, nothing is written to it, and the cycle reports why.

Nothing is written to the GX that the executor could not have recorded. Before any D-Bus write the state file is committed, and that commit does two things. It proves the state file works, so a file that cannot be written stops the cycle before Dynamic ESS is enabled and the fail-safe applies as if no schedule had arrived. And it leaves a write-in-flight marker behind, which is what makes recovery after a crash sound: a process that dies between the write and the save leaves that marker on disk.

Any cycle that finds the marker treats the plan on the GX as unknown, whatever the recorded timestamps say, and switches Dynamic ESS off before writing anything new. The marker is cleared in exactly three places: by the save that follows a successful write, by a failed write that changed nothing, and by a successful switch-off. That is the only reason a fresh process can be trusted to fail closed - it remembers nothing, so what it must not trust has to be on disk.

The same marker covers a write that failed part way through, where the GX holds a mixture of the new plan, one inactive window and the old one. If the switch-off that should follow also fails, the marker stays and every following cycle retries it before writing anything new.

If the state file cannot be read at all at startup - it is corrupt, or the storage is failing - the executor cannot run and nothing would be driving Dynamic ESS. It switches the mode off before exiting, subject to the same rules as any other write: never in a dry run, never when the mode cannot be read, never a mode that belongs to VRM, and not at all when the configured fallback leaves the mode alone.

Switching off a mode that positively reads as VRM is a separate permission, granted only by `victron.take_over_vrm_mode`, and used only where our own write has already replaced part of the schedule the cloud owns. It is not a licence to act on a mode that cannot be read: an unreadable mode is refused whatever the options say.

### Two details of the partial-write path

"Part way through" is judged on writes that were *sent*, not on writes that were acknowledged. `localsettings` assigns the new value before it answers, so a write whose reply was lost may well have taken effect.

The emergency mode-off runs on a context that is detached from the service shutdown and bounded by its own timeout. A SIGTERM in the middle of a write burst cancels the normal context, and godbus does not put a method call on the wire at all when its context is already cancelled: without the detached context this one write, the one that matters most, would be the one that never happens.

## What is written besides the schedule

Three system settings are kept in step with the configuration, because leaving them alone has consequences:

- `/Settings/DynamicEss/BatteryCapacity` and `/Settings/DynamicEss/SystemEfficiency`, which the controller uses for its own rate calculation. The efficiency is a percentage in the range 50 to 100, not a fraction; the configuration accepts either and converts.
- `/Settings/DynamicEss/BatteryChargeLimit` and `BatteryDischargeLimit` (`victron.write_battery_limits`, on by default). The controller caps the rate it computes with `min(chargerate, limit * 1000 * efficiency)` and treats only a null value as "no limit", while `localsettings` registers the default as `-1`. On a system where nothing ever set them, that `min()` caps the rate at a negative number and the caller takes its absolute value, so scheduled charging silently runs at about 1 kW. Writing the real limits avoids that and keeps the rate limiting consistent with the household policy.
- `/Settings/DynamicEss/GridImportLimit` and `GridExportLimit` (`victron.grid_import_limit_kw`, `victron.grid_export_limit_kw`, required). Their registered default is also `-1`, which the controller reads as `None`. On a Multi RS (Venus OS v3.85) `MultiRsDevice.charge`, `discharge` and `idle` then compute `grid_export_limit * -1000.0` without a None check. The resulting `TypeError` aborts every control loop that has to clamp its grid setpoint, and the controller falls back to plain self-consumption (`/DynamicEss/ReactiveStrategy` 93, `SELFCONSUME_UNEXPECTED_EXCEPTION`) instead of executing the window. This was observed on the first live run. Both are written and read back on every apply, whatever `write_battery_limits` says; set them in the configuration, not by hand on the GX, because the next apply overwrites them. `0` is accepted and means no import or no export.

## Battery care belongs to the optimiser

With BatteryLife disabled, nothing in the Victron stack ever takes the battery to 100%, and the BMS loses its cell balancing and its SOC calibration. Upstream `venus-dynamicess` registers `FullChargeInterval` and `FullChargeDuration` settings but does not act on them: in local mode the periodic full charge is the local scheduler's job.

This executor used to own that job. It does not any more. Mimirheim plans the climb to the top inside the solve, so the cost of getting there is weighed against prices instead of imposed on a plan that assumed something else, and the hold at the top is planned as ordinary steps rather than injected over them. Two mechanisms both deciding when to charge to 100% would fight: one would place the window, the other would override it, and neither would be looking at what the other had done.

Mimirheim's policy is **disabled by default** (`soc_ratchet.enabled: false`, per battery), so it has to be enabled under the battery it applies to. Until it is, nothing in the stack takes the pack to 100%: not Mimirheim, not this executor, and not BatteryLife if that has been switched off.

What that leaves here:

- The hold arrives as steps with little or no battery power in them. It is constrained upstream as "at or above the target" rather than as an exact value, so a small surplus can keep trickling in throughout and the steps need not be flat. A step below `policy.idle_threshold_kw` becomes an idle window and takes its target SOC from the optimiser's own `soc_kwh`, so a hold planned for 100% is written as 100% rather than as whatever the accumulated efficiency error says; one drawing more than that is an ordinary charging step and its target is integrated from its power like any other. Which steps the hold covers is read from the payload rather than guessed at, and they are never merged into the windows around them. See [ARCHITECTURE.md](ARCHITECTURE.md#soc-conversion) and [Packing into 48 slots](ARCHITECTURE.md#packing-into-48-slots).
- The SOC window (`battery.min_soc` .. `battery.max_soc`, widened by `policy.soc_tolerance_pct`) still applies to every window, including the ones that hold at the top. A plan that aims above `battery.max_soc` is rejected, or clamped with `policy.clamp_soc`. If the optimiser is configured to reach 100%, `battery.max_soc` must allow it.
- `battery.max_charge_kw` still caps what any window may ask for, and the warning about the ESS minimum SOC still fires when a plan aims below the enforced floor.

## Top-off finishes a climb the plan already asked for

The optimiser assumes the battery takes full power right up to the top. Near full, though, the BMS cuts the charge current to a trickle, and a shunt such as a Lynx only reports 100% after it has seen the absorption voltage for a while. Each solve budgets the last percent or two into a single quarter-hour, usually with idle windows in front of it. The battery takes only a fraction of that energy, the next solve plans the remainder again, and executed literally the pack charges for a quarter-hour, sags back while idle, and never gets full.

`policy.top_off` (off by default) closes that gap without deciding anything itself. It applies when the SOC measured on the GX is at or above `top_off.from_soc` and the optimiser's own predicted SOC reaches `battery.max_soc` at the end of a step that ends within `top_off.lookahead`. Every step up to that arrival must idle or charge and carry a prediction. When it applies, those steps become `TARGETSOC` windows to `battery.max_soc`. A discharge, a step flagged for zero exchange (whether or not this executor can honour the flag) or a battery-care step before the arrival means the plan wants something else first, so nothing changes. Neither does an SOC that is only the optimiser's prediction standing in for a failed GX read. Steps after the arrival are executed as planned.

The decision is taken on the schedule before the SOC projection, so the steps it rewrites are never re-anchored, rejected or clamped on the way. A battery that is already full stays covered: when the shunt syncs ahead of the plan, the steps still predicted below full are held at full until the planned arrival. Otherwise the controller would discharge back down to their old targets and top-off would push it up again as soon as the measured value dipped.

The step in progress is always written as its own window. `venus-dynamicess` charges at the gap divided by the time left in the window, so in a window several hours long the rate would drop to a few hundred watts. In a quarter-hour window the gap asks for more than the BMS allows, so the BMS sets the current.

What it costs: the last few percent are drawn a little earlier than the optimiser placed them, at most `100 - from_soc` percent of the pack.

## What a zero-exchange window gives up

Steps the optimiser makes the battery the zero-exchange enforcer of are written as `SELFCONSUME` (see [ARCHITECTURE.md](ARCHITECTURE.md#zero-exchange-windows)). That trades plan fidelity for grid fidelity, and on a Multi RS it gives up more than the name suggests:

- The battery may end the window off-plan. The controller has no target there; it follows the grid meter. Every cycle re-reads the measured SOC and the optimiser re-plans every 15 minutes, which bounds how far that goes.
- `battery.min_soc` and `battery.max_soc` are not enforced inside the window. Only the ESS minimum SOC and 100% are. That is why the executor uses zero exchange only when it can read an ESS floor at or above `battery.min_soc - policy.soc_tolerance_pct` for the device Dynamic ESS drives (an ambiguous or missing floor disables it), and only with `battery.max_soc: 100`.
- The Dynamic ESS charge and discharge limits (`BatteryChargeLimit`, `BatteryDischargeLimit`) and the grid limits are not applied in SELFCONSUME. The bounds are DVCC, the BMS current limits and the inverter rating.
- On VE.Bus the window holds the grid at the ESS grid setpoint, not at zero, so zero exchange is used there only when that setpoint is within 100 W of zero. A Multi RS writes a setpoint of 0 itself.
- The restriction bits are not applied on a Multi RS. With the setpoint at 0 the battery neither grid-charges nor exports on purpose, but nothing enforces `GRID2BAT` or `BAT2GRID` there.
- With `default_allow_grid_feed_in: false`, DC PV surplus the battery cannot take is curtailed. AC-coupled PV is not affected.
- An unforecast EV session is fed from the battery: Mimirheim suppresses EV load balancing while the battery is the enforcer.

If the ESS minimum SOC is lowered below `battery.min_soc - policy.soc_tolerance_pct` while SELFCONSUME windows are already written, new plans stop using zero exchange, but the windows on the GX keep running until a new plan replaces them. If the new plan is rejected, they keep running until the schedule goes stale and the fallback applies: with `policy.fallback_on_invalid: disable_dynamic_ess` Dynamic ESS is switched off, while `leave_mode` (or `victron.fallback_mode: -1`) leaves the windows running until they end. Switching off is no better here: plain ESS self-consumes down to the same lowered floor. Keep the ESS minimum SOC at or above `battery.min_soc`; the executor cannot defend a floor the inverter does not enforce.

Care holds and holds at the top are never self-consumed, and a flagged step the executor declines is written as `TARGETSOC`. The service logs once per solve when that happens, because it means the optimiser and the executor disagree.

Zero exchange is switched on in Mimirheim, with `batteries.<name>.capabilities.zero_exchange`, not here; without flags in the schedule the executor writes only target-SOC windows. Use a Mimirheim release whose zero-exchange arbitration takes the battery's state of charge into account: with an older one a full battery can stay the enforcer, the executor declines those steps, and they then have no zero-exchange enforcer at all.

## What remains enforced by Victron

This executor writes settings. It does not control the inverter, and it cannot exceed what the rest of the stack allows:

- The **ESS assistant** owns the actual grid setpoint and the inverter limits.
- **DVCC**, the **BMS** and the charge/discharge current limits cap what any schedule can do. A target SOC is a request, not an override.
- The **ESS minimum SOC** is a hard floor: the controller will not discharge below `max(target_soc, minimum_soc)`. On VE.Bus it is `com.victronenergy.system /Control/ActiveSocLimit`, which the BatteryLife delegate maintains; on a Multi RS that path is empty and the floor is `/Settings/Ess/MinimumSocLimit` on the `com.victronenergy.acsystem` service. The executor reads the floor of the device Dynamic ESS drives and warns when a TARGETSOC window aims below it, but it does not try to change it.
- The controller itself keeps its own guards: it refuses a target SOC at or below 0.1%, it applies its own charge and discharge hysteresis, and it stops if it finds no ESS assistant, KeepCharged mode, or external control.

## What this service does not guarantee

- **It cannot fail safe if it dies.** If the process crashes or the GX loses the service while mode 4 and a written schedule are in place, the Dynamic ESS controller keeps executing those windows until the last one ends, and then self-consumes. The service is supervised by runit so it is restarted, and the written horizon is bounded by the schedule, but there is no external watchdog that would clear the mode for a dead executor.
- **It does not verify that the schedule is a good idea.** Validation checks feasibility and policy, not economics. A bad forecast produces a bad schedule that passes every check here.
- **It does not model anything but the battery.** The EV charger, the heat pump, PV curtailment and the deferrable loads in a Mimirheim schedule are ignored; the executor writes an empty EV instruction into the slots it owns, where that field exists, rather than translating Mimirheim's EV plan. Of Mimirheim's closed-loop authority model only the battery's `zero_exchange_active` is read; see below.
- **The SOC projection is a model.** It uses one capacity and two efficiencies. Real cells, temperature, inverter losses and BMS behaviour will drift away from it, which is exactly why the measured SOC is re-read and the whole plan is recomputed every cycle instead of being integrated forever.
- **It trusts the clock.** Freshness is a comparison of timestamps. A GX with a wrong clock and a schedule with a correct one will reject everything, or, in the other direction, accept something old. `policy.schedule_time_tolerance` bounds the damage in one direction only. Keep NTP working.
- **The value of a target-SOC window is not the same as a power setpoint.** The controller decides the charge rate itself from the SOC difference and the remaining window time. The trajectory is reproduced, the instantaneous power is not.

## What has been confirmed on hardware

The behaviour below was verified on a Cerbo GX MK2 (`armv7l`) running Venus OS **v3.80~46** in demo mode, by writing a real schedule and reading it back. On that firmware there is no `com.victronenergy.dynamicess` service: Dynamic ESS is part of `hub4control`, while the settings layout, the enums and the ranges are the ones this executor was built against.

| assumption | result |
| ------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------ |
| `GetValue` on the group path returns a dictionary keyed `Schedule/N/Field` | confirmed; one call returns all 395 settings |
| Integer settings accept an int32 variant, doubles a double | confirmed; `SetValue` answered 0 for all 395 writes, none were rejected |
| `TargetSoc` is a double and the legacy `Soc` an integer | confirmed: `tsoc=93.81` next to `soc=94` |
| The registered ranges match the upstream source | confirmed for Mode (0..4), TargetSoc, Soc, AllowGridFeedIn, Restrictions and Strategy (0..3), Flags (0..3) |
| `Start` may lie in the past for the window that contains now | confirmed; the in-progress window was executed |
| Mode 4 exists and hands the schedule to the local scheduler | confirmed; writing it made `hub4control` act within seconds |
| `AllowGridFeedIn` and the no-battery-to-grid restriction do what they say | confirmed: `com.victronenergy.hub4 /Overrides/FeedInExcess` went to 1 and `MaxDischargePower` was capped to the local load |
| `/Control/ActiveSocLimit` exists on `com.victronenergy.system` | confirmed (35% on that system) |
| Venus OS userland architecture | `armv7l`, so the `linux-armv7` build |
| `/data/rc.local` re-creates the `/service` symlink after a firmware update | confirmed in production on a Cerbo GX MK3: the service came back after Venus OS updates without being reinstalled |
| `soc_kwh` in the Mimirheim payload is the end-of-step state of charge | confirmed from the upstream source: "Terminal state of charge in kWh at the end of this time step". The fallback starting SOC backs the remaining part of step 0 out of it |

Two assumptions turned out to be **wrong**, and the code was changed:

- `/Settings/DynamicEss/Schedule/N/ToEVBattery` is **not registered** on v3.80. Writing a path the settings service does not have fails the whole apply, so that field is now written only where it exists.
- `/Settings/DynamicEss/BatteryCapacity` accepts at most **1000** kWh, not 10000, and `localsettings` rejects an out-of-range value instead of clamping it.

And one thing the hardware confirmed as a real problem rather than a theoretical one: `BatteryChargeLimit` and `BatteryDischargeLimit` both read `-1.0`, the registered default, on a system that had run VRM Dynamic ESS before.

## Before going live

1. Run with `victron.dry_run: true` for a day and read the logs. Every applied plan logs the solve time, the number of slots, the first and last window, the starting SOC and the final target.
2. Check `curl -s localhost:8097/last-plan` against what you expect the battery to do.
3. Confirm that official VRM Dynamic ESS is off for the site, and that `/Settings/DynamicEss/Mode` is 0 or 4 rather than 1.
4. Confirm `battery.min_soc` is at or above the ESS minimum SOC, and that `battery.max_charge_kw` and `max_discharge_kw` match the hardware.
5. Check that Dynamic ESS is **off** first: `dbus -y com.victronenergy.settings /Settings/DynamicEss/Mode GetValue` must be 0. Then set `victron.dry_run: false` while leaving `victron.set_mode_when_valid: false`, and check that the slots in the GX (Settings, Dynamic ESS, or `dbus -y com.victronenergy.settings /Settings/DynamicEss/Schedule/0/TargetSoc GetValue`) look right.

   `set_mode_when_valid` governs whether this executor writes the mode, not whether the schedule takes effect. If the GX is already in local mode, the slots are under live control the moment they are written, and the log says so with `took_effect_immediately=true`.
6. Only then set `victron.set_mode_when_valid: true`.

## What the review loop was still finding when it stopped

This code was reviewed in repeated adversarial rounds. The later rounds returned four, five, six and four findings, and a recurring share of each round's items had been introduced by the previous round's fixes - the loop was ended deliberately rather than driven to zero, on the grounds that failure-handling code of this kind will keep yielding narrower edges to a thorough reviewer.

Almost every one of those findings was in one layer: the state machine of the periodic full charge, and what happened to it when a write or a state save failed part way through. That layer is gone. Mimirheim owns the periodic full charge now, so there is no attempt to abandon, no hold deadline to be wrong about, and no observation about the battery that has to be recorded before anything may be written. The convergence the review loop could not reach by patching came from deletion.

These are the known residual items, all of which fail in the safe direction:

- A D-Bus that keeps losing the replies to writes that took effect will switch Dynamic ESS on and off once per published solve. The executor refuses to resend the *same* solve for exactly this reason, but each genuinely new solve is a new attempt and is tried. The alternative, a backoff that ignores fresh optimiser output, was judged worse.
- The record of a solve that was only half written holds one solve. If an optimiser republishes an older solve after a newer one, that older solve is no longer recognised and may be attempted again. In practice the schedule topic is retained and carries the newest solve, so this needs a broker replaying an old payload.
- The state file's directory entry is synced after the rename so that a record survives a power cut rather than only a process kill. That sync failing is reported as a warning, not an error: by then the new state is what every reader sees, and reporting failure would make an override take effect while its operator is told it did not. The consequence is that a state update can be lost by a power cut, in a narrow window, with a warning in the log. That path has not been exercised on the GX's own flash filesystem.
- The last rounds of review were static analysis only - the reviewer could not run the test suite in its sandbox - so its conclusions and the test suite verify this code by different means rather than confirming each other.
