#!/bin/sh
# Stage the resource-view kernel in a new boot environment.
#
# Usage: stage-kernel.sh <kmod dir> <work dir>
#
# Builds KKERNEL from the FreeBSD commit pinned in resource-view-<release>.source with
# resource-view-<release>.patch applied, builds mac_angelcloud against it with the
# resource view, and installs both into a boot environment named after a hash of those
# inputs. The last line of output is that boot environment's name. Nothing is built when
# it already exists. Activating it is left to the caller.
set -eu

kmod=$1
work=$2
userland=$(freebsd-version -u)
release=${userland%%-*}
pin=$kmod/freebsd/resource-view-$release.source
patch=$kmod/freebsd/resource-view-$release.patch
conf=$kmod/freebsd/KKERNEL
repo=${SRC_REPO:-https://git.freebsd.org/src.git}

if [ ! -f "$pin" ] || [ ! -f "$patch" ]; then
	echo "no resource-view kernel patch for FreeBSD $release" >&2
	exit 1
fi
read -r version commit <"$pin"
if [ "$version" != "$userland" ]; then
	echo "userland is $userland but the resource-view patch is pinned to $version;" \
	    "pin and test the patch for $userland" >&2
	exit 1
fi

key=$(cat "$pin" "$patch" "$conf" "$kmod/mac_angelcloud.c" "$kmod/Makefile" "$0" |
    sha256 -q | cut -c1-10)
be="kkernel-${version#*-RELEASE-}-$key"
if bectl list -H | cut -f1 | grep -qx "$be"; then
	echo "$be"
	exit 0
fi

mkdir -p "$work"
tree=$work/tree
obj=$work/obj
log=$work/build.log
rm -rf "$tree" "$obj" "$work/module"
cleanup() {
	bectl umount "$be-staging" >/dev/null 2>&1 || true
	rm -rf "$tree" "$obj" "$work/module"
}
trap cleanup EXIT

# A shallow fetch of the pinned commit, exported without .git so the patched tree
# isn't reported as a modified checkout.
if [ ! -d "$work/src.git" ]; then
	git init -q --bare "$work/src.git"
fi
git -C "$work/src.git" fetch -q --depth 1 "$repo" "$commit"
mkdir "$tree"
git -C "$work/src.git" archive "$commit" | tar -xf - -C "$tree"

(cd "$tree" && patch -s -p1 -F 0 <"$patch")
if find "$tree" -name '*.rej' | grep -q .; then
	echo "$patch does not apply cleanly to $version" >&2
	exit 1
fi
machine=$(uname -m)
cp "$conf" "$tree/sys/$machine/conf/KKERNEL"

ncpu=$(sysctl -n hw.ncpu)
if ! env MAKEOBJDIRPREFIX="$obj" nice -n 15 make -C "$tree" -j"$ncpu" \
    buildkernel KERNCONF=KKERNEL >"$log" 2>&1; then
	tail -n 40 "$log" >&2
	exit 1
fi
kernobj=$obj$tree/$machine.$(uname -p)/sys/KKERNEL

mkdir "$work/module"
cp "$kmod/mac_angelcloud.c" "$kmod/Makefile" "$work/module/"
make -C "$work/module" SYSDIR="$tree/sys" KERNBUILDDIR="$kernobj" \
    ANGELCLOUD_RESOURCE_VIEW=yes >>"$log" 2>&1 || { tail -n 40 "$log" >&2; exit 1; }

# Install under a temporary name, renamed only once complete.
staging=$be-staging
if bectl list -H | cut -f1 | grep -qx "$staging"; then
	bectl destroy -F "$staging"
fi
bectl create "$staging"
mnt=$(bectl mount "$staging")
if ! env MAKEOBJDIRPREFIX="$obj" make -C "$tree" installkernel KERNCONF=KKERNEL \
    DESTDIR="$mnt" >>"$log" 2>&1; then
	tail -n 40 "$log" >&2
	exit 1
fi
install -m 0555 -o root -g wheel "$work/module/mac_angelcloud.ko" "$mnt/boot/modules/mac_angelcloud.ko"
kldxref "$mnt/boot/modules"
bectl umount "$staging"
bectl rename "$staging" "$be"
echo "$be"
