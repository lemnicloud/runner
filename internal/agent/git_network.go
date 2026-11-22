package agent

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"time"

	"angelcloud/backend/api"
)

// Every Git network connection resolves here and dials the checked IP, including
// redirect destinations. Git and ssh never resolve the destination a second time.
func (a *Agent) gitAuth(rel api.Release) ([]string, func(), error) {
	// ssh expands %h into a shell command; refuse shell syntax before that expansion.
	if strings.Contains(rel.RepoURL, "://") {
		u, err := url.Parse(rel.RepoURL)
		if err != nil || !gitProxyHost.MatchString(u.Hostname()) {
			return nil, func() {}, errors.New("invalid repository hostname")
		}
	} else if host, _, ok := strings.Cut(rel.RepoURL, ":"); ok {
		if at := strings.LastIndex(host, "@"); at >= 0 {
			host = host[at+1:]
		}
		if !gitProxyHost.MatchString(host) {
			return nil, func() {}, errors.New("invalid repository hostname")
		}
	}
	env, cleanup, err := a.gitCredentialEnv(rel)
	if err != nil {
		return nil, cleanup, err
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		cleanup()
		return nil, func() {}, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	proxy := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: gitConnectProxy(ctx, publicGitDial)}
	go func() { _ = proxy.Serve(listener) }()
	address := listener.Addr().String()
	// file is retained for internal local repositories; the backend accepts only HTTPS/SSH URLs.
	env = append(env, "GIT_ALLOW_PROTOCOL=file:https:ssh", "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.proxy", "GIT_CONFIG_VALUE_0=http://"+address,
		"NO_PROXY=", "no_proxy=", "ALL_PROXY=", "all_proxy=", "https_proxy=http://"+address, "HTTPS_PROXY=http://"+address)
	for i, value := range env {
		if strings.HasPrefix(value, "GIT_SSH_COMMAND=") {
			env[i] += " -o " + shellQuote("ProxyCommand=/usr/bin/nc -X connect -x "+address+" -- %h %p")
		}
	}
	return env, func() { cancel(); _ = proxy.Close(); cleanup() }, nil
}

var gitProxyHost = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.:-]*$`)

func gitConnectProxy(ctx context.Context, dial func(context.Context, string) (net.Conn, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "CONNECT required", http.StatusMethodNotAllowed)
			return
		}
		upstream, err := dial(ctx, r.Host)
		if err != nil {
			http.Error(w, "Repository destination refused", http.StatusForbidden)
			return
		}
		defer upstream.Close()
		conn, buffer, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		done := make(chan struct{})
		defer close(done)
		go func() {
			select {
			case <-ctx.Done():
				conn.Close()
				upstream.Close()
			case <-done:
			}
		}()
		if _, err = buffer.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			return
		}
		if err = buffer.Flush(); err != nil {
			return
		}
		go func() { _, _ = io.Copy(upstream, buffer); upstream.Close() }()
		_, _ = io.Copy(conn, upstream)
	})
}

var nonPublicGitRanges = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001::/23"), netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("2002::/16"),
}

func publicGitIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if ip.Zone() != "" || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		return false
	}
	if ip.Is6() && !netip.MustParsePrefix("2000::/3").Contains(ip) {
		return false
	}
	for _, prefix := range nonPublicGitRanges {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}

func publicGitDial(ctx context.Context, address string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return dialGitDestination(ctx, address, net.DefaultResolver.LookupNetIP, (&net.Dialer{}).DialContext)
}

func dialGitDestination(ctx context.Context, address string, lookup func(context.Context, string, string) ([]netip.Addr, error), dial func(context.Context, string, string) (net.Conn, error)) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	ips, err := lookup(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, errors.New("repository host has no addresses")
	}
	for _, ip := range ips {
		if !publicGitIP(ip) {
			return nil, errors.New("repository host must resolve only to public addresses")
		}
	}
	for _, ip := range ips {
		conn, dialErr := dial(ctx, "tcp", net.JoinHostPort(ip.String(), port))
		if dialErr == nil {
			return conn, nil
		}
		err = dialErr
	}
	return nil, err
}
