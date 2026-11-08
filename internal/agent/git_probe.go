package agent

import (
	"context"
	"strings"
	"time"

	"angelcloud/backend/api"
	runnerv1 "angelcloud/backend/api/runner/v1"
)

// The backend checks a service's repository before it saves one, through a runner: it never
// contacts repository hosts itself. A check signs in exactly as a checkout does, through
// gitAuth, so a first SSH host key is trusted here as a first checkout would trust it, and it
// answers in a checkout's words.

// gitProbeTimeout is just under the backend's wait, so a slow host still gets an answer.
const gitProbeTimeout = 14 * time.Second

func (a *Agent) runGitProbe(ctx context.Context, probe *runnerv1.GitProbe) {
	if probe.GetRequestId() == "" {
		return
	}
	rel := api.Release{
		NamespaceID: probe.GetNamespaceId(), RepoURL: probe.GetRepoUrl(),
		GitUsername: probe.GetGitUsername(), GitPassword: probe.GetGitPassword(), GitSSHKey: probe.GetGitSshKey(),
	}
	ok, message := a.probeRepository(ctx, rel, probe.GetRef())
	_ = a.sendControl(ctx, &runnerv1.RunnerToBackend{Body: &runnerv1.RunnerToBackend_GitProbeResult{GitProbeResult: &runnerv1.GitProbeResult{
		RequestId: probe.GetRequestId(), Ok: ok, Message: message,
	}}})
}

// probeRepository reads the repository's refs with git ls-remote: whether it can be read at
// all, and whether ref is one of its branches or tags. An empty ref checks the repository only.
func (a *Agent) probeRepository(ctx context.Context, rel api.Release, ref string) (bool, string) {
	ctx, cancel := context.WithTimeout(ctx, gitProbeTimeout)
	defer cancel()
	auth, cleanup, err := a.gitAuth(rel)
	if err != nil {
		a.log.Error("repository check", "error", err)
		return false, "The repository couldn't be checked. If this keeps happening, contact your administrator."
	}
	defer cleanup()
	patterns := []string{"HEAD"}
	if ref != "" {
		patterns = []string{"refs/heads/" + ref, "refs/tags/" + ref}
	}
	args := append([]string{"-c", "credential.helper=", "-c", "core.hooksPath=/dev/null",
		"-c", "http.lowSpeedLimit=1024", "-c", "http.lowSpeedTime=10", "ls-remote", rel.RepoURL}, patterns...)
	out, err := runContextEnv(ctx, auth, "git", args...)
	if err != nil {
		if ctx.Err() != nil {
			return false, "The repository host couldn't be reached."
		}
		return false, fetchReason(out)
	}
	if ref == "" || lsRemoteHas(out, ref) {
		return true, ""
	}
	return false, "No branch or tag named " + ref + " in the repository."
}

// lsRemoteHas says whether ls-remote output lists ref as a branch or a tag.
func lsRemoteHas(out, ref string) bool {
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		switch fields[1] {
		case "refs/heads/" + ref, "refs/tags/" + ref, "refs/tags/" + ref + "^{}":
			return true
		}
	}
	return false
}
