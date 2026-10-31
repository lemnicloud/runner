#!/bin/sh
# Build the node template from pkgbase. Run as root.
set -eu

NAME=node
VERSION=1
DS=zroot/angelcloud/templates/$NAME
ROOT=/zroot/angelcloud/templates/$NAME
PKG="pkg --rootdir $ROOT -o ABI=$(pkg config abi) -o OSVERSION=$(uname -U)"

zfs create -p "$DS"

# pkg verifies signatures with keys inside the root.
install -d "$ROOT/usr/share/keys"
cp -R /usr/share/keys/pkg* "$ROOT/usr/share/keys/"

$PKG install -y --repository FreeBSD-base FreeBSD-set-minimal-jail FreeBSD-libexecinfo
$PKG install -y --repository FreeBSD-ports node24 npm-node24

pw -R "$ROOT" useradd svc -u 1000 -d /srv/service -s /usr/sbin/nologin -c "angelcloud service"
install -d -o 1000 -g 1000 "$ROOT/srv/service"
install -d "$ROOT/run/angel" "$ROOT/var/log/angel"
echo "nameserver 100.96.0.53" > "$ROOT/etc/resolv.conf"

# Jails never run /etc/rc, so the ldconfig hints rc.d would create at boot must be baked in,
# or node can't find its shared libraries in /usr/local/lib.
chroot "$ROOT" /sbin/ldconfig -elf /lib /usr/lib /usr/local/lib

zfs snapshot "$DS@$VERSION"
zfs set readonly=on "$DS"
zfs list -o name,used,refer "$DS" "$DS@$VERSION"
