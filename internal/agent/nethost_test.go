//go:build nethost

package agent

// Network caps on a real runner host. Build with
//   GOOS=freebsd go test -c -tags nethost -o agent.test ./internal/agent
// and run as root on the host: NETTEST_HOST=1 ./agent.test -test.run TestNetCapsOnHost -test.v
// It makes a throwaway VNET jail on an unused index, links it with platformLink (the
// same anchor and pipes a cell gets), and measures each direction through the load
// balancer path (host to jail) and through the internet (jail out through NAT).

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
	c := &http.Client{Transport: &http.Transport{DialContext: (&net.Dialer{Resolver: res}).DialContext}}
	var rate float64
	switch mode {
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
	self, _ := os.Executable()
	args := append([]string{ntJail, "env"}, env...)
	args = append(args, self, "-test.run", "^TestNetClient$")
	out, err := exec.Command("jexec", args...).CombinedOutput()
	sc := bufio.NewScanner(strings.NewReader(string(out)))
	for sc.Scan() {
		if f := strings.Fields(sc.Text()); len(f) == 2 && f[0] == "RESULT" {
			v, _ := strconv.ParseFloat(f[1], 64)
			return v
		}
	}
	t.Logf("client output: %s %v", out, err)
	return -1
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
	hostIP, jailIP := addresses(ntSubnet, ntIndex)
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
			if err := platformLink(ntSubnet, ntIndex, ntJail, ntPort, c.up, c.down); err != nil {
				t.Fatal(err)
			}
			sh(t, "jail", "-c", "name="+ntJail, "path=/", "host.hostname="+ntJail, "vnet", "vnet.interface="+epair(ntIndex)+"b", "persist")
			sh(t, "jexec", ntJail, "ifconfig", "lo0", "inet", "127.0.0.1/8", "up")
			sh(t, "jexec", ntJail, "ifconfig", epair(ntIndex)+"b", "inet", jailIP+"/31", "up")
			sh(t, "jexec", ntJail, "route", "-q", "add", "default", hostIP)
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
