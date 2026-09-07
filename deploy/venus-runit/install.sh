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

# A configuration that cannot be parsed must not reach the supervisor. This
# does not judge what the configuration asks for: an operator who has set
# victron.dry_run to false has said what they want, and SAFETY.md is where
# that decision is explained.
if ! "$ROOT/$SERVICE_NAME" validate-config --config "$ROOT/config.yaml" >/dev/null; then
	echo "error: $ROOT/config.yaml is not valid. Run:"
	echo "  $ROOT/$SERVICE_NAME validate-config --config $ROOT/config.yaml"
	exit 1
fi

log "installing the service directory in $SERVICE_DIR"
mkdir -p "$SERVICE_DIR/log"

# Each script is written beside its target and moved into place, so that a
# full filesystem or an interrupted install cannot leave the supervisor with a
# truncated run script - which would stop the service from starting at all.
install_script() { # install_script <source> <destination>
	cp "$1" "$2.new"
	chmod 755 "$2.new"
	mv "$2.new" "$2"
}
install_script "$HERE/run" "$SERVICE_DIR/run"
install_script "$HERE/finish" "$SERVICE_DIR/finish"
install_script "$HERE/log-run" "$SERVICE_DIR/log/run"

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
	printf '#!/bin/sh\n' > "$RC_LOCAL"
fi
chmod 755 "$RC_LOCAL"
# A file whose last line has no newline would otherwise get the hook appended
# to the end of that command.
if [ -s "$RC_LOCAL" ] && [ -n "$(tail -c 1 "$RC_LOCAL")" ]; then
	printf '\n' >> "$RC_LOCAL"
fi
# Anchored, so that the hook mentioned in a comment or inside a longer command
# is not mistaken for an installed one - and, in uninstall.sh, not deleted.
if ! grep -qxF "$HOOK" "$RC_LOCAL"; then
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
