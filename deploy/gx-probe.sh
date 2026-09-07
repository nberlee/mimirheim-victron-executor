#!/bin/sh
# Read-only probe of a Victron GX device.
#
# It writes nothing and changes nothing. It answers the questions this
# executor cannot answer from the upstream sources alone: which architecture
# the userland is, whether the Dynamic ESS settings exist, whether they can be
# read as a group, what the battery power limits currently hold, and which
# ESS/BatteryLife state the system is in.
#
# Usage, on the GX:
#   sh /data/mimirheim-victron-executor/deploy/gx-probe.sh
#
# Or from a workstation:
#   ssh root@<gx> 'sh -s' < deploy/gx-probe.sh

S=com.victronenergy.settings
SYS=com.victronenergy.system
DESS=com.victronenergy.dynamicess

get() { # get <service> <path>
	printf '%-56s ' "$1$2"
	dbus -y "$1" "$2" GetValue 2>&1 | cut -c1-400
	printf '\n'
}

echo "=== platform ==="
printf '%-56s %s\n' "uname -m" "$(uname -m)"
printf '%-56s %s\n' "uname -r" "$(uname -r)"
printf '%-56s %s\n' "version" "$(cat /opt/victronenergy/version 2>/dev/null | head -n 1)"
printf '%-56s %s\n' "machine" "$(cat /etc/venus/machine 2>/dev/null)"

echo
echo "=== d-bus services ==="
dbus -y 2>/dev/null | tr ',' '\n' | tr -d ' "[]' | grep -E 'victronenergy' | sort | head -n 40

echo
echo "=== group read (the fast path this executor prefers) ==="
echo "-- /Settings/DynamicEss GetValue (expect a dictionary of every setting below it)"
dbus -y $S /Settings/DynamicEss GetValue 2>&1 | cut -c1-3000
printf '\n'
echo "-- /Settings/DynamicEss/Schedule/0 GetValue"
dbus -y $S /Settings/DynamicEss/Schedule/0 GetValue 2>&1 | cut -c1-800
printf '\n'

echo
echo "=== dynamic ess settings ==="
for p in Mode BatteryCapacity SystemEfficiency BatteryChargeLimit BatteryDischargeLimit \
	GridImportLimit GridExportLimit FullChargeInterval FullChargeDuration OperatingMode \
	DisableEvcsControl LastRunVersion; do
	get $S "/Settings/DynamicEss/$p"
done

echo
echo "=== schedule slots 0, 1 and 47 ==="
for i in 0 1 47; do
	for f in Start Duration TargetSoc Soc AllowGridFeedIn Restrictions Strategy Flags ToEVBattery; do
		get $S "/Settings/DynamicEss/Schedule/$i/$f"
	done
done

echo
echo "=== dynamic ess process ==="
for p in /Active /ErrorCode /ReactiveStrategy /Strategy /Capabilities /NumberOfSchedules \
	/WorkingSocPrecision /TargetSoc /MinimumSoc /ChargeRate /Ready /LastScheduledStart /LastScheduledEnd; do
	get $DESS "$p"
done

echo
echo "=== system, ess and battery ==="
get $SYS /Dc/Battery/Soc
get $SYS /Dc/Battery/Power
get $SYS /Dc/Battery/Voltage
get $SYS /Control/ActiveSocLimit
get $SYS /Control/EssState
get $SYS /Ac/Grid/L1/Power
get $S /Settings/Ess/MinimumSocLimit
get $S /Settings/Ess/Mode
get $S /Settings/CGwacs/BatteryLife/State
get $S /Settings/CGwacs/BatteryLife/MinimumSocLimit
get $S /Settings/CGwacs/Hub4Mode
get $S /Settings/CGwacs/MaxChargePower
get $S /Settings/CGwacs/MaxDischargePower
get $S /Settings/SystemSetup/MaxChargeVoltage

echo
echo "=== service supervision ==="
ls /service 2>/dev/null | tr '\n' ' '
printf '\n'
printf '%-56s %s\n' "/data/rc.local" "$(test -f /data/rc.local && echo present || echo absent)"
test -f /data/rc.local && sed -n 1,20p /data/rc.local

echo
echo "=== done, nothing was written ==="
