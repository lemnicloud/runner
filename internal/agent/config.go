package agent

import (
	"encoding/json"
	"errors"
	"os"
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
	// The jail resolver's include file for networks' private DNS, and its control command.
	DNSConfFile string `json:"dns_conf_file"`
	DNSControl  string `json:"dns_control"`
	// Where each cell's log directory (mounted at /var/log/angel in the jail) and its generated
	// jail.conf, fstab and rctl files live. Cell environment files always stay on the
	// /var/run/angel tmpfs: they hold secrets and must never reach a disk.
	CellLogDir  string `json:"cell_log_dir"`
	JailConfDir string `json:"jail_conf_dir"`
	// Address for the Prometheus exporter (/metrics), for example 127.0.0.1:9101. Empty
	// turns it off. Its series carry namespace and service IDs: keep it off public networks.
	MetricsListen string `json:"metrics_listen"`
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
		CellLogDir:      "/var/log/angel",
		JailConfDir:     "/var/db/angel/jails",
	}
	if err := json.Unmarshal(b, c); err != nil {
		return nil, err
	}
	if c.BackendURL == "" || c.Name == "" {
		return nil, errors.New("backend_url and name are required")
	}
	return c, nil
}

// credentials are what registration returns; the secret is never shown again.
type credentials struct {
	Name   string `json:"name"`
	Secret string `json:"secret"`
}
