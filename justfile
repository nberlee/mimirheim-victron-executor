# mimirheim-victron-executor - build and deployment
#
# The GX address and every local path live in .deploy.env, which is not in the
# repository. Copy .deploy.env.example to .deploy.env and edit it.
#
# The usual first run:
#
#   just check build     # tests pass, binaries built
#   just probe           # read the GX, change nothing
#   just prepare         # is this GX fit to be deployed to?
#   just push-config     # configuration and secrets, validated on the device
#   just deploy          # binary, service, restart, verify
#
# and afterwards, to update:
#
#   just deploy
#
# deploy never touches config.yaml or the state file. Configuration moves only
# through push-config, and only when you ask for it.

set dotenv-load := true
set dotenv-filename := ".deploy.env"
set shell := ["bash", "-euo", "pipefail", "-c"]

host := env_var_or_default("GX_HOST", "")
user := env_var_or_default("GX_USER", "root")
ssh_opts := env_var_or_default("GX_SSH_OPTS", "")
config_file := env_var_or_default("GX_CONFIG", "local/config.yaml")
password_file := env_var_or_default("GX_PASSWORD_FILE", "")
http_port := env_var_or_default("GX_HTTP_PORT", "8097")
github_repo := env_var_or_default("GITHUB_REPO", "nberlee/mimirheim-victron-executor")
# Where deploy-release downloads from; the release tag is appended. Overridable
# for a mirror, or for testing against a local copy of a release.
release_base := env_var_or_default("RELEASE_BASE_URL", "https://github.com/" + github_repo + "/releases/download")

binary := "mimirheim-victron-executor"
root := "/data/mimirheim-victron-executor"
target := user + "@" + host
ssh_base := "ssh -o BatchMode=yes -o ConnectTimeout=10 " + ssh_opts
sh := ssh_base + " " + target
scp := "scp -o BatchMode=yes -o ConnectTimeout=10 " + ssh_opts

[doc("List the recipes.")]
[private]
default:
    @just --list --unsorted

# Run gofmt, go vet and the tests.
check:
    make check

# Cross-compile for amd64, arm64 and armv7.
build:
    make build

# Remove dist/.
clean:
    make clean

# Fail early when .deploy.env has not been filled in.
[private]
require-host:
    #!/usr/bin/env -S bash -euo pipefail
    if [ -z "{{ host }}" ]; then
        echo "GX_HOST is not set. Copy .deploy.env.example to .deploy.env and edit it." >&2
        exit 1
    fi
    if ! {{ sh }} true 2>/dev/null; then
        echo "cannot reach {{ target }} over ssh." >&2
        echo "Check GX_HOST and GX_SSH_OPTS in .deploy.env; the GX needs SSH enabled and your key installed." >&2
        exit 1
    fi

# Read the GX and print what it says. Writes nothing.
probe: require-host
    {{ sh }} 'sh -s' < deploy/gx-probe.sh

# Report which binary this GX needs.
arch: require-host
    #!/usr/bin/env -S bash -euo pipefail
    m=$({{ sh }} 'uname -m')
    case "$m" in
        armv7l) echo armv7 ;;
        aarch64) echo arm64 ;;
        x86_64) echo amd64 ;;
        *) echo "unknown architecture '$m'; no binary is built for it" >&2; exit 1 ;;
    esac

# Everything here is a precondition the executor cannot fix for itself. The
# Victron settings it deliberately never writes - ESS minimum SOC, BatteryLife
# - are reported, not changed.
[doc("Check that this GX is fit to deploy to. Reads only; changes nothing.")]
prepare: require-host
    #!/usr/bin/env -S bash -euo pipefail
    fail=0
    note() { printf '%-34s %s\n' "$1" "$2"; }
    bad() { printf '%-34s %s\n' "$1" "$2"; fail=1; }

    arch=$(just arch)
    note "architecture" "$({{ sh }} 'uname -m') -> needs the linux-$arch build"
    note "firmware" "$({{ sh }} 'cat /opt/victronenergy/version 2>/dev/null | head -n 1')"

    # Every staleness decision this executor makes is against the GX clock. A
    # clock that is wrong is the one misconfiguration that fails open: a stale
    # schedule keeps looking fresh.
    remote=$({{ sh }} 'date -u +%s')
    skew=$(( $(date -u +%s) - remote ))
    skew=${skew#-}
    if [ "$skew" -gt 60 ]; then
        bad "clock" "${skew}s out from this machine - fix NTP on the GX first"
    else
        note "clock" "within ${skew}s of this machine"
    fi

    if {{ sh }} 'test -w /data' 2>/dev/null; then
        note "/data" "writable, $({{ sh }} "df -h /data | tail -n 1 | awk '{print \$4}'") free"
    else
        bad "/data" "not writable"
    fi

    if {{ sh }} 'dbus -y com.victronenergy.settings /Settings/DynamicEss GetValue' >/dev/null 2>&1; then
        note "Dynamic ESS settings" "present and readable as a group"
    else
        bad "Dynamic ESS settings" "missing - does this firmware have Dynamic ESS?"
    fi

    # Deploying onto a site the cloud is driving is exactly what the executor
    # itself refuses to do.
    mode=$({{ sh }} 'dbus -y com.victronenergy.settings /Settings/DynamicEss/Mode GetValue' 2>/dev/null | tr -dc '0-9-')
    case "$mode" in
        1|2|3) bad "Dynamic ESS mode" "$mode - VRM owns the schedule. Disable Dynamic ESS for this site in VRM. (victron.take_over_vrm_mode lets the executor take over once running, but deploying onto a cloud-driven site is refused here regardless.)" ;;
        4) note "Dynamic ESS mode" "4 (local) - already under local control" ;;
        *) note "Dynamic ESS mode" "${mode:-unknown}" ;;
    esac

    # The GX enforces its own floor. A plan that targets below it is not
    # refused, it is silently not followed, so the discharge underdelivers and
    # only a log line says why.
    limit=$({{ sh }} 'dbus -y com.victronenergy.settings /Settings/CGwacs/BatteryLife/MinimumSocLimit GetValue' 2>/dev/null | tr -dc '0-9.')
    # The configuration already on the GX is the one that will run: deploy
    # deliberately leaves it alone. Only fall back to the local file when the
    # device has none yet.
    min_soc=""
    source=""
    if {{ sh }} 'test -f {{ root }}/config.yaml' 2>/dev/null; then
        min_soc=$({{ sh }} "grep -E '^[[:space:]]*min_soc:' {{ root }}/config.yaml" 2>/dev/null | head -n 1 | tr -dc '0-9.')
        source="on the GX"
    elif [ -f "{{ config_file }}" ]; then
        min_soc=$(grep -E '^[[:space:]]*min_soc:' "{{ config_file }}" | head -n 1 | tr -dc '0-9.')
        source="in {{ config_file }}, not yet pushed"
    fi
    if [ -n "$limit" ] && [ -n "$min_soc" ]; then
        if awk "BEGIN{exit !($min_soc < $limit)}"; then
            bad "ESS minimum SOC" "$limit%, but battery.min_soc is $min_soc% ($source) - the GX will not discharge that far"
        else
            note "ESS minimum SOC" "$limit%, battery.min_soc is $min_soc% ($source) - consistent"
        fi
    else
        note "ESS minimum SOC" "${limit:-unknown}% - battery.min_soc must be at or above this"
    fi

    # Anything other than 0 means BatteryLife is active, and then the floor
    # above is not fixed: it ratchets up by itself whenever the battery does
    # not reach 100%, and every plan is quietly clipped against the new value.
    state=$({{ sh }} 'dbus -y com.victronenergy.settings /Settings/CGwacs/BatteryLife/State GetValue' 2>/dev/null | tr -dc '0-9')
    if [ -n "$state" ] && [ "$state" != "0" ]; then
        note "BatteryLife" "active (state $state) - the minimum SOC above can rise on its own; see docs/SAFETY.md"
    else
        note "BatteryLife" "off - the minimum SOC above is fixed"
    fi

    for t in dbus svstat svc curl; do
        {{ sh }} "command -v $t" >/dev/null 2>&1 || bad "$t" "not on PATH over ssh"
    done

    if {{ sh }} "curl -s -o /dev/null -m 2 localhost:{{ http_port }}/healthz" >/dev/null 2>&1; then
        note "port {{ http_port }}" "answering - an executor is already installed"
    else
        note "port {{ http_port }}" "free"
    fi

    echo
    if [ "$fail" = 0 ]; then
        echo "ready to deploy."
    else
        echo "not ready: fix the lines above first." >&2
        exit 1
    fi

# Kept separate from deploy on purpose: an update must never overwrite a
# working configuration by accident.
[doc("Copy the configuration and MQTT password, and validate them on the GX.")]
push-config: require-host
    #!/usr/bin/env -S bash -euo pipefail
    if [ ! -f "{{ config_file }}" ]; then
        echo "no configuration at {{ config_file }}." >&2
        echo "Copy deploy/example-config.yaml there, edit it, and keep it out of the repository." >&2
        exit 1
    fi
    # Both local files are checked before anything on the GX is touched: a
    # missing password file must not leave the device with a new config and
    # the old secret, or with no working configuration at all.
    if [ -n "{{ password_file }}" ] && [ ! -f "{{ password_file }}" ]; then
        echo "GX_PASSWORD_FILE is set to {{ password_file }}, which does not exist." >&2
        exit 1
    fi

    if grep -qE '^[[:space:]]*dry_run:[[:space:]]*false' "{{ config_file }}"; then
        echo
        echo "NOTE: this configuration has dry_run: false. Once it is in place and the"
        echo "      service restarts, the executor writes to the battery system."
        echo
    fi

    {{ sh }} 'mkdir -p {{ root }}'
    echo "copying {{ config_file }}"
    {{ scp }} -q "{{ config_file }}" "{{ target }}:{{ root }}/config.yaml.new"
    {{ sh }} 'chmod 640 {{ root }}/config.yaml.new'

    if [ -n "{{ password_file }}" ]; then
        echo "copying the MQTT password"
        {{ scp }} -q "{{ password_file }}" "{{ target }}:{{ root }}/mqtt-password.new"
        # Tightened before it is in place, never after: a transfer that dies
        # in between must not leave a readable secret at its final name.
        {{ sh }} 'chmod 600 {{ root }}/mqtt-password.new'
    fi

    # Validated by the binary on the device, against the file that is about to
    # become the live one, so a bad configuration never replaces a good one.
    if {{ sh }} 'test -x {{ root }}/{{ binary }}'; then
        if ! {{ sh }} '{{ root }}/{{ binary }} validate-config --config {{ root }}/config.yaml.new'; then
            echo "the new configuration is not valid; the one on the GX is untouched." >&2
            {{ sh }} 'rm -f {{ root }}/config.yaml.new {{ root }}/mqtt-password.new'
            exit 1
        fi
    else
        echo "no binary on the GX yet, so this configuration cannot be validated there."
        echo "'just deploy' installs one and validates before it starts the service."
    fi

    {{ sh }} 'mv {{ root }}/config.yaml.new {{ root }}/config.yaml'
    if [ -n "{{ password_file }}" ]; then
        {{ sh }} 'mv {{ root }}/mqtt-password.new {{ root }}/mqtt-password'
    fi
    echo "configuration in place. It takes effect on the next restart: just restart"

# The binary, the runit scripts and the probe are replaced. config.yaml and
# state.json are not touched.
[doc("Build, copy, install and verify. Safe to repeat; this is the update.")]
deploy: check build prepare
    #!/usr/bin/env -S bash -euo pipefail
    arch=$(just arch)
    local_binary="dist/{{ binary }}-linux-$arch"
    [ -f "$local_binary" ] || { echo "$local_binary was not built" >&2; exit 1; }
    just _install "$local_binary" deploy

# Download a published release on this machine, check it against the
# release's SHA256SUMS, and install it on the GX exactly as `just deploy`
# installs a local build: validate the configuration with the new binary
# first, replace atomically, install, restart, verify. The GX itself needs no
# internet access. version is a release tag, for example v0.1.0.
[doc("Install a published GitHub release on the GX, through this machine.")]
deploy-release version: prepare
    #!/usr/bin/env -S bash -euo pipefail
    version="{{ version }}"
    if [[ ! "$version" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$ ]]; then
        echo "'$version' is not a release tag such as v0.1.0" >&2
        exit 1
    fi
    arch=$(just arch)
    name="{{ binary }}-${version}-linux-${arch}"
    base="{{ release_base }}/${version}"
    work=$(mktemp -d)
    trap 'rm -rf "${work:?}"' EXIT

    echo "downloading $name.tar.gz"
    curl -fsSL -o "$work/$name.tar.gz" "$base/$name.tar.gz"
    curl -fsSL -o "$work/SHA256SUMS" "$base/SHA256SUMS"
    # Exactly the archive's own line, checked by sha256sum itself: a missing
    # or mismatching entry stops here, before anything reaches the GX.
    line=$(grep -E "^[0-9a-f]{64}  $name\.tar\.gz$" "$work/SHA256SUMS" || true)
    if [ -z "$line" ]; then
        echo "SHA256SUMS of $version has no entry for $name.tar.gz" >&2
        exit 1
    fi
    (cd "$work" && echo "$line" | sha256sum -c --quiet -)
    echo "checksum ok"

    tar -xzf "$work/$name.tar.gz" -C "$work"
    just _install "$work/$name/{{ binary }}" "$work/$name/deploy" "$version"

# The install half of deploy and deploy-release: binary_path is the executable
# to install, deploy_dir a directory holding venus-runit/ and gx-probe.sh, and
# version what the binary should report (empty: what this git tree describes).
_install binary_path deploy_dir version="": require-host
    #!/usr/bin/env -S bash -euo pipefail
    local_binary="{{ binary_path }}"
    deploy_dir="{{ deploy_dir }}"
    [ -f "$local_binary" ] || { echo "$local_binary does not exist" >&2; exit 1; }
    [ -d "$deploy_dir/venus-runit" ] || { echo "$deploy_dir/venus-runit does not exist" >&2; exit 1; }

    if ! {{ sh }} 'test -f {{ root }}/config.yaml'; then
        echo "there is no {{ root }}/config.yaml on the GX. Run 'just push-config' first." >&2
        exit 1
    fi

    echo "copying $local_binary"
    {{ sh }} 'mkdir -p {{ root }}/deploy'
    # To a temporary name first: replacing a running binary in place is what
    # produces a half-copied executable if the transfer is interrupted.
    {{ scp }} -q "$local_binary" "{{ target }}:{{ root }}/{{ binary }}.new"

    # The new binary judges the configuration before it replaces the old one.
    # A configuration the new version refuses - a setting that became
    # required, say - must not get as far as a restart: the executor would
    # exit before it could switch Dynamic ESS off, and the GX would keep
    # executing the last plan with nothing driving it.
    echo "validating the configuration with the new binary"
    if ! {{ sh }} 'chmod 755 {{ root }}/{{ binary }}.new && {{ root }}/{{ binary }}.new validate-config --config {{ root }}/config.yaml'; then
        {{ sh }} 'rm -f {{ root }}/{{ binary }}.new'
        echo "the new version does not accept {{ root }}/config.yaml; nothing was replaced. Fix local config, run 'just push-config', then deploy again." >&2
        exit 1
    fi
    {{ sh }} 'mv {{ root }}/{{ binary }}.new {{ root }}/{{ binary }}'

    echo "copying the service scripts"
    {{ scp }} -q -r "$deploy_dir/venus-runit" "{{ target }}:{{ root }}/deploy/"
    if [ -f "$deploy_dir/gx-probe.sh" ]; then
        {{ scp }} -q "$deploy_dir/gx-probe.sh" "{{ target }}:{{ root }}/deploy/"
    fi

    log_run_before=$({{ sh }} 'sha256sum {{ root }}/service/log/run 2>/dev/null | cut -d" " -f1' || true)

    echo "installing"
    {{ sh }} 'sh {{ root }}/deploy/venus-runit/install.sh'

    # multilog only reads its settings when it starts, and on Venus OS
    # 'svc -t' on the log service does not restart it. When install.sh has
    # changed the log run script, the running multilog is stopped by pid; its
    # supervisor starts it again from the new script. The pipe from the
    # executor stays open meanwhile, so no line is lost.
    log_run_after=$({{ sh }} 'sha256sum {{ root }}/service/log/run | cut -d" " -f1')
    if [ "$log_run_before" != "$log_run_after" ]; then
        echo "the log settings changed: restarting the log service"
        {{ sh }} 'pid=$(svstat /service/{{ binary }}/log | sed -n "s/.*(pid \([0-9]*\)).*/\1/p"); if [ -n "$pid" ]; then kill "$pid"; fi'
    fi

    # install.sh only writes the service directory. An already-running service
    # keeps executing the old binary until it is restarted, so without this an
    # "update" would report success while the old code is still in control.
    echo "restarting"
    if ! {{ sh }} 'svc -t /service/{{ binary }}'; then
        echo "the service could not be restarted; the GX may still be running the old binary." >&2
        exit 1
    fi
    just verify "$(sha256sum "$local_binary" | cut -d' ' -f1)" "{{ version }}"

# Check what is actually running on the GX. want_version defaults to what
# this git tree describes itself as; deploy-release passes the release tag.
verify want_sha="" want_version="": require-host
    #!/usr/bin/env -S bash -euo pipefail
    echo "== supervisor"
    {{ sh }} 'svstat /service/{{ binary }} /service/{{ binary }}/log'

    echo
    echo "== health"
    # It binds the HTTP endpoint after connecting to the broker, so a slow or
    # unreachable broker delays it by up to mqtt.connect_timeout. Poll rather
    # than guess a sleep.
    # Any HTTP response means it is up. /healthz deliberately answers non-200
    # when the executor is unhealthy - a fail-safe state is still a running
    # service, and treating it as unreachable would hide the reason.
    code=""
    for _ in $(seq 1 20); do
        code=$({{ sh }} "curl -s -o /dev/null -w '%{http_code}' -m 3 localhost:{{ http_port }}/healthz" 2>/dev/null || true)
        [ -n "$code" ] && [ "$code" != "000" ] && break
        sleep 2
    done
    if [ -z "$code" ] || [ "$code" = "000" ]; then
        echo "the executor is not answering on localhost:{{ http_port }}; gave up after 20 attempts." >&2
        echo "Look at 'just logs'." >&2
        exit 1
    fi
    echo "/healthz -> HTTP $code"
    state=$({{ sh }} "curl -s -m 5 localhost:{{ http_port }}/state")
    echo "$state" | jq -r '
        "version            " + (.status.version // "?"),
        "dry_run            " + (.config.dry_run | tostring),
        "healthy            " + (.status.healthy | tostring),
        "ready              " + (.status.ready | tostring),
        "mqtt_connected     " + (.status.mqtt_connected | tostring),
        "dynamic_ess_mode   " + (.status.dynamic_ess_mode_after | tostring),
        "slots_written      " + (.status.slots_written | tostring),
        "last_reject_reason " + (.status.last_reject_reason // "-"),
        "fallback           " + (.status.fallback // "-"),
        "last_error         " + (.status.last_error // "-")'

    echo
    # Two separate questions. The hash proves the artifact that was built is
    # the one on disk - a version string cannot, because two different builds
    # of a dirty tree carry the same one. The uptime proves the process
    # restarted, so that binary is the one in control.
    running=$(echo "$state" | jq -r '.status.version // ""')
    expected="{{ want_version }}"
    if [ -z "$expected" ]; then
        expected=$(git describe --tags --always --dirty 2>/dev/null || echo dev)
    fi
    if [ -n "{{ want_sha }}" ]; then
        remote_sha=$({{ sh }} 'sha256sum {{ root }}/{{ binary }}' | cut -d' ' -f1)
        if [ "$remote_sha" != "{{ want_sha }}" ]; then
            echo "the binary on the GX is not the one just built." >&2
            echo "  built: {{ want_sha }}" >&2
            echo "  on GX: $remote_sha" >&2
            exit 1
        fi
        echo "binary on the GX matches the build"
        up=$({{ sh }} 'svstat /service/{{ binary }}' | grep -oE '[0-9]+ seconds' | grep -oE '[0-9]+' || echo 99999)
        if [ "$up" -gt 300 ]; then
            echo "the service has been up ${up}s, so it did not restart onto the new binary." >&2
            exit 1
        fi
        echo "restarted ${up}s ago, so that is what is running"
    fi
    if [ "${running%% *}" != "$expected" ]; then
        echo "the GX reports version '$running' but '$expected' was expected." >&2
        exit 1
    fi
    echo "running $running"

    if echo "$state" | jq -e '.config.dry_run' >/dev/null; then
        echo
        echo "dry run: nothing is being written to the GX. 'just go-live yes' changes that."
    fi

# Show the status snapshot as JSON.
status: require-host
    {{ sh }} "curl -s -m 5 localhost:{{ http_port }}/state" | jq .

# Show the plan the executor last built.
plan: require-host
    {{ sh }} "curl -s -m 5 localhost:{{ http_port }}/last-plan" | jq .

# Consecutive steps with the same power, intent and window are merged into
# one line. Times are in this machine's local time zone. kW is the planned
# battery power, positive when discharging. window is what is written to the
# GX: zero-exchange (a SELFCONSUME window: the battery holds the grid at zero
# and absorbs what the forecast got wrong), targetsoc, or targetsoc for a step
# the optimiser flagged for zero exchange that the executor declined, with
# the reason.
[doc("Show the plan as a table, in local time.")]
schedule: require-host
    #!/usr/bin/env -S bash -euo pipefail
    {{ sh }} "curl -s -m 5 localhost:{{ http_port }}/last-plan" | jq -r '
        def t: sub("\\.[0-9]+"; "") | fromdateiso8601;
        def window:
            if .zero_exchange then "zero-exchange"
            elif .top_off then "targetsoc (top-off)"
            elif (.zero_exchange_declined // "") != "" then "targetsoc (zero-exchange declined: \(.zero_exchange_declined))"
            else (["targetsoc", "selfconsume", "probattery", "progrid"][.strategy] // "strategy \(.strategy)")
            end;
        def key: [(.battery_kw * 10 | round), .intent, window];
        (.steps // []) as $s
        | if ($s | length) == 0 then "no plan has been built yet" else
          (reduce $s[] as $x ([];
              if length > 0 and (.[-1].key == ($x | key)) then
                  .[-1].end = (($x.start | t) + $x.duration / 1e9) | .[-1].soc_end = $x.soc_end
              else
                  . + [{key: ($x | key), start: ($x.start | t), end: (($x.start | t) + $x.duration / 1e9),
                        kw: $x.battery_kw, intent: $x.intent, window: ($x | window),
                        soc_start: $x.soc_start, soc_end: $x.soc_end}]
              end))
          | (["from", "to", "kW", "intent", "soc", "window"] | @tsv),
            (.[] | [(.start | strflocaltime("%a %H:%M")), (.end | strflocaltime("%H:%M")),
                    (.kw * 10 | round / 10), .intent,
                    "\(.soc_start | round)% -> \(.soc_end | round)%", .window] | @tsv)
          end' | column -t -s $'\t'

# Follow the log. runit timestamps are tai64n, so decode them where possible.
logs: require-host
    {{ sh }} 'tail -F /var/log/{{ binary }}/current | tai64nlocal 2>/dev/null || tail -F /var/log/{{ binary }}/current'

# Print the last lines of the log and exit, rather than following it.
log-tail lines="40": require-host
    {{ sh }} 'tail -n {{ lines }} /var/log/{{ binary }}/current | tai64nlocal 2>/dev/null || tail -n {{ lines }} /var/log/{{ binary }}/current'

# Restart the service.
restart: require-host
    {{ sh }} 'svc -t /service/{{ binary }}'
    @echo "restarted"

# It writes nothing while stopped, and the schedule it last wrote stays on the
# GX until it goes stale.
[doc("Stop the service.")]
stop: require-host
    {{ sh }} 'svc -d /service/{{ binary }}'
    @echo "stopped"

# Start the service.
start: require-host
    {{ sh }} 'svc -u /service/{{ binary }}'
    @echo "started"

# Stop the executor writing anything, without stopping the service.
override-disable: require-host
    {{ sh }} "curl -sf -m 5 -X POST localhost:{{ http_port }}/override/disable"
    @echo "override set: the executor writes nothing until it is cleared"

# Clear the manual override.
override-enable: require-host
    {{ sh }} "curl -sf -m 5 -X POST localhost:{{ http_port }}/override/enable"
    @echo "override cleared"

# Read docs/SAFETY.md first. Requires the literal argument 'yes'.
[doc("Turn the dry run off, so the executor starts writing to the GX.")]
go-live confirm="": require-host
    #!/usr/bin/env -S bash -euo pipefail
    if [ "{{ confirm }}" != "yes" ]; then
        echo "This makes the executor write to a live battery system." >&2
        echo "Read docs/SAFETY.md, then run: just go-live yes" >&2
        exit 1
    fi
    if [ ! -f "{{ config_file }}" ]; then
        echo "no configuration at {{ config_file }}" >&2
        exit 1
    fi
    if ! grep -qE '^[[:space:]]*dry_run:[[:space:]]*true' "{{ config_file }}"; then
        echo "{{ config_file }} does not have 'dry_run: true' to change." >&2
        exit 1
    fi
    sed -i -E 's/^([[:space:]]*)dry_run:[[:space:]]*true/\1dry_run: false/' "{{ config_file }}"
    echo "set dry_run: false in {{ config_file }}"
    just push-config
    just restart
    just verify

# Put the dry run back on.
go-dry: require-host
    #!/usr/bin/env -S bash -euo pipefail
    if ! grep -qE '^[[:space:]]*dry_run:[[:space:]]*false' "{{ config_file }}"; then
        echo "{{ config_file }} does not have 'dry_run: false' to change." >&2
        exit 1
    fi
    sed -i -E 's/^([[:space:]]*)dry_run:[[:space:]]*false/\1dry_run: true/' "{{ config_file }}"
    echo "set dry_run: true in {{ config_file }}"
    just push-config
    just restart
    just verify

# Remove the service. Leaves the binary, configuration, state and logs alone.
uninstall: require-host
    {{ sh }} 'sh {{ root }}/deploy/venus-runit/uninstall.sh'
