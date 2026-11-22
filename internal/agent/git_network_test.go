package agent

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"angelcloud/backend/api"
)

func TestGitDestinationRejectsPrivateDNSAndPinsIP(t *testing.T) {
	for _, value := range []string{"127.0.0.1", "10.0.0.1", "172.16.0.1", "192.168.0.1", "169.254.169.254", "100.64.0.1", "0.0.0.0", "224.0.0.1", "240.1.1.1", "::1", "::ffff:127.0.0.1", "fc00::1", "fe80::1", "64:ff9b::7f00:1", "2002:7f00:1::1"} {
		t.Run(value, func(t *testing.T) {
			_, err := dialGitDestination(context.Background(), "git.example:443", func(context.Context, string, string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr(value)}, nil
			}, func(context.Context, string, string) (net.Conn, error) {
				t.Fatal("dialed a mixed public/private DNS answer")
				return nil, nil
			})
			if err == nil {
				t.Fatal("private DNS accepted")
			}
		})
	}
	lookups := 0
	conn, err := dialGitDestination(context.Background(), "git.example:443", func(context.Context, string, string) ([]netip.Addr, error) {
		lookups++
		return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
	}, func(_ context.Context, network, address string) (net.Conn, error) {
		if network != "tcp" || address != "8.8.8.8:443" {
			t.Fatalf("unvalidated dial %s %s", network, address)
		}
		a, b := net.Pipe()
		b.Close()
		return a, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if lookups != 1 {
		t.Fatalf("resolved %d times", lookups)
	}
}

func TestGitProxyChecksRedirectDestinations(t *testing.T) {
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://internal.example/secret", http.StatusFound)
	}))
	defer origin.Close()
	var mu sync.Mutex
	var hosts []string
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	proxy := httptest.NewServer(gitConnectProxy(ctx, func(ctx context.Context, address string) (net.Conn, error) {
		return dialGitDestination(ctx, address, func(_ context.Context, _, host string) ([]netip.Addr, error) {
			mu.Lock()
			hosts = append(hosts, host)
			mu.Unlock()
			ip := "8.8.8.8"
			if host == "internal.example" {
				ip = "127.0.0.1"
			}
			return []netip.Addr{netip.MustParseAddr(ip)}, nil
		}, func(ctx context.Context, _, address string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", origin.Listener.Addr().String())
		})
	}))
	defer proxy.Close()
	proxyURL, _ := url.Parse(proxy.URL)
	transport := &http.Transport{Proxy: http.ProxyURL(proxyURL), TLSClientConfig: &tls.Config{InsecureSkipVerify: true}} // test origin only
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}
	if res, err := client.Get("https://git.example/repo"); err == nil {
		res.Body.Close()
		t.Fatal("followed redirect into private network")
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(hosts, ",") != "git.example,internal.example" {
		t.Fatalf("resolved %v", hosts)
	}
	res, err := http.Get(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("non-CONNECT status %d", res.StatusCode)
	}
}

func TestGitAuthForcesProxyForHTTPSAndSSH(t *testing.T) {
	a := &Agent{cfg: &Config{KnownHostsDir: t.TempDir()}}
	t.Setenv("NO_PROXY", "*")
	env, cleanup, err := a.gitAuth(api.Release{NamespaceID: testNamespace, RepoURL: "https://git.example/repo"})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	all := strings.Join(env, "\n")
	for _, required := range []string{"GIT_CONFIG_KEY_0=http.proxy", "GIT_CONFIG_VALUE_0=http://127.0.0.1:", "NO_PROXY=\n", "no_proxy=\n", "ProxyCommand=/usr/bin/nc -X connect -x 127.0.0.1:"} {
		if !strings.Contains(all, required) {
			t.Fatalf("missing %q", required)
		}
	}
}

func TestGitAuthRejectsShellHostnames(t *testing.T) {
	a := &Agent{cfg: &Config{KnownHostsDir: t.TempDir()}}
	for _, repo := range []string{"ssh://git@bad$(id).example/repo", "git@bad'host:repo"} {
		_, cleanup, err := a.gitAuth(api.Release{NamespaceID: testNamespace, RepoURL: repo})
		cleanup()
		if err == nil {
			t.Fatalf("accepted %q", repo)
		}
	}
}

func TestGitHTTPSCannotBypassProxy(t *testing.T) {
	a := &Agent{cfg: &Config{KnownHostsDir: t.TempDir()}}
	t.Setenv("NO_PROXY", "*")
	t.Setenv("no_proxy", "*")
	env, cleanup, err := a.gitAuth(api.Release{NamespaceID: testNamespace, RepoURL: "https://localhost/repo"})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := runContextEnv(ctx, env, "git", "ls-remote", "https://localhost/repo")
	if err == nil || !strings.Contains(out, "403") {
		t.Fatalf("Git bypassed destination gate: %v, %q", err, out)
	}
}

func TestGitSSHCannotBypassProxy(t *testing.T) {
	a := &Agent{cfg: &Config{KnownHostsDir: t.TempDir()}}
	env, cleanup, err := a.gitAuth(api.Release{NamespaceID: testNamespace, RepoURL: "ssh://git@localhost/repo"})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := runContextEnv(ctx, env, "git", "ls-remote", "ssh://git@localhost/repo")
	if err == nil || !strings.Contains(out, "403") {
		t.Fatalf("SSH bypassed destination gate: %v, %q", err, out)
	}
}
