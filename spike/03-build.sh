#!/bin/sh
# Build a release: clone the template, unpack the app, run the build command in a build jail.
# Usage: 03-build.sh <release> <app.tar>
set -eu
. "$(dirname "$0")/lib.sh"

REL=$1
TAR=$2
IDX=${BUILD_INDEX:-100}
TEMPLATE=zroot/angelcloud/templates/node@1
DS=zroot/angelcloud/builds/$REL
ROOT=/$DS
J=b-$REL
# Spike-only build limits, not a tier definition.
BUILD_MEM=${BUILD_MEM:-1024M}
BUILD_PCPU=${BUILD_PCPU:-100}

zfs clone "$TEMPLATE" "$DS"
tar -xf "$TAR" -C "$ROOT/srv/service"
chown -R 1000:1000 "$ROOT/srv/service"

net_up "$IDX"
load_anchor "$J" "$IDX" build
# A conf file (not command-line parameters) so that jail -r also unmounts devfs.
CONF=/var/db/angel/jails/$J.conf
{
	echo "$J {"
	echo "	path = \"$ROOT\"; host.hostname = \"$J\"; persist;"
	echo "	vnet; vnet.interface = \"aj${IDX}b\";"
	echo "	mount.devfs; devfs_ruleset = 10;"
	for p in $JAIL_RESTRICTIONS; do echo "	$p;"; done
	echo "}"
} > "$CONF"
jail -f "$CONF" -c "$J"
rctl -a "jail:$J:swapuse:deny=$BUILD_MEM"
rctl -a "jail:$J:pcpu:deny=$BUILD_PCPU"

jexec "$J" /bin/sh -c "$(jail_net_cmd "$IDX")"

started=$(date +%s)
if jexec -l -U svc "$J" /bin/sh -c 'cd /srv/service && npm install --no-audit --no-fund'; then
	ok=1
else
	ok=0
fi
echo "build took $(( $(date +%s) - started ))s"

jail -f "$CONF" -r "$J"
rm -f "$CONF"
rctl -r "jail:$J" || true
pfctl -a "angel/$J" -F rules 2>/dev/null
ifconfig "aj${IDX}a" destroy

if [ "$ok" = 1 ]; then
	rm -rf "$ROOT/srv/service/.npm"
	zfs snapshot "$DS@built"
	zfs set readonly=on "$DS"
	zfs list -o name,used,refer "$DS" "$DS@built"
else
	zfs destroy "$DS"
	echo "build failed" >&2
	exit 1
fi
