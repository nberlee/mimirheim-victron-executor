# mimirheim-victron-executor

A small, boring executor that runs on a Victron GX device (Cerbo GX, Ekrano GX) and turns [Mimirheim](https://github.com/jsimonetti/mimirheim) schedules from MQTT into local Victron Dynamic ESS schedule settings.

Mimirheim is the strategist: it solves the household optimisation problem somewhere else and publishes a retained schedule on MQTT. This executor is the actuator: it validates that schedule, applies household policy, converts the battery power plan into Victron target-SOC windows, writes `/Settings/DynamicEss/Schedule/*`, and only then sets `/Settings/DynamicEss/Mode = 4` (local mode). Everything after that is stock Victron.

```
Mimirheim optimiser (elsewhere)
        -> retained MQTT schedule
        -> this executor on the GX
             validate  -> household policy -> kW to target-SOC windows
        -> /Settings/DynamicEss/Schedule/*  and  /Settings/DynamicEss/Mode = 4
        -> the stock Victron Dynamic ESS controller executes the schedule
```

> [!WARNING]
> This program writes the settings that decide when a battery charges, discharges and exports, on a live energy system. It starts in dry run and writes nothing until you turn that off. Read [docs/SAFETY.md](docs/SAFETY.md) before you do: it describes what can go wrong, what the fail-safe does about it, and what this executor cannot protect you from. You use it at your own risk; see the [license](LICENSE).
>
> This is an independent project. It is not affiliated with, endorsed by or supported by Victron Energy. Victron, Cerbo GX, Ekrano GX and Venus OS are names of Victron Energy B.V.

## What it does not do

It does not replace, patch or wrap the Victron Dynamic ESS controller. That controller stays exactly as the firmware ships it and remains the only thing that drives the inverter; ESS, DVCC and the BMS keep every limit they have today. This service only writes settings the controller already reads.

Which process that controller is depends on the firmware: the Python `venus-dynamicess` on older releases, and `hub4control` on Venus OS v3.80, where there is no `com.victronenergy.dynamicess` service at all. The settings, the enum values and their ranges are the same, and those are what this executor writes.

It does not use VRM Dynamic ESS. Official VRM Dynamic ESS must not run for the same site at the same time: in mode 1, 2 or 3 the cloud rewrites the same 48 schedule slots on its own cycle, and two schedulers fighting over the same slots is worse than either one alone. The executor refuses to touch anything while it finds a VRM mode active, unless `victron.take_over_vrm_mode` is set explicitly.

It never writes Dynamic ESS mode 1, 2 or 3. The only modes it writes are 4 (local) and 0 (off). That guard lives in the lowest layer of the code, not in the caller.

It does not decide when the battery should be charged to 100%. The periodic climb to the top that keeps a lithium pack's cells balanced belongs in the optimiser, where the cost of getting there is weighed against prices; Mimirheim plans it inside the solve and publishes it as ordinary steps. Two mechanisms both trying to place that charge would fight, so this executor has exactly one job with it: write the plan faithfully, including the windows where the optimiser parks the battery at the top.

## Dynamic ESS modes

Taken from upstream `venus-dynamicess` (`globals.py`, class `Mode`):

| value | meaning | used here |
| ----- | -------------------------------- | ---------------------- |
| 0 | off | yes, as the fail-safe |
| 1 | VRM / auto (cloud-driven) | never |
| 2 | VRM buy | never |
| 3 | VRM sell | never |
| 4 | local scheduler (Node-RED, this) | yes, after a valid write |

## Requirements

- A GX device running Venus OS with the ESS assistant configured and Dynamic ESS available in the firmware, so that `/Settings/DynamicEss/*` exists. Depending on the release, the process that executes the schedule is either `venus-dynamicess` or `hub4control`; this executor only writes the settings both of them read.
- Mimirheim publishing a schedule that actually contains the home battery. Mimirheim only emits battery power for batteries in its `batteries:` configuration; without one, its schedule has nothing for this executor to execute.
- Network access from the GX to the Mimirheim MQTT broker. The broker is remote: Mimirheim runs elsewhere.

## Quick start in dry-run mode

Dry run is the default. Nothing is written to D-Bus until `victron.dry_run` is set to `false`.

```sh
# 1. build for your machine
make native

# 2. check the configuration
./dist/mimirheim-victron-executor validate-config --config deploy/example-config.yaml

# 3. convert a saved schedule payload into a plan, without touching anything
./dist/mimirheim-victron-executor print-plan \
    --config deploy/example-config.yaml \
    --schedule-file examples/schedule-mimirheim.json \
    --soc 45 --now 2026-09-07T11:50:00Z

# 4. same, and log every D-Bus write that would have been made
./dist/mimirheim-victron-executor dry-run \
    --config deploy/example-config.yaml \
    --schedule-file examples/schedule-mimirheim.json \
    --soc 45 --now 2026-09-07T11:50:00Z
```

`--soc` is the starting state of charge. On a GX the executor reads the real one from `com.victronenergy.system /Dc/Battery/Soc`; off the device you have to supply it, because a SOC projection without a starting point is meaningless.

To grab a real payload from the broker:

```sh
mosquitto_sub -h <broker> -u <user> -P <password> -t 'mimir/strategy/schedule' -C 1 > schedule.json
```

## Running it for real

```sh
mimirheim-victron-executor run --config /data/mimirheim-victron-executor/config.yaml
```

The service subscribes to the schedule topic, re-evaluates every `policy.reevaluate_interval` (one minute by default) and on every incoming message, and exposes its state on `http://127.0.0.1:8097`.

Going live is a two-step decision, on purpose:

1. `victron.dry_run: false` allows writing the schedule slots.
2. `victron.set_mode_when_valid: true` allows setting mode 4.

Check that Dynamic ESS is off before step 1 (`dbus -y com.victronenergy.settings /Settings/DynamicEss/Mode GetValue` is 0). `set_mode_when_valid` governs whether this executor writes the mode, not whether the schedule takes effect: on a GX that is already in local mode, the slots are under live control the moment they are written, and the log says so with `took_effect_immediately=true`.

## Endpoints

| method | path | purpose |
| ------ | ----------------------------- | --------------------------------------------------- |
| GET | `/healthz` | 200 while the service is in a state it understands |
| GET | `/readyz` | 200 only after a fresh schedule has been applied |
| GET | `/state` | full status, persisted state and the key settings |
| GET | `/last-plan` | the last computed plan, including every slot |
| POST | `/override/disable` | manual override: write nothing at all |
| POST | `/override/enable` | clear the override |

The override is persisted in the state file, so it also survives a restart.

## Installation on Venus OS

Prebuilt binaries for every GX architecture are on the [releases page](https://github.com/nberlee/mimirheim-victron-executor/releases), each with an archive that installs on the GX without a development machine. See [docs/INSTALL_VENUS.md](docs/INSTALL_VENUS.md). With [just](https://just.systems) on the development machine and nothing on the GX:

```sh
cp .deploy.env.example .deploy.env       # then edit: GX_HOST, GX_SSH_OPTS
mkdir -p local && cp deploy/example-config.yaml local/config.yaml && $EDITOR local/config.yaml

just probe          # read the GX, change nothing
just prepare        # is this GX fit to deploy to?
just push-config    # configuration and password, validated on the device
just deploy         # build, copy, install, restart, verify
```

`just deploy` is also the update, and it is what verifies afterwards that the version now running is the one just built. It never touches `config.yaml` or the state file. By hand:

```sh
# on the GX, with the matching binary (check uname -m), config.yaml and deploy/ copied in
/data/mimirheim-victron-executor/deploy/venus-runit/install.sh
svstat /service/mimirheim-victron-executor
tail -F /var/log/mimirheim-victron-executor/current
```

The install touches nothing outside `/data` except the `/service` symlink the supervisor needs and `/var/log/mimirheim-victron-executor/`, where the log service writes. It re-creates that symlink after a firmware update from `/data/rc.local`.

## Rollback

```sh
/data/mimirheim-victron-executor/deploy/venus-runit/uninstall.sh
dbus -y com.victronenergy.settings /Settings/DynamicEss/Mode SetValue %0
```

Stopping the service does not undo the last schedule it wrote: the slots and mode 4 stay in the settings, and the Dynamic ESS controller keeps executing them until the last window ends. Setting the mode to 0 is what hands control back to plain ESS immediately. To hand the site back to VRM Dynamic ESS, re-enable it in VRM, which sets mode 1 itself. The full rollback, including how to clear the slots, is in [docs/INSTALL_VENUS.md](docs/INSTALL_VENUS.md).

## What has been tested on hardware

The D-Bus writer has been run against a Cerbo GX on Venus OS v3.80~46 (in demo mode): it wrote a real schedule, read every value back, set mode 4, and the stock controller acted on it. The confirmed list, the two assumptions that turned out to be wrong, and what still needs a system with a battery attached are in [docs/SAFETY.md](docs/SAFETY.md#what-has-been-confirmed-on-hardware).

Note that on v3.80 there is no `venus-dynamicess` process: Dynamic ESS is part of `hub4control`. The settings, the enums and their ranges are the same, which is what this executor writes.

## Documentation

- [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md): the packages, the data flow, the conversion and the write ordering.
- [docs/SAFETY.md](docs/SAFETY.md): what can go wrong, what the fail-safe behaviour is, and what this service does not guarantee.
- [docs/INSTALL_VENUS.md](docs/INSTALL_VENUS.md): installation, log locations, upgrades and rollback.

## Development

```sh
make check        # gofmt check, go vet, go test ./...
make build        # linux/amd64, linux/arm64 and linux/arm/v7 binaries in dist/
just --list       # the deployment recipes
```

No cgo, three dependencies (paho MQTT, godbus, yaml), Go 1.26.

Pushing a `v*` tag builds the binaries and publishes a GitHub release (`.github/workflows/release.yml`). Security problems: see [SECURITY.md](SECURITY.md).

## License

[MIT](LICENSE). Mimirheim itself is a separate project with its own license; this executor only reads the schedule it publishes.
