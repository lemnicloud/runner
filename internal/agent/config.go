package agent

import (
	"encoding/json"
	"errors"
	"net"
	"os"
	"strings"
)

// Config is the runner's bootstrap file: only what it needs before it can reach the backend.
// Everything else comes from the backend's watch feed.
type Config struct {
	BackendURL      string `json:"backend_url"`
	Name            string `json:"name"`
	JoinToken       string `json:"join_token"` // only used for the first registration
	CredentialsFile string `json:"credentials_file"`
	StateFile       string `json:"state_file"`
	ZFSPrefix       string `json:"zfs_prefix"`
	PrivateAddress  string `json:"private_address"`
	// IPv6 gives cells and builds outbound IPv6 through NAT66 (see ipv6.go). The host needs
	// a static global IPv6 address and net.inet6.ip6.forwarding=1.
	IPv6 bool `json:"ipv6"`
	// The jail resolver's include file for networks' private DNS, and its control command.
	DNSConfFile string `json:"dns_conf_file"`
	DNSControl  string `json:"dns_control"`
	// Generated jail.conf, fstab and rctl files live here. Cell environment files and the
	// syslog socket stay on /var/run/angel tmpfs.
	JailConfDir string `json:"jail_conf_dir"`
	// SSH host keys of repository hosts, trusted on first use: one file per namespace.
	KnownHostsDir string `json:"known_hosts_dir"`
	// Address for the Prometheus exporter (/metrics), for example 127.0.0.1:9101. Empty
	// turns it off. Its series carry namespace and service IDs: keep it off public networks.
	MetricsListen string `json:"metrics_listen"`
	// GRPCTarget is host:port of the backend runner service. It is required.
	// The runner does not call the backend over HTTP.
	GRPCTarget     string `json:"grpc_target,omitempty"`
	GRPCCAFile     string `json:"grpc_ca_file,omitempty"`
	GRPCServerName string `json:"grpc_server_name,omitempty"`
	// GRPCPlaintext is allowed only when GRPCTarget is a loopback address.
	GRPCPlaintext bool `json:"grpc_plaintext,omitempty"`
	// BuildCache mounts one cache per service family into build jails. Off leaves
	// checkouts and builds as they are.
	BuildCache bool `json:"build_cache"`
}

func LoadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	c := &Config{
		CredentialsFile: "/var/db/angelcloud/runner.cred",
		StateFile:       "/var/db/angelcloud/runner.state",
		ZFSPrefix:       "zroot/angelcloud",
		DNSConfFile:     "/var/unbound/conf.d/angel-networks.conf",
		DNSControl:      "local-unbound-control",
		JailConfDir:     "/var/db/angel/jails",
		KnownHostsDir:   "/var/db/angelcloud/known_hosts",
	}
	if err := json.Unmarshal(b, c); err != nil {
		return nil, err
	}
	if c.BackendURL == "" || c.Name == "" {
		return nil, errors.New("backend_url and name are required")
	}
	if err := c.validateGRPC(); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *Config) validateGRPC() error {
	if c.GRPCTarget == "" {
		return errors.New("grpc_target is required")
	}
	host, _, err := net.SplitHostPort(c.GRPCTarget)
	if err != nil {
		return errors.New("grpc_target must be host:port")
	}
	if c.GRPCPlaintext && !loopbackHost(host) {
		return errors.New("grpc_plaintext is only allowed for a loopback grpc_target")
	}
	return nil
}

func loopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// credentials are what registration returns; the secret is never shown again.
type credentials struct {
	Name   string `json:"name"`
	Secret string `json:"secret"`
}
