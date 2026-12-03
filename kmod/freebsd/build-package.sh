#!/bin/sh
# Build the FreeBSD-kernel-kkernel package.
#
# Usage: build-package.sh <src tree> <output dir> [build number]
#
# The source tree must already have resource-view-<release>.patch applied. KKERNEL
# (GENERIC with mac_angelcloud built in among its modules) is built, installed into a
# staging directory as /boot/kernel.KKERNEL, and packaged so it sits beside the stock
# kernel's /boot/kernel. The package lands in <output dir>/All, versioned from the
# tree's newvers.sh, e.g. 15.1p8, with _<build number> appended when one is given.
set -eu

kmod=$(cd "$(dirname "$0")/.." && pwd)
src=$(cd "$1" && pwd)
mkdir -p "$2"
out=$(cd "$2" && pwd)
build=${3:-}
machine=$(uname -m)

mkdir -p "$src/sys/security/mac_angelcloud" "$src/sys/modules/mac_angelcloud"
cp "$kmod/mac_angelcloud.c" "$src/sys/security/mac_angelcloud/"
cp "$kmod/freebsd/mac_angelcloud.Makefile" "$src/sys/modules/mac_angelcloud/Makefile"
cp "$kmod/freebsd/KKERNEL" "$src/sys/$machine/conf/KKERNEL"

eval "$(grep -E '^(REVISION|BRANCH)=' "$src/sys/conf/newvers.sh")"
case $BRANCH in
RELEASE) version=$REVISION ;;
RELEASE-p*) version=$REVISION${BRANCH#RELEASE-} ;;
*) echo "$src is $REVISION-$BRANCH, not a release or patch level" >&2; exit 1 ;;
esac
[ -z "$build" ] || version=${version}_$build

export MAKEOBJDIRPREFIX="${MAKEOBJDIRPREFIX:-$out/obj}"
make -C "$src" -j"$(sysctl -n hw.ncpu)" buildkernel KERNCONF=KKERNEL MODULES_EXTRA=mac_angelcloud

stage=$out/stage
rm -rf "$stage"
mkdir -p "$stage"
make -C "$src" installkernel KERNCONF=KKERNEL MODULES_EXTRA=mac_angelcloud \
    INSTKERNNAME=kernel.KKERNEL DESTDIR="$stage" WITHOUT_KERNEL_SYMBOLS=yes
test -f "$stage/boot/kernel.KKERNEL/kernel"
test -f "$stage/boot/kernel.KKERNEL/mac_angelcloud.ko"

# Only the kernel directory: installkernel also stages files owned by other base
# packages, such as /boot/dtb on arm64.
(cd "$stage" && find boot/kernel.KKERNEL -type f | sort | sed 's|^|/|') >"$out/plist"
echo "@dir /boot/kernel.KKERNEL" >>"$out/plist"
cat >"$out/manifest.ucl" <<EOF
name: "FreeBSD-kernel-kkernel"
origin: "base"
version: "$version"
comment: "FreeBSD kernel with the jail resource view"
desc: "GENERIC with the jail resource-view patch and its MAC policy, installed as /boot/kernel.KKERNEL beside the stock kernel. Boot it with kernel=\"kernel.KKERNEL\" in loader.conf."
maintainer: "root@localhost"
www: "https://www.freebsd.org"
prefix: "/"
licenselogic: "single"
licenses: ["BSD2CLAUSE"]
categories: ["base"]
scripts: {
  post-install: "/usr/sbin/kldxref /boot/kernel.KKERNEL"
}
EOF
mkdir -p "$out/All"
pkg create -M "$out/manifest.ucl" -p "$out/plist" -r "$stage" -o "$out/All"
ls "$out/All/FreeBSD-kernel-kkernel-$version.pkg"
