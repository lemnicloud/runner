package agent

import (
	_ "embed"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"angelcloud/backend/api"
)

// pinnedHosts are the host keys of well-known Git hosts. They are trusted from the start, so
// a changed key is refused even on a namespace's first checkout from that host.
//
//go:embed known_hosts
var pinnedHosts []byte

// askpass answers git's prompts from the environment, so credentials never reach a command
// line, a URL or a file.
const askpass = `#!/bin/sh
case "$1" in
Username*) printf '%s\n' "$ANGEL_GIT_USERNAME" ;;
*) printf '%s\n' "$ANGEL_GIT_PASSWORD" ;;
esac
`

// gitCredentialEnv is the environment a checkout's git runs with, and a cleanup that removes the
// files it needed. Every checkout gets an environment that ignores the host's own
// credentials, keys and SSH config.
func (a *Agent) gitCredentialEnv(rel api.Release) ([]string, func(), error) {
	env := []string{"GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "SSH_AUTH_SOCK="}
	nothing := func() {}
	if rel.GitPassword == "" && rel.GitUsername == "" && rel.GitSSHKey == "" {
		return append(env, "GIT_SSH_COMMAND="+a.sshCommand(rel.NamespaceID, "")), nothing, a.prepareKnownHosts(rel.NamespaceID)
	}
	dir, err := os.MkdirTemp("", "angel-git-") // 0700, owned by the runner
	if err != nil {
		return nil, nothing, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	fail := func(err error) ([]string, func(), error) { cleanup(); return nil, nothing, err }

	if rel.GitSSHKey != "" {
		key := filepath.Join(dir, "key")
		material := rel.GitSSHKey
		if !strings.HasSuffix(material, "\n") {
			material += "\n"
		}
		if err := os.WriteFile(key, []byte(material), 0o600); err != nil {
			return fail(err)
		}
		if err := a.prepareKnownHosts(rel.NamespaceID); err != nil {
			return fail(err)
		}
		return append(env, "GIT_SSH_COMMAND="+a.sshCommand(rel.NamespaceID, key)), cleanup, nil
	}

	helper := filepath.Join(dir, "askpass")
	if err := os.WriteFile(helper, []byte(askpass), 0o700); err != nil {
		return fail(err)
	}
	username := rel.GitUsername
	if username == "" {
		username = "git" // token-only hosts accept any username
	}
	return append(env, "GIT_ASKPASS="+helper, "ANGEL_GIT_USERNAME="+username, "ANGEL_GIT_PASSWORD="+rel.GitPassword), cleanup, nil
}

// sshCommand is the ssh git runs: only the secret's key, no agent, no host config, and host
// keys trusted on first use per namespace, with well-known hosts pinned.
func (a *Agent) sshCommand(namespaceID, key string) string {
	args := []string{"ssh", "-F", "/dev/null", "-o", "BatchMode=yes", "-o", "ConnectTimeout=20",
		"-o", "IdentityAgent=none", "-o", "IdentitiesOnly=yes",
		"-o", "StrictHostKeyChecking=accept-new", "-o", "HashKnownHosts=no",
		"-o", "UserKnownHostsFile=" + shellQuote(a.knownHostsFile(namespaceID)),
		"-o", "GlobalKnownHostsFile=" + shellQuote(filepath.Join(a.cfg.KnownHostsDir, "pinned"))}
	if key == "" {
		args = append(args, "-o", "IdentityFile=none")
	} else {
		args = append(args, "-i", shellQuote(key))
	}
	return strings.Join(args, " ")
}

func (a *Agent) knownHostsFile(namespaceID string) string {
	return filepath.Join(a.cfg.KnownHostsDir, namespaceID)
}

// prepareKnownHosts writes the pinned keys and makes sure the namespace's file can be added to.
func (a *Agent) prepareKnownHosts(namespaceID string) error {
	if !recordIDRe.MatchString(namespaceID) {
		return errors.New("invalid namespace id")
	}
	if err := os.MkdirAll(a.cfg.KnownHostsDir, 0o700); err != nil {
		return err
	}
	pinned := filepath.Join(a.cfg.KnownHostsDir, "pinned")
	if b, err := os.ReadFile(pinned); err != nil || string(b) != string(pinnedHosts) {
		tmp := pinned + ".tmp"
		if err := os.WriteFile(tmp, pinnedHosts, 0o600); err != nil {
			return err
		}
		if err := os.Rename(tmp, pinned); err != nil {
			return err
		}
	}
	return nil
}
