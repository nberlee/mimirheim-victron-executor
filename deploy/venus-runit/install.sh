#!/bin/sh
# Install mimirheim-victron-executor as a supervised service on Venus OS.
#
# The install is idempotent: running it again repairs the service directory
# and the symlinks without touching the configuration or the state file. It
# is also what /data/rc.local calls after a firmware update, because a
# firmware update wipes /service.
#
# Nothing outside /data is modified permanently: the only thing placed
# elsewhere is the /service symlink, which the supervisor needs and which the
# firmware recreates from /data/rc.local on the next boot.
set -e

ROOT=/data/mimirheim-victron-executor
SERVICE_NAME=mimirheim-victron-executor
SERVICE_DIR="$ROOT/service"
SERVICE_LINK="/service/$SERVICE_NAME"
RC_LOCAL=/data/rc.local
HERE=$(cd "$(dirname "$0")" && pwd)

QUIET=0
[ "$1" = "--quiet" ] && QUIET=1
log() { [ "$QUIET" = "1" ] || echo "$@"; }

if [ ! -x "$ROOT/$SERVICE_NAME" ]; then
	echo "error: $ROOT/$SERVICE_NAME is missing or not executable."
	echo "Copy the binary for this device's architecture there first:"
	echo "  uname -m  ->  armv7l needs the linux-armv7 build, aarch64 the linux-arm64 build"
	exit 1
fi

if [ ! -f "$ROOT/config.yaml" ]; then
	echo "error: $ROOT/config.yaml is missing. Copy deploy/example-config.yaml there and edit it."
	exit 1
fi

# Refuse to install a configuration that would write to the GX before it has
# been reviewed once in dry-run mode.
if ! "$ROOT/$SERVICE_NAME" validate-config --config "$ROOT/config.yaml" >/dev/null; then
	echo "error: $ROOT/config.yaml is not valid. Run:"
	echo "  $ROOT/$SERVICE_NAME validate-config --config $ROOT/config.yaml"
	exit 1
fi

log "installing the service directory in $SERVICE_DIR"
mkdir -p "$SERVICE_DIR/log"
cp "$HERE/run" "$SERVICE_DIR/run"
cp "$HERE/finish" "$SERVICE_DIR/finish"
cp "$HERE/log-run" "$SERVICE_DIR/log/run"
chmod 755 "$SERVICE_DIR/run" "$SERVICE_DIR/finish" "$SERVICE_DIR/log/run"

# A "down" file would keep the service stopped after installing; remove any
# leftover from a previous uninstall.
rm -f "$SERVICE_DIR/down"

log "linking $SERVICE_LINK"
if [ -L "$SERVICE_LINK" ] || [ -e "$SERVICE_LINK" ]; then
	rm -f "$SERVICE_LINK"
fi
ln -s "$SERVICE_DIR" "$SERVICE_LINK"

# /service is recreated by the firmware on every update, so the symlink has to
# be re-established at boot from /data/rc.local, which does survive.
HOOK="$ROOT/deploy/venus-runit/install.sh --quiet"
if [ ! -f "$RC_LOCAL" ]; then
	log "creating $RC_LOCAL"
	printf '#!/bin/bash\n' > "$RC_LOCAL"
fi
chmod 755 "$RC_LOCAL"
if ! grep -qF "$HOOK" "$RC_LOCAL"; then
	log "adding the boot hook to $RC_LOCAL"
	printf '%s\n' "$HOOK" >> "$RC_LOCAL"
else
	log "the boot hook is already in $RC_LOCAL"
fi

log ""
log "installed. Useful commands:"
log "  svstat $SERVICE_LINK                     # is it running?"
log "  svc -d $SERVICE_LINK                     # stop"
log "  svc -u $SERVICE_LINK                     # start"
log "  svc -t $SERVICE_LINK                     # restart"
log "  tail -F /var/log/$SERVICE_NAME/current   # logs"
log "  curl -s localhost:8097/state | head -40  # status"
