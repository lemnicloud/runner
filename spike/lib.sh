# Shared helpers for the spike scripts. Sourced, not executed.

PLAT_PREFIX=100.96.1
RESOLVER=100.96.0.53

# Jail <n> gets the /31 100.96.1.(2n)/31: the host side is .2n, the jail is .2n+1.
host_ip() { echo "$PLAT_PREFIX.$(( $1 * 2 ))"; }
jail_ip() { echo "$PLAT_PREFIX.$(( $1 * 2 + 1 ))"; }

# net_up <n>: create epair aj<n>a (host side, routed /31) / aj<n>b (moved into the jail).
net_up() {
	_a=$(ifconfig epair create)
	_b="${_a%a}b"
	ifconfig "$_a" name "aj$1a" >/dev/null
	ifconfig "$_b" name "aj$1b" >/dev/null
	ifconfig "aj$1a" inet "$(host_ip "$1")/31" group angel up
}

# jail_net_cmd <n>: the commands that configure networking inside the jail.
jail_net_cmd() {
	echo "ifconfig lo0 inet 127.0.0.1/8 up && ifconfig aj$1b inet $(jail_ip "$1")/31 up && route -q add default $(host_ip "$1")"
}

# load_anchor <name> <n> <build|instance> [port]: per-jail pf rules.
# Anti-spoofing, DNS and the private-range block are in the main ruleset, ahead of this anchor.
load_anchor() {
	_if="aj$2a"
	{
		echo "pass  in quick on $_if inet to any keep state"
		if [ "$3" = instance ]; then
			# The edge: here the host itself. On multiple hosts, a table of edge node addresses.
			echo "pass  out quick on $_if inet proto tcp from $(host_ip "$2") to $(jail_ip "$2") port ${4:-3000}"
		fi
	} | pfctl -a "angel/$1" -f -
}

# Jail parameters shared by build and instance jails.
JAIL_RESTRICTIONS="enforce_statfs=2 securelevel=2 children.max=0
	allow.set_hostname=0 allow.raw_sockets=0 allow.mount=0 allow.chflags=0
	allow.mlock=0 allow.socket_af=0 allow.reserved_ports=0 allow.read_msgbuf=0
	allow.unprivileged_proc_debug=0
	sysvmsg=disable sysvsem=disable sysvshm=disable"
