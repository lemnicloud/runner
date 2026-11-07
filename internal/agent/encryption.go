package agent

import (
	"fmt"
	"path"
	"strings"

	"angelcloud/backend/api"
)

// Each namespace's volumes/<namespace> and repos/<namespace> are ZFS encryption roots, and
// everything below inherits from them. Keys come only from the backend's snapshot, are passed
// to zfs on stdin, and are never written to disk. A loaded key stays in the kernel until a
// reboot, so restarting the runner alone changes nothing.

// reconcileNamespaceKeys takes the snapshot's keys and unlocks what's locked. It runs before
// anything that touches a namespace's data.
func (a *Agent) reconcileNamespaceKeys(snap *api.WatchResponse) {
	keys := make(map[string]string, len(snap.NamespaceKeys))
	for _, k := range snap.NamespaceKeys {
		keys[k.NamespaceID] = string(k.ZFSKey)
	}
	a.namespaceKeys.Store(&keys)
	a.unlockNamespaces(keys)
}

// unlockNamespaces loads the keys of locked roots, then mounts what isn't mounted. A dataset
// from before encryption has no encryption root and is left alone.
func (a *Agent) unlockNamespaces(keys map[string]string) {
	var parents []string
	for _, kind := range []string{"volumes", "repos"} {
		if parent := a.cfg.ZFSPrefix + "/" + kind; zfsExists(parent) {
			parents = append(parents, parent)
		}
	}
	if len(parents) == 0 {
		return
	}
	// Listed parents first, so a root is unlocked and mounted before its children.
	out, err := run("zfs", append([]string{"list", "-rH", "-t", "filesystem", "-o", "name,encryptionroot,keystatus,mounted,canmount"}, parents...)...)
	if err != nil {
		a.log.Error("listing encrypted datasets", "error", err)
		return
	}
	unlocked := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 5 || f[1] == "-" {
			continue
		}
		name, root, keystatus, mounted, canmount := f[0], f[1], f[2], f[3], f[4]
		if name == root {
			unlocked[root] = keystatus == "available"
			if !unlocked[root] {
				namespace := path.Base(root)
				key, ok := keys[namespace]
				if !ok {
					a.log.Warn("no key for a locked namespace", "namespace", namespace)
					continue
				}
				if _, err := runInput(key, "zfs", "load-key", root); err != nil {
					a.log.Error("unlocking a namespace's data", "namespace", namespace, "dataset", root, "error", err)
					continue
				}
				unlocked[root] = true
			}
		}
		if unlocked[root] && mounted == "no" && canmount == "on" {
			if _, err := run("zfs", "mount", name); err != nil {
				a.log.Error("mounting a dataset", "dataset", name, "error", err)
			}
		}
	}
}

// ensureNamespaceRoot makes volumes/<namespace> or repos/<namespace> as an encryption root. One
// that already exists stays as it is: until it's migrated, an unencrypted one keeps working.
// With no key there's no fallback, because new data must never be stored unencrypted.
func (a *Agent) ensureNamespaceRoot(kind, namespaceID string) error {
	a.rootsMu.Lock()
	defer a.rootsMu.Unlock()
	root := a.cfg.ZFSPrefix + "/" + kind + "/" + namespaceID
	if zfsExists(root) {
		return nil
	}
	var key string
	if keys := a.namespaceKeys.Load(); keys != nil {
		key = (*keys)[namespaceID]
	}
	if key == "" {
		return fmt.Errorf("no encryption key for namespace %s", namespaceID)
	}
	if parent := path.Dir(root); !zfsExists(parent) {
		if _, err := run("zfs", "create", "-p", parent); err != nil {
			return err
		}
	}
	_, err := runInput(key, "zfs", "create", "-o", "encryption=aes-256-gcm", "-o", "keyformat=raw", "-o", "keylocation=prompt", root)
	return err
}

// ensureServiceDataset makes repos/<namespace>/<service>, below the namespace's encryption root.
func (a *Agent) ensureServiceDataset(namespaceID, serviceID string) error {
	ds := a.serviceDataset(namespaceID, serviceID)
	if zfsExists(ds) {
		return nil
	}
	if err := a.ensureNamespaceRoot("repos", namespaceID); err != nil {
		return err
	}
	_, err := run("zfs", "create", "-p", ds)
	return err
}
