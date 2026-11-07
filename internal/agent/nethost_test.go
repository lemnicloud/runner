//go:build nethost

package agent

// Network caps on a real runner host. Build with
//   GOOS=freebsd go test -c -tags nethost -o agent.test ./internal/agent
// and run as root on the host: NETTEST_HOST=1 ./agent.test -test.run TestNetCapsOnHost -test.v
// It makes a throwaway VNET jail on an unused index, links it with platformLink (the
// same anchor and pipes a cell gets), and measures each direction through the load
// balancer path (host to jail) and through the internet (jail out through NAT).
//
// With NETTEST_IPV6=1 (the host needs a global IPv6 address and IPv6 forwarding), the jail
// also gets its /127 and TestNetCapsOnHost measures IPv6 downloads, alone and alongside
// IPv4, against the same caps. TestIPv6OnHost checks IPv6 egress and isolation:
//   NETTEST_HOST=1 NETTEST_IPV6=1 ./agent.test -test.run TestIPv6OnHost -test.v
// On a host without IPv6 to the internet, NETTEST_UPSTREAM6=[addr]:port names a stand-in
// running TestNetServe: the jail's IPv6 traffic goes there instead of the internet.

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	ntSubnet = "100.96.1.0/24"
	ntIndex  = 100
	ntJail   = "nettest"
	ntPort   = 8080
	ntWarm   = 2 * time.Second
	ntSpan   = 6 * time.Second
)

// window counts bytes and reports the rate between ntWarm and ntWarm+ntSpan, so the
// first burst into socket buffers and pf queues doesn't count.
type window struct {
	start     time.Time
	n, atWarm int64
	warmed    bool
	done      bool
	atEnd     int64
}

func (w *window) add(n int) bool {
	w.n += int64(n)
	el := time.Since(w.start)
	if !w.warmed && el >= ntWarm {
		w.warmed, w.atWarm = true, w.n
	}
	if el >= ntWarm+ntSpan {
		w.done, w.atEnd = true, w.n
	}
	return w.done
}

func (w *window) mbit() float64 {
	return float64(w.atEnd-w.atWarm) * 8 / ntSpan.Seconds() / 1e6
}

type zeros struct{ w *window }

func (z zeros) Read(p []byte) (int, error) {
	if z.w.done {
		return 0, io.EOF
	}
	if len(p) > 32<<10 {
		p = p[:32<<10]
	}
	clear(p)
	z.w.add(len(p))
	return len(p), nil
}

func readWindow(r io.Reader) float64 {
	w := &window{start: time.Now()}
	buf := make([]byte, 32<<10)
	for {
		n, err := r.Read(buf)
		if w.add(n) || err != nil {
			break
		}
	}
	if !w.done {
		return -1
	}
	return w.mbit()
}

// TestNetServe is the server inside the jail: /source streams zeros, /sink reads and drops.
func TestNetServe(t *testing.T) {
	addr := os.Getenv("NETTEST_SERVE")
	if addr == "" {
		t.Skip()
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/source", func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, 32<<10)
		for {
			if _, err := w.Write(buf); err != nil {
				return
			}
		}
	})
	mux.HandleFunc("/sink", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
	})
	mux.HandleFunc("/whoami", func(w http.ResponseWriter, r *http.Request) {
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		fmt.Fprintln(w, host)
	})
	_ = http.ListenAndServe(addr, mux)
}

// TestNetClient runs inside the jail and measures the internet: NETTEST_CLIENT=down or up.
// DNS goes to the cell resolver, the only one a cell can reach.
func TestNetClient(t *testing.T) {
	mode := os.Getenv("NETTEST_CLIENT")
	if mode == "" {
		t.Skip()
	}
	res := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, "100.96.0.53:53")
	}}
	dialer := &net.Dialer{Resolver: res}
	c := &http.Client{Transport: &http.Transport{DialContext: dialer.DialContext}}
	c6 := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
		return dialer.DialContext(ctx, "tcp6", addr)
	}}}
	whoami6, source6 := "https://api6.ipify.org", "https://speed.cloudflare.com/__down?bytes=50000000"
	if up := os.Getenv("NETTEST_UPSTREAM6"); up != "" {
		whoami6, source6 = "http://"+up+"/whoami", "http://"+up+"/source"
	}
	var rate float64
	switch mode {
	case "whoami6": // the address the internet sees for an IPv6 connection
		resp, err := c6.Get(whoami6)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		fmt.Printf("RESULT %s\n", strings.TrimSpace(string(body)))
		return
	case "dial": // NETTEST_DIAL=[addr]:port, optionally from NETTEST_FROM: prints ok or blocked
		d := &net.Dialer{Timeout: 3 * time.Second}
		if from := os.Getenv("NETTEST_FROM"); from != "" {
			d.LocalAddr = &net.TCPAddr{IP: net.ParseIP(from)}
		}
		result := "ok"
		if conn, err := d.Dial("tcp", os.Getenv("NETTEST_DIAL")); err != nil {
			result = "blocked"
		} else {
			conn.Close()
		}
		fmt.Printf("RESULT %s\n", result)
		return
	case "down6":
		resp, err := c6.Get(source6)
		if err != nil {
			t.Fatal(err)
		}
		rate = readWindow(resp.Body)
		resp.Body.Close()
	case "down":
		resp, err := c.Get("https://speed.cloudflare.com/__down?bytes=50000000")
		if err != nil {
			t.Fatal(err)
		}
		rate = readWindow(resp.Body)
		resp.Body.Close()
	case "up":
		w := &window{start: time.Now()}
		resp, err := c.Post("https://speed.cloudflare.com/__up", "application/octet-stream", zeros{w})
		if err == nil {
			resp.Body.Close()
		}
		rate = w.mbit()
	}
	fmt.Printf("RESULT %.1f\n", rate)
}

func sh(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := run(name, args...)
	if err != nil {
		t.Fatalf("%s %v: %v", name, args, err)
	}
	return out
}

func inJail(t *testing.T, env ...string) float64 {
	t.Helper()
	r := inJailResult(t, env...)
	if r == "" {
		return -1
	}
	v, _ := strconv.ParseFloat(r, 64)
	return v
}

// inJailResult runs TestNetClient inside the jail and returns what it printed after RESULT.
func inJailResult(t *testing.T, env ...string) string {
	t.Helper()
	self, _ := os.Executable()
	args := append([]string{ntJail, "env"}, env...)
	if up := os.Getenv("NETTEST_UPSTREAM6"); up != "" {
		args = append(args, "NETTEST_UPSTREAM6="+up)
	}
	args = append(args, self, "-test.run", "^TestNetClient$")
	out, err := exec.Command("jexec", args...).CombinedOutput()
	sc := bufio.NewScanner(strings.NewReader(string(out)))
	for sc.Scan() {
		if f := strings.Fields(sc.Text()); len(f) == 2 && f[0] == "RESULT" {
			return f[1]
		}
	}
	t.Logf("client output: %s %v", out, err)
	return ""
}

// ntStartJail links the test jail with platformLink and sets it up with jailNetLines: the
// same interfaces, anchor and pipes a cell gets.
func ntStartJail(t *testing.T, up, down int, ipv6 bool) {
	t.Helper()
	if err := platformLink(ntSubnet, ntIndex, ntJail, ntPort, up, down, ipv6); err != nil {
		t.Fatal(err)
	}
	sh(t, "jail", "-c", "name="+ntJail, "path=/", "host.hostname="+ntJail, "vnet", "vnet.interface="+epair(ntIndex)+"b", "persist")
	lines, err := jailNetLines(ntSubnet, ntIndex, ipv6)
	if err != nil {
		t.Fatal(err)
	}
	sh(t, "jexec", ntJail, "/bin/sh", "-ec", strings.Join(lines, "\n"))
}

func ntTeardown() {
	_, _ = run("jail", "-r", ntJail)
	_, _ = run("pfctl", "-a", "angel/"+ntJail, "-F", "rules")
	deletePipes(ntIndex)
	_, _ = run("ifconfig", epair(ntIndex)+"a", "destroy")
}

func TestNetCapsOnHost(t *testing.T) {
	if os.Getenv("NETTEST_HOST") == "" {
		t.Skip("set NETTEST_HOST=1 on a runner host, as root")
	}
	self, _ := os.Executable()
	_, jailIP := addresses(ntSubnet, ntIndex)
	ipv6 := os.Getenv("NETTEST_IPV6") != ""
	ntTeardown()
	t.Cleanup(ntTeardown)

	// NETTEST_CASES is a list of up:down caps, for example "0:0,20:50,1:4,1:0".
	type ntCase struct {
		name     string
		up, down int
	}
	var cases []ntCase
	for _, spec := range strings.Split(os.Getenv("NETTEST_CASES"), ",") {
		u, d, ok := strings.Cut(spec, ":")
		if !ok {
			continue
		}
		up, _ := strconv.Atoi(u)
		down, _ := strconv.Atoi(d)
		cases = append(cases, ntCase{fmt.Sprintf("up %d down %d", up, down), up, down})
	}
	if len(cases) == 0 {
		t.Fatal("set NETTEST_CASES, for example 0:0,20:50")
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ntStartJail(t, c.up, c.down, ipv6)
			t.Logf("anchor:\n%s", sh(t, "pfctl", "-a", "angel/"+ntJail, "-sr"))
			t.Logf("pipes:\n%s", strings.TrimSpace(sh(t, "dnctl", "pipe", "show")))

			srv := exec.Command("jexec", ntJail, "env", fmt.Sprintf("NETTEST_SERVE=%s:%d", jailIP, ntPort), self, "-test.run", "^TestNetServe$")
			if err := srv.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = srv.Process.Kill(); _ = srv.Wait() }()
			base := fmt.Sprintf("http://%s:%d", jailIP, ntPort)
			for i := 0; ; i++ {
				if conn, err := net.DialTimeout("tcp", jailIP+":"+strconv.Itoa(ntPort), time.Second); err == nil {
					conn.Close()
					break
				}
				if i > 20 {
					t.Fatal("server inside the jail didn't come up")
				}
				time.Sleep(250 * time.Millisecond)
			}

			// The load balancer path: the host connects to the jail's port.
			resp, err := http.Get(base + "/source")
			if err != nil {
				t.Fatal(err)
			}
			lbServed := readWindow(resp.Body) // jail sends: the up pipe
			resp.Body.Close()
			w := &window{start: time.Now()}
			if resp, err := http.Post(base+"/sink", "application/octet-stream", zeros{w}); err == nil {
				resp.Body.Close()
			}
			lbUploaded := w.mbit() // jail receives: the down pipe

			netDown := inJail(t, "NETTEST_CLIENT=down")
			netUp := inJail(t, "NETTEST_CLIENT=up")

			t.Logf("caps up=%d down=%d Mbit/s (0 = none)", c.up, c.down)
			t.Logf("  served through the load balancer (cell sends, up):     %7.1f Mbit/s", lbServed)
			t.Logf("  uploaded through the load balancer (cell receives, down): %7.1f Mbit/s", lbUploaded)
			t.Logf("  downloaded from the internet (cell receives, down):    %7.1f Mbit/s", netDown)
			t.Logf("  uploaded to the internet (cell sends, up):             %7.1f Mbit/s", netUp)
			if ipv6 {
				// One cap covers both families: alone, IPv6 gets the whole cap; alongside IPv4,
				// the two add up to it.
				netDown6 := inJail(t, "NETTEST_CLIENT=down6")
				var both4, both6 float64
				var wg sync.WaitGroup
				wg.Add(2)
				go func() { defer wg.Done(); both4 = inJail(t, "NETTEST_CLIENT=down") }()
				go func() { defer wg.Done(); both6 = inJail(t, "NETTEST_CLIENT=down6") }()
				wg.Wait()
				t.Logf("  downloaded over IPv6 (cell receives, down):            %7.1f Mbit/s", netDown6)
				t.Logf("  IPv4 and IPv6 at once (cell receives, down):           %7.1f + %.1f = %.1f Mbit/s", both4, both6, both4+both6)
			}
			if c.up > 0 || c.down > 0 {
				t.Logf("pipes after:\n%s", strings.TrimSpace(sh(t, "dnctl", "pipe", "show")))
			}

			_ = srv.Process.Kill()
			ntTeardown()
			left, _ := run("dnctl", "pipe", "show")
			for _, p := range []int{2*ntIndex + 1, 2*ntIndex + 2} {
				if strings.Contains(left, fmt.Sprintf("%05d:", p)) {
					t.Errorf("pipe %d is still there after teardown:\n%s", p, left)
				}
			}
		})
	}
}

// hostIPv6 is the host's global IPv6 address on the interface with the IPv6 default route:
// the address cells' IPv6 traffic is NATed to.
func hostIPv6(t *testing.T) string {
	t.Helper()
	ifname := ""
	for _, line := range strings.Split(sh(t, "route", "-n", "get", "-inet6", "default"), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), ":"); ok && k == "interface" {
			ifname = strings.TrimSpace(v)
		}
	}
	if ifname == "" {
		t.Fatal("no IPv6 default route")
	}
	for _, line := range strings.Split(sh(t, "ifconfig", ifname, "inet6"), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || f[0] != "inet6" || strings.Contains(line, "temporary") || strings.Contains(line, "deprecated") {
			continue
		}
		if ip := net.ParseIP(f[1]); ip != nil && ip.IsGlobalUnicast() && !ip.IsPrivate() {
			return ip.String()
		}
	}
	t.Fatalf("no global IPv6 address on %s", ifname)
	return ""
}

func TestIPv6OnHost(t *testing.T) {
	if os.Getenv("NETTEST_HOST") == "" || os.Getenv("NETTEST_IPV6") == "" {
		t.Skip("set NETTEST_HOST=1 NETTEST_IPV6=1 on a runner host with IPv6, as root")
	}
	if err := requireIPv6Forwarding(); err != nil {
		t.Fatal(err)
	}
	public := hostIPv6(t)
	host6, jail6, err := addresses6(ntSubnet, ntIndex)
	if err != nil {
		t.Fatal(err)
	}
	ntTeardown()
	t.Cleanup(ntTeardown)
	ntStartJail(t, 0, 0, true)
	t.Logf("anchor:\n%s", sh(t, "pfctl", "-a", "angel/"+ntJail, "-sr"))
	t.Logf("NAT:\n%s", sh(t, "pfctl", "-s", "nat"))
	policy := sh(t, "jexec", ntJail, "ip6addrctl", "show")
	t.Logf("address selection policy in the jail:\n%s", policy)
	if !strings.Contains(policy, "fc00::/7") {
		t.Error("the jail has no address selection policy")
	}

	// The platform addresses are usable at once (no duplicate address detection), and the
	// host side isn't claimed as the /127's subnet-router anycast address. The kernel's own
	// fe80:: link-local address may still be tentative; nothing uses it.
	for _, side := range []struct{ name, out, addr string }{
		{"jail side", sh(t, "jexec", ntJail, "ifconfig", epair(ntIndex)+"b", "inet6"), jail6},
		{"host side", sh(t, "ifconfig", epair(ntIndex)+"a", "inet6"), host6},
	} {
		t.Logf("%s:\n%s", side.name, side.out)
		found := false
		for _, line := range strings.Split(side.out, "\n") {
			if f := strings.Fields(line); len(f) >= 2 && f[0] == "inet6" && f[1] == side.addr {
				found = true
				for _, bad := range []string{"tentative", "duplicated", "anycast", "detached"} {
					if strings.Contains(line, bad) {
						t.Errorf("%s: %s is %s", side.name, side.addr, bad)
					}
				}
			}
		}
		if !found {
			t.Errorf("%s has no %s", side.name, side.addr)
		}
	}

	// The exporter's cell network counters read the epair's interface counters, which count
	// IPv6 too: the host side sends what the cell receives.
	t.Run("IPv6 traffic is counted", func(t *testing.T) {
		before, err := interfaceBytes()
		if err != nil {
			t.Fatal(err)
		}
		rate := inJail(t, "NETTEST_CLIENT=down6")
		after, err := interfaceBytes()
		if err != nil {
			t.Fatal(err)
		}
		got := after[epair(ntIndex)+"a"].out - before[epair(ntIndex)+"a"].out
		// The rate is -1 when the download ends before the measuring window does (a fast
		// link); only the bytes matter here.
		t.Logf("downloaded over IPv6 (%.1f Mbit/s); the cell's receive counter went up %d bytes", rate, got)
		if got < 1<<20 {
			t.Errorf("counter went up only %d bytes for an IPv6 download", got)
		}
	})

	t.Run("egress is NATed to the host's address", func(t *testing.T) {
		if got := inJailResult(t, "NETTEST_CLIENT=whoami6"); got != public {
			t.Errorf("the internet sees %q, want the host's %s", got, public)
		}
	})

	// Something listening on the host, on every address: a cell must reach none of them.
	ln, err := net.Listen("tcp6", "[::]:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	internet := "[2606:4700:4700::1111]:443"
	if up := os.Getenv("NETTEST_UPSTREAM6"); up != "" {
		internet = up
	}
	for _, c := range []struct{ name, dial, from, want string }{
		{"the internet", internet, "", "ok"},
		{"the host's public address", "[" + public + "]:" + port, "", "blocked"},
		{"the host side of the link", "[" + host6 + "]:" + port, "", "blocked"},
		{"another cell's address", "[" + platformPrefix6 + ":1::3]:" + port, "", "blocked"},
		{"a spoofed source", internet, platformPrefix6 + ":1::99", "blocked"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.from != "" {
				sh(t, "jexec", ntJail, "ifconfig", epair(ntIndex)+"b", "inet6", c.from+"/128", "alias", "no_dad")
				defer func() { _, _ = run("jexec", ntJail, "ifconfig", epair(ntIndex)+"b", "inet6", c.from, "-alias") }()
			}
			env := []string{"NETTEST_CLIENT=dial", "NETTEST_DIAL=" + c.dial}
			if c.from != "" {
				env = append(env, "NETTEST_FROM="+c.from)
			}
			if got := inJailResult(t, env...); got != c.want {
				t.Errorf("from %s to %s: %s, want %s", jail6, c.dial, got, c.want)
			}
		})
	}
}
