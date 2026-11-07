#!/bin/sh
# Moves one namespace's existing datasets under encrypted roots. Steps and order are in the
# docs repository's encryption.md: stop the namespace's services and the runner first.
#
#   encrypt-namespace.sh move     <zfs prefix> <namespace> <command that prints the raw key>
#   encrypt-namespace.sh rollback <zfs prefix> <namespace>
#   encrypt-namespace.sh finish   <zfs prefix> <namespace>
#
# move leaves the old datasets under volumes-old/ and repos-old/. rollback puts them back,
# losing anything written since. finish destroys them, and can't be undone.
set -eu

action=$1 prefix=$2 ns=$3
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# datasets lists a tree's filesystems, parents first.
datasets() { zfs list -rH -t filesystem -o name "$1"; }

exists() { zfs list -H -o name "$1" >/dev/null 2>&1; }

# manifest prints every path's type, mode, owner and name, each non-directory's size and time,
# and each file's checksum. A directory's time and size aren't compared: making a child dataset's
# mountpoint changes them.
manifest() {
	(cd "$1" &&
		find . -xdev -type d -print0 | sort -z | xargs -0 stat -f '%HT %Mp%Lp %u %g %N' &&
		find . -xdev ! -type d -print0 | sort -z | xargs -0 -r stat -f '%HT %Mp%Lp %u %g %z %m %N %Y' &&
		find . -xdev -type f -print0 | sort -z | xargs -0 -r sha256 -r)
}

# local_props prints the properties set on a dataset itself, as property=value.
local_props() {
	zfs get -H -s local -o property,value all "$1" | awk -F'\t' '{print $1 "=" $2}'
}

move_tree() {
	kind=$1
	old=$prefix/$kind-old/$ns new=$prefix/$kind/$ns
	exists "$prefix/$kind/$ns" || { echo "$kind: nothing to move"; return 0; }
	[ "$(zfs get -H -o value encryption "$new")" = off ] || { echo "$new is already encrypted" >&2; exit 1; }
	exists "$old" && { echo "$old already exists" >&2; exit 1; }
	exists "$prefix/$kind-old" || zfs create -o canmount=off "$prefix/$kind-old"
	# A namespace's root holds only its children's mountpoints, and isn't copied.
	if [ -n "$(find "$(zfs get -H -o value mountpoint "$new")" -xdev -type f | head -n 1)" ]; then
		echo "$new holds files of its own, which this script wouldn't copy" >&2
		exit 1
	fi
	zfs rename "$new" "$old"
	# The key goes through a pipe only.
	sh -c "$keycmd" | zfs create -o encryption=aes-256-gcm -o keyformat=raw -o keylocation=prompt "$new"
	for ds in $(datasets "$old"); do
		dest=$new${ds#"$old"}
		if [ "$ds" != "$old" ]; then
			zfs snapshot "$ds@encrypt"
			# Clones become independent datasets here, which costs some disk until the next deploy.
			zfs send "$ds@encrypt" | zfs recv "$dest"
			zfs destroy "$dest@encrypt"
			zfs destroy "$ds@encrypt"
		fi
		for prop in $(local_props "$ds"); do
			zfs set "$prop" "$dest"
		done
		if [ "$(zfs get -H -o value encryption "$dest")" != aes-256-gcm ] ||
			[ "$(zfs get -H -o value encryptionroot "$dest")" != "$new" ]; then
			echo "$dest isn't encrypted under $new" >&2
			exit 1
		fi
		echo "moved $ds"
	done
	# Compared once every dataset is mounted. The root isn't a copy, so it isn't compared.
	for ds in $(datasets "$old"); do
		[ "$ds" != "$old" ] || continue
		dest=$new${ds#"$old"}
		from=$(zfs get -H -o value mountpoint "$ds") to=$(zfs get -H -o value mountpoint "$dest")
		manifest "$from" >"$tmp/from"
		manifest "$to" >"$tmp/to"
		if ! diff "$tmp/from" "$tmp/to" >&2; then
			echo "$dest differs from $ds" >&2
			exit 1
		fi
		echo "verified $dest"
	done
}

rollback_tree() {
	kind=$1
	old=$prefix/$kind-old/$ns new=$prefix/$kind/$ns
	exists "$old" || { echo "$kind: nothing to roll back"; return 0; }
	exists "$new" && zfs destroy -r "$new"
	zfs rename "$old" "$new"
	echo "restored $new"
}

finish_tree() {
	kind=$1
	old=$prefix/$kind-old/$ns
	exists "$old" || return 0
	[ "$(zfs get -H -o value encryptionroot "$prefix/$kind/$ns")" = "$prefix/$kind/$ns" ] || {
		echo "$prefix/$kind/$ns isn't encrypted, so $old stays" >&2
		exit 1
	}
	zfs destroy -r "$old"
	echo "destroyed $old"
}

case $action in
move)
	keycmd=$4
	move_tree volumes
	move_tree repos
	;;
rollback)
	rollback_tree volumes
	rollback_tree repos
	;;
finish)
	finish_tree volumes
	finish_tree repos
	;;
*)
	echo "unknown action $action" >&2
	exit 2
	;;
esac
