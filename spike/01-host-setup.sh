#!/bin/sh
# Prepare a FreeBSD 15 host for angelcloud jails. Run as root, then reboot.
#
# Jails are routed, not bridged: each jail gets a point-to-point /31 on its own epair,
# so every packet a jail sends arrives "in on" that jail's host-side interface, where pf
# can filter it. (On a bridge, traffic routed through the host only shows up on the
# bridge interface, so per-jail rules never see it.)
#
# Set DEV_VM=1 on a VM behind the macOS NAT resolver, which breaks DNSSEC validation.
set -eu

EXT_IF=${EXT_IF:-vtnet0}
PLAT_NET=100.96.1.0/24          # this runner's instance subnet, split into /31s
RESOLVER=100.96.0.53            # same address on every runner, on lo1
ARC_MAX=$((512 * 1024 * 1024))

backup() { [ -e "$1" ] && [ ! -e "$1.orig" ] && cp -p "$1" "$1.orig" || true; }

# rctl needs a boot-time tunable.
grep -q '^kern.racct.enable=' /boot/loader.conf || echo 'kern.racct.enable=1' >> /boot/loader.conf
grep -q '^dummynet_load=' /boot/loader.conf || echo 'dummynet_load="YES"' >> /boot/loader.conf
kldload dummynet 2>/dev/null || true

backup /etc/sysctl.conf.local
cat > /etc/sysctl.conf.local <<EOF
security.bsd.see_other_uids=0
security.bsd.unprivileged_read_msgbuf=0
kern.coredump=0
vfs.zfs.arc.max=$ARC_MAX
EOF

sysrc pf_enable=YES gateway_enable=YES local_unbound_enable=YES synchronous_dhclient=YES
sysrc cloned_interfaces+=lo1
sysrc ifconfig_lo1="inet $RESOLVER/32"

backup /etc/pf.conf
cat > /etc/pf.conf <<EOF
ext_if   = "$EXT_IF"
plat_net = "$PLAT_NET"
resolver = "$RESOLVER"
table <private> const { 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 169.254.0.0/16, 100.64.0.0/10 }

set skip on lo0
nat on \$ext_if inet from \$plat_net to any -> (\$ext_if)

pass all                # host traffic is not restricted here
block log on angel      # default deny on every jail's host-side interface

# Shared jail policy lives in the main ruleset: tables defined here are not visible
# from inside the per-jail anchors.
block in quick log on angel from urpf-failed      # anti-spoofing: source must route back out the same epair
pass  in quick on angel proto { udp tcp } to \$resolver port 53
block in quick log on angel to <private>
anchor "angel/*"
EOF

backup /etc/devfs.rules
cat > /etc/devfs.rules <<'EOF'
[angel_jail=10]
add include $devfsrules_hide_all
add include $devfsrules_unhide_basic
EOF

# Secrets and config live on tmpfs, never on ZFS.
install -d -m 0700 /var/run/angel
grep -q '/var/run/angel' /etc/fstab || echo 'tmpfs	/var/run/angel	tmpfs	rw,mode=0700	0	0' >> /etc/fstab
install -d -m 0700 /var/log/angel /var/log/angel/jails /var/db/angel/jails /usr/local/libexec/angel

zfs list zroot/angelcloud >/dev/null 2>&1 || zfs create -o compression=zstd -o atime=off -o setuid=off zroot/angelcloud
for d in templates builds instances; do
	zfs list zroot/angelcloud/$d >/dev/null 2>&1 || zfs create zroot/angelcloud/$d
done

# DNS for jails: local_unbound on the fixed resolver address.
[ -e /var/unbound/unbound.conf ] || service local_unbound setup
{
	echo "server:"
	echo "	interface: 127.0.0.1"
	echo "	interface: $RESOLVER"
	echo "	access-control: 100.96.0.0/11 allow"
	if [ "${DEV_VM:-0}" = 1 ]; then
		echo "	module-config: \"iterator\""
	fi
} > /var/unbound/conf.d/angel.conf
if [ "${DEV_VM:-0}" = 1 ]; then
	grep -q name_server_blacklist /etc/resolvconf.conf || echo 'name_server_blacklist="fe80::*"' >> /etc/resolvconf.conf
	resolvconf -u
fi

echo "host setup done; reboot to enable rctl, dummynet, pf and lo1"
