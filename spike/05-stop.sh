#!/bin/sh
# Stop and destroy an instance. Usage: 05-stop.sh <instance>
set -u
ID=$1
CONF=/var/db/angel/jails/$ID.conf

jail -f "$CONF" -r "$ID"
rctl -r "jail:$ID" 2>/dev/null
pfctl -a "angel/$ID" -F rules 2>/dev/null
zfs destroy "zroot/angelcloud/instances/$ID"
rm -rf "/var/run/angel/$ID" "/var/log/angel/$ID" "$CONF" "/var/db/angel/jails/$ID.fstab"
echo "destroyed $ID"
