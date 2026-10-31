#!/bin/sh
# Start an instance of a built release as a VNET jail.
# Usage: [ENTRYPOINT='node server.js'] 04-instance.sh <instance> <index> <release> [memory-MB] [cpu-percent]
# The memory and CPU arguments are spike test values, not tier definitions.
set -eu
. "$(dirname "$0")/lib.sh"

ID=$1
IDX=$2
REL=$3
MEM_MB=${4:-256}
CPU_PCT=${5:-25}
PORT=3000
IP=$(jail_ip "$IDX")
ENTRYPOINT=${ENTRYPOINT:-npm run start}
DS=zroot/angelcloud/instances/$ID
ROOT=/$DS
RUN=/var/run/angel/$ID/run      # mounted read-only at /run/angel
LOG=/var/log/angel/$ID          # mounted read-write at /var/log/angel, root-only
CONF=/var/db/angel/jails/$ID.conf
HEAP_MB=$((MEM_MB * 3 / 4))

zfs clone "zroot/angelcloud/builds/$REL@built" "$DS"
install -d -m 0755 "$RUN"
install -d -m 0700 "$LOG"

cat > "$RUN/config.json" <<EOF
{"instance": "$ID", "port": $PORT, "values": {"greeting": "hello from config"}}
EOF

cat > "$RUN/start.sh" <<EOF
set -e
echo "start \$(date +%s)" >> /var/log/angel/order.log
$(jail_net_cmd "$IDX")
cd /srv/service
/usr/sbin/daemon -r -R 2 -H -u svc -t svc-$ID \\
	-P /var/run/svc.pid -p /var/run/svc.child.pid -o /var/log/angel/service.log \\
	/usr/bin/env -i HOME=/srv/service PATH=/usr/local/bin:/usr/bin:/bin \\
		NODE_OPTIONS=--max-old-space-size=$HEAP_MB \\
	/bin/sh -c '$ENTRYPOINT'
EOF

cat > "$RUN/stop.sh" <<'EOF'
pid=$(cat /var/run/svc.pid 2>/dev/null) || exit 0
kill -TERM "$pid" 2>/dev/null || exit 0
i=0
while kill -0 "$pid" 2>/dev/null && [ $i -lt 25 ]; do sleep 1; i=$((i + 1)); done
EOF

cat > "/var/run/angel/$ID/limits" <<EOF
pcpu:deny=$CPU_PCT
memoryuse:sigkill=${MEM_MB}M
memoryuse:devctl=$((MEM_MB * 9 / 10))M
coredumpsize:deny=0
maxproc:deny=256
openfiles:deny=4096
EOF

cat > /usr/local/libexec/angel/rctl-apply <<'EOF'
#!/bin/sh
# rctl-apply <instance>: apply the instance's limits (runs from exec.created).
set -eu
echo "rctl $(date +%s)" >> "/var/log/angel/$1/order.log"
while read -r rule; do
	rctl -a "jail:$1:$rule"
done < "/var/run/angel/$1/limits"
EOF
chmod 0755 /usr/local/libexec/angel/rctl-apply

cat > "/var/db/angel/jails/$ID.fstab" <<EOF
$RUN	$ROOT/run/angel	nullfs	ro	0	0
$LOG	$ROOT/var/log/angel	nullfs	rw	0	0
EOF

cat > "$CONF" <<EOF
$ID {
	path = "$ROOT";
	host.hostname = "$ID";
	persist;

	vnet;
	vnet.interface = "aj${IDX}b";

	mount.devfs;
	devfs_ruleset = 10;
	mount.fstab = "/var/db/angel/jails/$ID.fstab";
	enforce_statfs = 2;

	securelevel = 2;
	children.max = 0;
	allow.set_hostname = 0;   allow.raw_sockets = 0;   allow.mount = 0;
	allow.chflags = 0;        allow.mlock = 0;         allow.socket_af = 0;
	allow.reserved_ports = 0; allow.read_msgbuf = 0;   allow.unprivileged_proc_debug = 0;
	sysvmsg = disable;  sysvsem = disable;  sysvshm = disable;

	exec.clean;
	exec.created    = "/usr/local/libexec/angel/rctl-apply $ID";
	exec.start      = "/bin/sh /run/angel/start.sh";
	exec.stop       = "/bin/sh /run/angel/stop.sh";
	stop.timeout    = 30;
	exec.poststop   = "/sbin/ifconfig aj${IDX}a destroy";
	exec.consolelog = "/var/log/angel/jails/$ID.console";
}
EOF

net_up "$IDX"
load_anchor "$ID" "$IDX" instance "$PORT"
jail -f "$CONF" -c "$ID"
echo "started $ID at $IP:$PORT"
