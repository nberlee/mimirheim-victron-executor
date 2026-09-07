#!/bin/sh
# Remove the mimirheim-victron-executor service from Venus OS.
#
# This stops the service, removes the /service symlink and the boot hook, and
# leaves /data/mimirheim-victron-executor (binary, configuration, state, logs)
# in place. It does not change any Victron setting: see the rollback section
# of docs/INSTALL_VENUS.md for how to hand the schedule back to VRM or to
# switch Dynamic ESS off.
set -e

ROOT=/data/mimirheim-victron-executor
SERVICE_NAME=mimirheim-victron-executor
SERVICE_LINK="/service/$SERVICE_NAME"
RC_LOCAL=/data/rc.local
HOOK="$ROOT/deploy/venus-runit/install.sh --quiet"

if [ -L "$SERVICE_LINK" ] || [ -e "$SERVICE_LINK" ]; then
	echo "stopping the service"
	svc -d "$SERVICE_LINK" 2>/dev/null || true
	svc -d "$SERVICE_LINK/log" 2>/dev/null || true
	echo "removing $SERVICE_LINK"
	rm -f "$SERVICE_LINK"
fi

# Keep it stopped even if something re-creates the symlink.
if [ -d "$ROOT/service" ]; then
	touch "$ROOT/service/down"
fi

if [ -f "$RC_LOCAL" ] && grep -qxF "$HOOK" "$RC_LOCAL"; then
	echo "removing the boot hook from $RC_LOCAL"
	tmp=$(mktemp)
	grep -vxF "$HOOK" "$RC_LOCAL" > "$tmp"
	cat "$tmp" > "$RC_LOCAL"
	rm -f "$tmp"
fi

echo ""
echo "uninstalled. The executor no longer writes anything."
echo "The last schedule it wrote is still in /Settings/DynamicEss/Schedule/*"
echo "and the mode is still whatever it left behind. To clear it:"
echo "  dbus -y com.victronenergy.settings /Settings/DynamicEss/Mode GetValue"
echo "  dbus -y com.victronenergy.settings /Settings/DynamicEss/Mode SetValue %0"
echo "See docs/INSTALL_VENUS.md for the full rollback."
