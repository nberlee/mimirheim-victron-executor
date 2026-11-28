# Installing on Venus OS

Everything lives in `/data/mimirheim-victron-executor/`, which survives firmware updates. Two things are placed outside it: the `/service` symlink the supervisor needs, re-created at boot from `/data/rc.local`, and `/var/log/mimirheim-victron-executor/`, which the log service writes and neither update nor uninstall removes.

## The short version

There is a `justfile` that does all of this. It needs [just](https://just.systems), `jq`, `git`, `go` and an `ssh` client on the development machine, and nothing at all on the GX.

```sh
cp .deploy.env.example .deploy.env       # then edit: GX_HOST, GX_SSH_OPTS
mkdir -p local && cp deploy/example-config.yaml local/config.yaml
$EDITOR local/config.yaml                # section 4 below says what matters

just probe          # read the GX, change nothing
just prepare        # is this GX fit to deploy to? refuses if not
just push-config    # configuration and password, validated on the device
just deploy         # build, copy, install, restart, verify
```

To install a published release instead of building from source, run `just deploy-release <version>` in place of `just deploy`, for example `just deploy-release v0.1.0`. It downloads the archive for the GX's architecture on your machine, checks it against the release's `SHA256SUMS`, and installs it exactly the way `just deploy` does, so it works without Go and without internet access on the GX.

`just deploy` (or `just deploy-release <version>`) is also the update: it replaces the binary and the service scripts, restarts, and then checks that the version now running is the one just built or downloaded. It never touches `config.yaml` or the state file - configuration moves only through `just push-config`.

`.deploy.env` and `local/` are outside version control, because they name your GX and hold your MQTT credentials.

`just --list` shows the rest: `status`, `plan`, `logs`, `restart`, `stop`, `override-disable`, `go-live`, `go-dry`, `uninstall`.

The sections below are the same steps by hand, and explain what each one is for.

## 1. Prerequisites

On the GX:

- Root access over SSH (Settings, General, enable SSH on LAN and set a root password).
- The ESS assistant configured and working.
- Dynamic ESS available in the firmware, so that `/Settings/DynamicEss/*` exists. On Venus OS v3.80 it is part of `hub4control` and there is no `com.victronenergy.dynamicess` service; on older releases it is the `venus-dynamicess` process. Either way this executor only writes the settings, and refuses with a clear error when they are absent.
- Official VRM Dynamic ESS disabled for this site. Check the current mode:

```sh
dbus -y com.victronenergy.settings /Settings/DynamicEss/Mode GetValue
```

`0` (off) or `4` (local) is what you want. `1`, `2` or `3` means VRM owns the schedule and the executor will refuse to touch anything.

Elsewhere: Mimirheim running, with the home battery in its `batteries:` configuration, and its MQTT broker reachable from the GX.

To check all of this at once, including the things this executor cannot know from the Victron sources alone, run the read-only probe:

```sh
just probe                                  # or, without just:
ssh root@<gx> 'sh -s' < deploy/gx-probe.sh
```

It writes nothing. Pay attention to three lines in its output: `uname -m` (which binary to install), `/Settings/DynamicEss/Mode` (0 or 4, not 1, 2 or 3), and `/Settings/DynamicEss/BatteryChargeLimit` (if it is `-1`, upstream has been capping the charge rate at about 1 kW; see [SAFETY.md](SAFETY.md)).

## 2. Pick the right binary

```sh
uname -m
```

| `uname -m` | binary |
| ---------- | ------------------------------------------- |
| `armv7l` | `mimirheim-victron-executor-linux-armv7` |
| `aarch64` | `mimirheim-victron-executor-linux-arm64` |

GX devices are ARM, so releases contain only these two. Cerbo GX and Ekrano GX are 64-bit hardware, but the Venus OS userland has historically been 32-bit ARM: a Cerbo GX MK2 on v3.80 answered `armv7l`, a Cerbo GX MK3 on v3.85 `aarch64`. Check rather than assume; the binaries are static and have no dependencies either way. `make build` also produces a `linux-amd64` binary, for running the tests and the dry run on a development machine.

Download them from the [releases page](https://github.com/nberlee/mimirheim-victron-executor/releases), or build them on the development machine:

```sh
make build      # writes dist/mimirheim-victron-executor-linux-{amd64,arm64,armv7}
```

Each release also has an archive per architecture with the binary, `deploy/venus-runit/` and `deploy/example-config.yaml` laid out the way the GX expects them, so a release can be installed without a development machine at all:

```sh
# on the GX; <version> as on the releases page, <arch> from the table above
cd /tmp
wget https://github.com/nberlee/mimirheim-victron-executor/releases/download/<version>/mimirheim-victron-executor-<version>-linux-<arch>.tar.gz
mkdir -p /data/mimirheim-victron-executor
tar -xzf mimirheim-victron-executor-<version>-linux-<arch>.tar.gz --strip-components=1 -C /data/mimirheim-victron-executor
[ -f /data/mimirheim-victron-executor/config.yaml ] || cp /data/mimirheim-victron-executor/deploy/example-config.yaml /data/mimirheim-victron-executor/config.yaml
```

Then continue with section 4. Check the download against `SHA256SUMS` on the same release page.

## 3. Copy the files

```sh
# from the development machine, with <gx> the GX address and <arch> the
# binary suffix from the table in section 2 (armv7 or arm64)
ssh root@<gx> 'mkdir -p /data/mimirheim-victron-executor/deploy'
scp dist/mimirheim-victron-executor-linux-<arch> \
    root@<gx>:/data/mimirheim-victron-executor/mimirheim-victron-executor
scp -r deploy/venus-runit root@<gx>:/data/mimirheim-victron-executor/deploy/
scp deploy/example-config.yaml \
    root@<gx>:/data/mimirheim-victron-executor/config.yaml
ssh root@<gx> 'chmod 755 /data/mimirheim-victron-executor/mimirheim-victron-executor'
```

## 4. Configure

```sh
ssh root@<gx>
vi /data/mimirheim-victron-executor/config.yaml
```

The values that always need attention:

- `mqtt.broker`, `mqtt.username` and either `mqtt.password` or `mqtt.password_file`. The broker is remote; Mimirheim does not run on the GX.
- `mqtt.schedule_topic` and friends, if Mimirheim uses a `topic_prefix` other than `mimir`.
- `victron.battery_capacity_kwh`, the usable capacity of the battery.
- `battery.max_charge_kw` and `battery.max_discharge_kw`, at or below what the inverter and the grid connection allow.
- `battery.min_soc`, at or above the ESS minimum SOC.

Keep the password out of the config file if you can:

```sh
printf '%s' 'the-password' > /data/mimirheim-victron-executor/mqtt-password
chmod 600 /data/mimirheim-victron-executor/mqtt-password
```

Then validate it:

```sh
/data/mimirheim-victron-executor/mimirheim-victron-executor \
    validate-config --config /data/mimirheim-victron-executor/config.yaml
```

## 5. Dry run first

`victron.dry_run: true` is the default and writes nothing. Run it in the foreground and watch:

```sh
/data/mimirheim-victron-executor/mimirheim-victron-executor \
    run --config /data/mimirheim-victron-executor/config.yaml
```

Within a minute you should see the MQTT connection, the subscriptions, and either an applied plan or a clear reason why not. In another shell:

```sh
curl -s localhost:8097/state
curl -s localhost:8097/last-plan
```

Read [SAFETY.md](SAFETY.md) before turning the dry run off.

## 6. Install as a service

```sh
/data/mimirheim-victron-executor/deploy/venus-runit/install.sh
```

The script checks that the binary and the configuration are present and valid, writes the service directory, links it into `/service`, and adds an idempotent line to `/data/rc.local` so the link is re-created after a firmware update. Running it again is safe.

The service directory also gets a `finish` script, which pauses 15 seconds before the supervisor restarts a process that exited with a failure, so that a condition which persists does not become a tight restart loop. A restart asked for with `svc -t` is not delayed.

```sh
svstat /service/mimirheim-victron-executor
tail -F /var/log/mimirheim-victron-executor/current
```

Control it with:

```sh
svc -d /service/mimirheim-victron-executor    # stop
svc -u /service/mimirheim-victron-executor    # start
svc -t /service/mimirheim-victron-executor    # restart, for example after editing the config
```

## 7. Go live

Two separate steps, in this order. Check first that Dynamic ESS is off (`dbus -y com.victronenergy.settings /Settings/DynamicEss/Mode GetValue` is 0): with the GX already in local mode, writing slots puts them under live control immediately, whatever `set_mode_when_valid` says.

```sh
# allow writing the schedule slots, but not the mode
sed -i 's/^  dry_run: true/  dry_run: false/' /data/mimirheim-victron-executor/config.yaml
sed -i 's/^  set_mode_when_valid: true/  set_mode_when_valid: false/' /data/mimirheim-victron-executor/config.yaml
svc -t /service/mimirheim-victron-executor
```

Check what landed in the settings:

```sh
for i in 0 1 2; do
  echo "slot $i:"
  dbus -y com.victronenergy.settings /Settings/DynamicEss/Schedule/$i/Start GetValue
  dbus -y com.victronenergy.settings /Settings/DynamicEss/Schedule/$i/Duration GetValue
  dbus -y com.victronenergy.settings /Settings/DynamicEss/Schedule/$i/TargetSoc GetValue
done
```

The GX GUI shows the same windows under Settings, Dynamic ESS. When they look right:

```sh
sed -i 's/^  set_mode_when_valid: false/  set_mode_when_valid: true/' /data/mimirheim-victron-executor/config.yaml
svc -t /service/mimirheim-victron-executor
dbus -y com.victronenergy.settings /Settings/DynamicEss/Mode GetValue   # expect 4
```

## 8. Day-to-day

```sh
# is it healthy and following a fresh schedule?
curl -s localhost:8097/healthz
curl -s localhost:8097/readyz

# what did it decide, and why?
curl -s localhost:8097/state
tail -n 100 /var/log/mimirheim-victron-executor/current

# stop it from writing without stopping the service (survives a restart)
curl -sX POST localhost:8097/override/disable
curl -sX POST localhost:8097/override/enable
```

The state file is `/data/mimirheim-victron-executor/state.json`:

| field | meaning |
| ----------------------------------- | ------------------------------------------------------------------- |
| `write_in_flight_utc` | a schedule was about to be written and the result was never recorded. Set before the D-Bus writes and cleared once the outcome is known, so a crash leaves it behind; while it is set, Dynamic ESS is switched off before anything new is written |
| `partially_written_solve_utc` | a solve whose write failed after it had already changed part of the GX. It is not written again until the optimiser publishes a new one, because retrying it at once is what flaps the mode |
| `last_schedule_solve_utc` | the solve time of the last written schedule, the reference for "how old is the plan the GX is executing" |
| `last_successful_write_utc` | when that schedule was written; never set by a dry run |
| `last_error` | the last failure, also on `/state` |
| `override_disabled` | the manual override, which survives a restart |

Deleting the file makes the executor believe nothing was ever written, so the first cycle applies the fallback before a fresh schedule arrives.

## 9. Upgrading

`just deploy` does all of this and then verifies the running version. By hand, from the development machine, with `<arch>` as in section 2:

```sh
# the binary goes to a temporary name first, so an interrupted copy never
# leaves a half-written executable in place, and the new version checks the
# configuration before it replaces the old one: an executor that rejects its
# configuration exits without switching Dynamic ESS off
scp dist/mimirheim-victron-executor-linux-<arch> \
    root@<gx>:/data/mimirheim-victron-executor/mimirheim-victron-executor.new
scp -r deploy/venus-runit root@<gx>:/data/mimirheim-victron-executor/deploy/
ssh root@<gx> 'cd /data/mimirheim-victron-executor &&
    chmod 755 mimirheim-victron-executor.new &&
    ./mimirheim-victron-executor.new validate-config --config config.yaml &&
    mv mimirheim-victron-executor.new mimirheim-victron-executor &&
    deploy/venus-runit/install.sh &&
    svc -t /service/mimirheim-victron-executor'
```

From a release archive on the GX itself: unpack it to a temporary directory, let the new version check the configuration, and only then put it in place and restart the service. The archive contains no `config.yaml`, so yours is kept.

```sh
# in a subshell, so that set -e ends the commands and not your SSH session
(
  set -e
  cd /tmp && rm -rf mve-new && mkdir mve-new
  tar -xzf mimirheim-victron-executor-<version>-linux-<arch>.tar.gz --strip-components=1 -C mve-new
  # the new version must accept the current configuration before anything is replaced
  mve-new/mimirheim-victron-executor validate-config --config /data/mimirheim-victron-executor/config.yaml
  # the binary goes in under a temporary name on /data and is then renamed
  # over the old one: a rename replaces a running executable safely, a copy
  # onto it fails with "Text file busy"
  mv mve-new/mimirheim-victron-executor /data/mimirheim-victron-executor/mimirheim-victron-executor.new
  cp -r mve-new/. /data/mimirheim-victron-executor/
  mv /data/mimirheim-victron-executor/mimirheim-victron-executor.new /data/mimirheim-victron-executor/mimirheim-victron-executor
  /data/mimirheim-victron-executor/deploy/venus-runit/install.sh
  svc -t /service/mimirheim-victron-executor
)
```

`set -e` stops at the first failure. If validation fails, nothing has been replaced and the old version keeps running; fix `config.yaml` and try again.

`install.sh` only writes the service directory; the restart is what makes the new binary run. If a release changes `deploy/venus-runit/log-run`, the log service has to be restarted too, because multilog reads its settings only when it starts and `svc -t` does not restart it on Venus OS. Stop it by pid; its supervisor starts it again from the new script, and no log line is lost:

```sh
kill $(svstat /service/mimirheim-victron-executor/log | sed -n 's/.*(pid \([0-9]*\)).*/\1/p')
```

After a Venus OS firmware update, `/service` is rebuilt and the symlink is gone. `/data/rc.local` re-creates it at boot. If the service is missing anyway, run `install.sh` again.

## 10. Rollback

```sh
/data/mimirheim-victron-executor/deploy/venus-runit/uninstall.sh
```

That stops the service, removes the `/service` symlink and the boot hook, and leaves the directory in place. It changes no Victron setting, so the last written schedule is still there and the Dynamic ESS controller keeps following it until the last window ends.

To hand control back immediately:

```sh
# plain ESS, no Dynamic ESS at all
dbus -y com.victronenergy.settings /Settings/DynamicEss/Mode SetValue %0
```

To clear the windows as well:

```sh
for i in $(seq 0 47); do
  dbus -y com.victronenergy.settings /Settings/DynamicEss/Schedule/$i/Start SetValue %0
  dbus -y com.victronenergy.settings /Settings/DynamicEss/Schedule/$i/Duration SetValue %0
  dbus -y com.victronenergy.settings /Settings/DynamicEss/Schedule/$i/TargetSoc SetValue %0
done
```

To go back to VRM Dynamic ESS, re-enable it in the VRM portal. VRM sets mode 1 itself and starts rewriting the slots; do not run this executor at the same time.

To remove everything:

```sh
rm -rf /data/mimirheim-victron-executor
```

## Troubleshooting

| symptom | cause and fix |
| ---------------------------------------------------------- | --------------------------------------------------------------------------------------------------- |
| `/Settings/DynamicEss is missing; does this firmware have Dynamic ESS?` | The settings are not registered. Check the firmware version and that Dynamic ESS appears in the GUI. |
| `VRM Dynamic ESS mode is active` | mode is 1, 2 or 3. Disable Dynamic ESS in VRM, or set `victron.take_over_vrm_mode: true` knowingly. |
| `no device of type "battery" in the schedule` | Mimirheim has no battery in its `batteries:` configuration, so its schedule contains no battery power. |
| `schedule contains 2 battery devices` | set `mimirheim.battery_device` to the name of the home battery. |
| `the schedule payload carries no timestamps` | a Mimirheim release that predates `solve_time_utc` and the per-step `ts`. Upgrade Mimirheim; there is no option to work around it, and [SAFETY.md](SAFETY.md) explains why. |
| `schedule_stale` in `/state` | the optimiser stopped publishing, or the GX clock is wrong. Check NTP and the Mimirheim status topic. |
| `would take the battery to ...%, outside the allowed` | `victron.battery_capacity_kwh` or the efficiencies do not match reality, or Mimirheim models a different SOC window than `battery.min_soc`/`max_soc`. |
| nothing is written and the log says dry run | `victron.dry_run` is still `true`. |
| `refusing to write a schedule that could not be recorded first` | the state file cannot be written. Check that `/data` is mounted read-write and has free space. Nothing is written to the GX until it works again, and no restart is needed once it does. |
| `an earlier write was never accounted for` | a previous cycle or process died between writing the schedule and recording it, so Dynamic ESS is switched off before anything new is written. It clears itself as soon as the switch-off succeeds. Repeated occurrences point at the state file or the D-Bus connection, both of which the preceding log lines name. |
| `the schedule solved at ... already failed part way through a write` | a write changed part of the GX and then failed, most likely a D-Bus reply that never arrived. The executor waits for the next solve rather than retrying the same one. |
| `persisting state failed` on every cycle | the state file is being replaced but the directory entry cannot be synced, so the write is not durable. The executor keeps working and stays consistent with what is on disk, but a power cut can lose the last update. Check the filesystem holding `state.path`. |
| `the executor cannot run` | the file is corrupt or unreadable. The executor switches Dynamic ESS off and exits; `runsv` keeps restarting it. The same happens for any other reason it cannot get going, such as an HTTP address already in use. If it is the state file, fix or delete it - deleting it is safe, and section 8 says what is lost. |
