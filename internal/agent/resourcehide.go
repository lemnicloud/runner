package agent

import (
	"fmt"
	"strings"
)

const resourcePolicyVersion = "3"

// requireResourceHiding is the fail-closed boundary for tenant code. The MAC
// policy cannot be unloaded once active, but checking at process startup and
// again immediately before jail creation also catches incomplete host setup.
func requireResourceHiding() error {
	if _, err := run("kldstat", "-q", "-m", "mac_angelcloud"); err != nil {
		return fmt.Errorf("resource-hiding MAC policy is not loaded (run the runner Ansible playbook and reboot if requested): %w", err)
	}
	got, err := run("sysctl", "-n", "security.mac.angelcloud.version")
	if err != nil {
		return fmt.Errorf("reading resource-hiding policy version: %w", err)
	}
	if got = strings.TrimSpace(got); got != resourcePolicyVersion {
		return fmt.Errorf("resource-hiding MAC policy version is %q, runner requires %q; install the new module and reboot", got, resourcePolicyVersion)
	}
	return nil
}
