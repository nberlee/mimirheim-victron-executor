# mimirheim-victron-executor

**Victron Dynamic ESS, planned by Mimirheim instead of VRM.**

Victron's Dynamic ESS (DESS) has two halves: a planner in VRM, Victron's cloud portal (Victron Remote Management), that decides when the battery charges, discharges and exports, and a controller on the GX that carries that plan out. This project replaces the planner. [Mimirheim](https://github.com/jsimonetti/mimirheim), an optimiser you run yourself, makes the plan; this executor, a small service on the GX (Cerbo GX, Ekrano GX), checks it and hands it to the same stock Dynamic ESS controller in local mode. **VRM is not involved at all**: no VRM account, no cloud planner, and no internet access on the GX.

| | Dynamic ESS with VRM | Dynamic ESS with Mimirheim and this executor |
| - | -------------------- | -------------------------------------------- |
| who plans | VRM, in Victron's cloud | Mimirheim, on your own network |
| what the plan can take into account | VRM's own price, solar and consumption forecasts | everything you configure in Mimirheim: your tariffs, PV forecasts, EV charging, other loads |
| how the plan reaches the GX | the GX fetches it from VRM over the internet | over MQTT on your network; the GX needs no internet |
| who executes it on the GX | the stock Dynamic ESS controller | the same stock Dynamic ESS controller, unchanged |
| Dynamic ESS mode | 1 (VRM) | 4 (local) |

Mimirheim decides *when*; the Victron firmware does the actual driving; this executor sits in between and makes sure only a fresh, sane plan ever reaches the inverter. VRM Dynamic ESS and this executor cannot run at the same time: they would write the same schedule. VRM for monitoring is a separate matter; this executor neither needs it nor talks to it.

> [!WARNING]
> This program writes the settings that decide when a battery charges, discharges and exports, on a live energy system. It starts in dry run and writes nothing until you turn that off. Read [docs/SAFETY.md](docs/SAFETY.md) before you do: it describes what can go wrong, what the fail-safe does about it, and what this executor cannot protect you from. You use it at your own risk; see the [license](LICENSE).
>
> This is an independent project. It is not affiliated with, endorsed by or supported by Victron Energy. Victron, Cerbo GX, Ekrano GX and Venus OS are names of Victron Energy B.V.

## How it fits together

```mermaid
flowchart LR
    subgraph home["Somewhere on your network"]
        M["Mimirheim<br/>optimiser"]
        B[("MQTT broker")]
    end
    subgraph gx["Victron GX device"]
        E["mimirheim-victron-executor"]
        S[["Dynamic ESS settings<br/>48 schedule windows"]]
        C["Dynamic ESS controller<br/>(stock firmware)"]
    end
    I["Inverters + battery"]

    M -- "battery plan,<br/>15-minute steps" --> B
    B -- "retained schedule" --> E
    E -- "validated windows,<br/>then mode 4" --> S
    S --> C
    C -- "setpoints" --> I
```

Not using Mimirheim? Any optimiser that can publish a JSON list of battery kW per step can drive it; the format is in [docs/SCHEDULE_FORMAT.md](docs/SCHEDULE_FORMAT.md).

The executor never drives the inverter itself. It only writes settings the Victron controller already reads, and ESS, DVCC and the BMS keep every limit they have today.

## What happens every minute

```mermaid
flowchart TD
    T(["every minute, and on every new schedule"]) --> O{"manual<br/>override?"}
    O -- yes --> N["write nothing"]
    O -- no --> F{"schedule fresh<br/>and valid?"}
    F -- yes --> P["convert to Victron windows<br/>using the measured SOC"]
    P --> W["write the changed windows,<br/>read every value back"]
    W --> M4["set Dynamic ESS mode 4<br/>(local schedule)"]
    F -- no --> A{"plan on the GX older<br/>than stale_after?"}
    A -- no --> K["leave the current plan running"]
    A -- yes --> OFF["switch Dynamic ESS off:<br/>plain ESS takes over"]
```

The full cycle, with every check and its order, is in [docs/FLOW.md](docs/FLOW.md#1-one-evaluation-cycle).

## From a kW plan to Victron windows

Mimirheim plans in kW per 15 minutes. The Victron controller wants up to 48 windows, each with a target state of charge. The executor bridges the two:

```mermaid
flowchart LR
    A["Mimirheim steps<br/>kW per 15 min"] --> B["project the SOC<br/>from the measured value"]
    B --> C["pick a window type<br/>per step"]
    C --> D["merge neighbours<br/>into at most 48 windows"]
    D --> E["target SOC,<br/>strategy, restrictions<br/>per window"]
```

Each step becomes one of two window types:

| window | what the Victron controller does | used for |
| ------ | -------------------------------- | -------- |
| **target SOC** | drives the battery towards the window's target by its end | charging, discharging, exporting, holding |
| **zero exchange** | follows the grid meter and holds the grid at zero; the battery absorbs whatever the forecast got wrong | steps Mimirheim flags as zero-exchange |

The conversion in detail, including how drift between plan and battery is corrected and when a zero-exchange step is declined: [docs/FLOW.md](docs/FLOW.md#2-schedulerbuild-kw-plan-to-target-soc-windows) and [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md#soc-conversion).

## When something goes wrong

The executor fails closed: when it can no longer vouch for the plan on the GX, it switches Dynamic ESS off and the system falls back to plain ESS with its normal minimum SOC.

```mermaid
stateDiagram-v2
    direction LR
    [*] --> Waiting: start, or no recent write
    Waiting --> Following: fresh valid schedule
    Following --> Following: new schedule
    Following --> Holding: schedule missing, stale or rejected
    Holding --> Following: fresh valid schedule
    Holding --> Off: plan on GX older than stale_after
    Following --> Off: write failed part way
    Off --> Following: fresh valid schedule
    Following --> Override: operator sets override
    Override --> Holding: override cleared, re-evaluated at once
```

| situation | what happens |
| --------- | ------------ |
| MQTT down, Mimirheim down | the last plan keeps running until `policy.stale_after`, then Dynamic ESS is switched off |
| invalid schedule | nothing is written; the last good plan runs until it is stale |
| GX reboot | the state file says how old the plan on the GX is: past `stale_after` Dynamic ESS is switched off at once, otherwise it keeps running until a fresh schedule arrives |
| crash during a write | the next start switches Dynamic ESS off before writing anything new |
| VRM Dynamic ESS active | the executor refuses to touch the schedule |
| manual override | nothing is written at all, and the override survives a restart |

Every case, and why each is handled that way: [docs/SAFETY.md](docs/SAFETY.md#fail-safe-behaviour).

## What it does not do

- **It does not replace the Victron controller.** That stays exactly as the firmware ships it. On older firmware it is the `venus-dynamicess` process; from Venus OS v3.80 it is part of `hub4control`. The settings it reads are the same, and those are what this executor writes.
- **It does not work alongside VRM Dynamic ESS.** VRM rewrites the same 48 windows on its own cycle. The executor refuses to write while a VRM mode is active, unless `victron.take_over_vrm_mode` is set explicitly.
- **It never writes Dynamic ESS mode 1, 2 or 3.** Only 4 (local) and 0 (off), and that guard lives in the lowest layer of the code.
- **It does not decide when to charge to 100%.** Balancing and full charges are the optimiser's job, where their cost is weighed against prices. Two mechanisms placing the same charge would fight.

| mode | meaning | used here |
| ---- | ------- | --------- |
| 0 | off | yes, as the fail-safe |
| 1, 2, 3 | VRM (cloud-driven) | never |
| 4 | local schedule | yes, after a valid write |

## Requirements

- A GX device on Venus OS with the ESS assistant configured and Dynamic ESS available in the firmware (`/Settings/DynamicEss/*` exists).
- Mimirheim with the home battery in its `batteries:` configuration. Without one, its schedule has nothing for this executor to execute.
- Network access from the GX to the MQTT broker Mimirheim publishes to.

## Getting started

```mermaid
flowchart LR
    A["1. dry run<br/>logs what it would write"] --> B["2. live slots<br/>dry_run: false"]
    B --> C["3. live mode<br/>set_mode_when_valid: true"]
```

Going live is two separate decisions on purpose: first let it write the windows and check them on the GX, then let it switch Dynamic ESS to local mode. The example configuration ships with `dry_run: true` and `set_mode_when_valid: false`, so `just go-live yes` only does step 2; step 3 is setting `set_mode_when_valid: true` yourself once the windows look right. Check that Dynamic ESS is off (mode 0) before step 2: on a GX already in local mode, written windows take effect at once.

**Try it on your own machine first.** Dry run is the default, and nothing is written to D-Bus until `victron.dry_run` is `false`:

```sh
make native
./dist/mimirheim-victron-executor validate-config --config deploy/example-config.yaml

# turn a saved schedule into a plan, without touching anything
./dist/mimirheim-victron-executor print-plan \
    --config deploy/example-config.yaml \
    --schedule-file examples/schedule-mimirheim.json \
    --soc 45 --now 2026-09-07T11:50:00Z

# the same, and log every D-Bus write that would have been made
./dist/mimirheim-victron-executor dry-run \
    --config deploy/example-config.yaml \
    --schedule-file examples/schedule-mimirheim.json \
    --soc 45 --now 2026-09-07T11:50:00Z
```

`--soc` is the starting state of charge; on the GX the executor reads the real one. To grab a live payload: `mosquitto_sub -h <broker> -u <user> -P <password> -t 'mimir/strategy/schedule' -C 1 > schedule.json`.

**Install on the GX.** There are three ways, and they install exactly the same files:

| from | how | needs |
| ---- | --- | ----- |
| a [release](https://github.com/nberlee/mimirheim-victron-executor/releases), through your machine | `just deploy-release v0.1.0` | [just](https://just.systems), curl, SSH to the GX; no Go, and no internet on the GX |
| the source | `just deploy` | the same, plus Go |
| a release, on the GX itself | by hand, see [docs/INSTALL_VENUS.md](docs/INSTALL_VENUS.md#2-pick-the-right-binary) | internet on the GX |

`just deploy-release` downloads the archive for the GX's architecture, checks it against the release's `SHA256SUMS`, and then installs it the way `just deploy` installs a local build. With just:

```sh
cp .deploy.env.example .deploy.env       # then edit: GX_HOST, GX_SSH_OPTS
mkdir -p local && cp deploy/example-config.yaml local/config.yaml && $EDITOR local/config.yaml

just probe          # read the GX, change nothing
just prepare        # is this GX fit to deploy to?
just push-config    # configuration and password, validated on the device
just deploy-release v0.1.0   # or: just deploy, to build from source
just go-live yes    # after reading docs/SAFETY.md
```

Both deploy recipes check the configuration with the new binary before it replaces the old one, restart the service, and verify that the binary on the GX is the one intended and is the one running. Either is also the update. It never touches `config.yaml` or the state file. The manual steps, the log locations and the full rollback are in [docs/INSTALL_VENUS.md](docs/INSTALL_VENUS.md).

## Day to day

```sh
just status         # health, the last plan applied and why
just schedule       # the plan on the GX as a table, in local time
just logs           # follow the log
just override-disable / just override-enable   # stop writing, without stopping the service
```

The same information over HTTP on the GX (it listens on `127.0.0.1:8097`):

| method | path | purpose |
| ------ | ---- | ------- |
| GET | `/healthz` | 200 while the service is in a state it understands |
| GET | `/readyz` | 200 only after a fresh schedule has been applied |
| GET | `/state` | full status, persisted state and the key settings |
| GET | `/last-plan` | the last computed plan, with every step and window |
| POST | `/override/disable` | manual override: write nothing at all |
| POST | `/override/enable` | clear the override |

**Rolling back.** Stopping the service does not undo the last schedule: the windows and mode 4 stay, and the controller keeps executing them. To hand control back to plain ESS at once:

```sh
/data/mimirheim-victron-executor/deploy/venus-runit/uninstall.sh
dbus -y com.victronenergy.settings /Settings/DynamicEss/Mode SetValue %0
```

## Keep these in sync

Three places describe the same battery, and they have to agree:

| setting | Mimirheim | executor `config.yaml` | GX |
| ------- | --------- | ---------------------- | -- |
| capacity | `capacity_kwh` | `victron.battery_capacity_kwh` | written by the executor |
| minimum SOC | `min_soc_kwh` | `battery.min_soc` | ESS minimum SoC (on a Multi RS: the inverter's own ESS setting) |
| charge / discharge power | `charge_segments`, `discharge_segments` | `battery.max_charge_kw`, `max_discharge_kw` | written by the executor |

A capacity mismatch makes every target drift. A minimum SOC on the GX above the other two means the battery stops discharging at the GX's floor while the plan expects it to go lower: the executor warns when a window aims below it, and with zero-exchange windows the plans built on top of that can leave the allowed range and be rejected.

## Tested on

The D-Bus writer and the stock controller's behaviour are verified on real hardware; the details are in [docs/SAFETY.md](docs/SAFETY.md#what-has-been-confirmed-on-hardware).

| GX | Venus OS | inverter | battery |
| -- | -------- | -------- | ------- |
| Cerbo GX MK3 (`aarch64`) | v3.85 | 3x Multi RS Solar 48/6000, three-phase | 50 kWh sodium-ion, CAN BMS; in production |
| Cerbo GX MK2 (`armv7l`) | v3.80~46 | demo mode | demo mode; where it was developed |

## Documentation

| document | read it for |
| -------- | ----------- |
| [docs/FLOW.md](docs/FLOW.md) | what happens when: the cycle, the conversion, the write burst and the controller, as diagrams |
| [docs/SCHEDULE_FORMAT.md](docs/SCHEDULE_FORMAT.md) | the schedule JSON it accepts, for driving it from another optimiser, and why a schedule is rejected |
| [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) | the packages, the SOC conversion, window semantics, zero exchange and write ordering |
| [docs/SAFETY.md](docs/SAFETY.md) | what can go wrong, the fail-safe, and the checklist before going live |
| [docs/INSTALL_VENUS.md](docs/INSTALL_VENUS.md) | installation, configuration, upgrades, rollback and troubleshooting |

## Development

```sh
make check        # gofmt check, go vet, go test ./...
make build        # linux/amd64, linux/arm64 and linux/arm/v7 binaries in dist/
just --list       # the deployment recipes
```

`make` builds and tests; `just` deploys to a GX. No cgo, three dependencies (paho MQTT, godbus, yaml). Needs Go 1.26 or newer; CI and releases build with the newest stable Go. Pushing a `v*` tag builds the binaries and publishes a GitHub release. Security problems: see [SECURITY.md](SECURITY.md).

## License

[MIT](LICENSE). Mimirheim itself is a separate project with its own license; this executor only reads the schedule it publishes.
