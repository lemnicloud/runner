package agent

import (
	"fmt"
	"net/netip"
	"strings"
)

// IPv6 egress (opt-in per runner, "ipv6" in runner.json): every jail also gets a /127 from
// the platform's ULA prefix on its platform epair, and pf NATs it to the host's IPv6 address
// (see etc/pf.conf). Runner n (jail subnet 100.(96+n/256).(n%256).0/24) uses
// fd00:b1e5:5ed:<n>::/64, and jail index i uses ::<2i> (host) and ::<2i+1> (jail): the IPv4
// numbers, in hex. Nothing new is stored or assigned by the backend.
const platformPrefix6 = "fd00:b1e5:5ed"

// addresses6 returns the host and jail sides of a jail's /127.
func addresses6(subnet string, index int) (host, jail string, err error) {
	p, err := netip.ParsePrefix(subnet)
	if err != nil || !p.Addr().Is4() || p.Bits() != 24 {
		return "", "", fmt.Errorf("jail subnet %q is not an IPv4 /24", subnet)
	}
	a := p.Addr().As4()
	if a[0] != 100 || a[1] < 96 || a[1] > 127 {
		return "", "", fmt.Errorf("jail subnet %q is outside 100.96.0.0/11", subnet)
	}
	n := (int(a[1])-96)*256 + int(a[2])
	return fmt.Sprintf("%s:%x::%x", platformPrefix6, n, 2*index),
		fmt.Sprintf("%s:%x::%x", platformPrefix6, n, 2*index+1), nil
}

// addrSelectionPolicy is FreeBSD's default address selection table (RFC 6724, what
// /etc/rc.d/ip6addrctl installs on the host). A new VNET jail starts with none and jails
// never run /etc/rc, so the jail installs it itself. With it, a cell's ULA source makes
// programs that use the C library prefer IPv4 for names with both A and AAAA records, and
// use IPv6 for IPv6-only destinations; without it they'd try IPv6 first. Go programs sort
// addresses themselves, by the same rules.
var addrSelectionPolicy = [][3]string{
	{"::1/128", "50", "0"},
	{"::/0", "40", "1"},
	{"::ffff:0.0.0.0/96", "35", "4"},
	{"2002::/16", "30", "2"},
	{"2001::/32", "5", "5"},
	{"fc00::/7", "3", "13"},
	{"::/96", "1", "3"},
	{"fec0::/10", "1", "11"},
	{"3ffe::/16", "1", "12"},
}

// jailNetLines is the platform network setup a cell or build jail runs inside itself: its
// loopback, its end of the platform epair, and the default route through the host side.
// Addresses are static: the jail ignores router advertisements, and duplicate address
// detection is off because both ends of the /127 are ours.
func jailNetLines(subnet string, index int, ipv6 bool) ([]string, error) {
	hostIP, jailIP := addresses(subnet, index)
	ep := epair(index)
	lines := []string{
		"ifconfig lo0 inet 127.0.0.1/8 up",
		fmt.Sprintf("ifconfig %sb inet %s/31 up", ep, jailIP),
		"route -q add default " + hostIP,
	}
	if ipv6 {
		host6, jail6, err := addresses6(subnet, index)
		if err != nil {
			return nil, err
		}
		lines = append(lines,
			fmt.Sprintf("ifconfig %sb inet6 %s/127 -ifdisabled -accept_rtadv no_dad", ep, jail6),
			"route -6 -q add default "+host6,
		)
		for _, p := range addrSelectionPolicy {
			lines = append(lines, fmt.Sprintf("ip6addrctl add %s %s %s", p[0], p[1], p[2]))
		}
	}
	return lines, nil
}

// requireIPv6Forwarding fails closed: a runner set up for IPv6 must route its cells' traffic.
func requireIPv6Forwarding() error {
	out, err := run("sysctl", "-n", "net.inet6.ip6.forwarding")
	if err != nil {
		return fmt.Errorf("reading net.inet6.ip6.forwarding: %w", err)
	}
	if strings.TrimSpace(out) != "1" {
		return fmt.Errorf("ipv6 is on but net.inet6.ip6.forwarding is %q; set acr_ipv6 in the runner Ansible playbook (or ipv6_gateway_enable=YES), or turn ipv6 off in runner.json", strings.TrimSpace(out))
	}
	return nil
}
