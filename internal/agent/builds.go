package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"angelcloud/backend/api"
)

// Builds: a service's build script runs after each checkout, as svc, in a throwaway jail of
// the release's runtime version. The jail is a writable clone of the runtime template with
// the checkout mounted read-write at /srv, the cells' network isolation and the service's
// tier limits. Its output goes to the namespace's VictoriaLogs tenant. The jail and its
// clone are then destroyed.

const buildTimeout = 30 * time.Minute

func buildJailName(releaseID string) string { return "b" + releaseID }
func buildDir(releaseID string) string      { return "/var/run/angel/build-" + releaseID }

func (a *Agent) buildDataset(releaseID string) string {
	return a.cfg.ZFSPrefix + "/jails/" + releaseID + "-build"
}

// startBuild reserves an address for a release's build and runs it in the background, so a
// long build never holds up the rest of the runner. Called with a.mu held.
func (a *Agent) startBuild(ctx context.Context, snap *api.WatchResponse, rel api.Release, sha, checkout string) {
	fail := func(msg string) {
		a.done[rel.ID] = true
		gone := a.destroyReleaseDataset(rel)
		a.report(ctx, "/internal/releases/"+rel.ID+"/status", api.ReleaseStatus{Status: "failed", Error: msg, DatasetGone: gone})
	}
	var rv *api.RuntimeVersion
	for i := range snap.Runtimes {
		if snap.Runtimes[i].ID == rel.RuntimeVersion {
			rv = &snap.Runtimes[i]
		}
	}
	if rv == nil {
		fail("The runtime isn't ready on this machine yet.")
		return
	}
	if _, template := a.templateDataset(*rv); !zfsExists(template) {
		fail("The runtime isn't ready on this machine yet.")
		return
	}
	index, ok := a.state.freeIndex()
	if !ok {
		fail("There's no room for a build on this machine right now. Try again shortly.")
		return
	}
	a.state.Builds[rel.ID] = index
	a.building[rel.ID] = rel.ServiceID
	a.report(ctx, "/internal/releases/"+rel.ID+"/status", api.ReleaseStatus{Status: "building", CommitSHA: sha})
	a.log.Info("building", "service", rel.ServiceID, "release", rel.ID, "commit", short(sha))

	subnet := snap.Runner.JailSubnet
	go func() {
		err := a.build(ctx, rel, *rv, subnet, index, checkout, buildLogMeta{
			AccountID:   rel.LogAccountID,
			NamespaceID: rel.NamespaceID,
			ServiceID:   rel.ServiceID,
			ServiceName: rel.ServiceName,
			ReleaseID:   rel.ID,
			RunnerID:    snap.Runner.ID,
		})
		garbage := a.teardownBuild(rel.ID, index)

		a.mu.Lock()
		if garbage != "" {
			a.state.Garbage = append(a.state.Garbage, garbage)
		}
		delete(a.state.Builds, rel.ID)
		delete(a.building, rel.ID)
		a.done[rel.ID] = true
		a.mu.Unlock()

		status := api.ReleaseStatus{Status: "ready", CommitSHA: sha}
		if err != nil {
			a.log.Error("build failed", "release", rel.ID, "error", err)
			status = api.ReleaseStatus{Status: "failed", Error: buildMessage(err), DatasetGone: a.destroyReleaseDataset(rel)}
		} else {
			a.log.Info("built", "service", rel.ServiceID, "release", rel.ID)
		}
		a.report(ctx, "/internal/releases/"+rel.ID+"/status", status)
	}()
}

// build runs a release's build script. Output is shipped as it is written.
func (a *Agent) build(ctx context.Context, rel api.Release, rv api.RuntimeVersion, subnet string, index int, checkout string, meta buildLogMeta) error {
	if err := requireResourceHiding(); err != nil {
		return err
	}
	name := buildJailName(rel.ID)
	_, template := a.templateDataset(rv)
	ds := a.buildDataset(rel.ID)
	if zfsExists(ds) {
		_, _ = run("zfs", "destroy", "-r", ds)
	}
	// Writable: tools cache into $HOME and write to /tmp. It's thrown away afterwards.
	if _, err := run("zfs", "clone", template, ds); err != nil {
		return err
	}
	root, err := zfsMountpoint(ds)
	if err != nil {
		return err
	}

	// The build writes into the checkout as svc. No git metadata lives there (see gitDataset).
	if _, err := run("chown", "-R", fmt.Sprintf("%d:%d", svcUID, svcUID), checkout); err != nil {
		return err
	}

	// The script and the network setup, readable by svc, mounted read-only.
	dir := buildDir(rel.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	hostIP, jailIP := addresses(subnet, index)
	ep := epair(index)
	files := map[string]string{
		"build.sh": rel.BuildScript + "\n",
		"net.sh": strings.Join([]string{
			"set -e",
			"ifconfig lo0 inet 127.0.0.1/8 up",
			fmt.Sprintf("ifconfig %sb inet %s/31 up", ep, jailIP),
			"route -q add default " + hostIP,
		}, "\n") + "\n",
	}
	for f, body := range files {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(body), 0o644); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Join(root, "var/angel-build"), 0o755); err != nil {
		return err
	}

	conf := filepath.Join(a.cfg.JailConfDir, name+".conf")
	fstab := filepath.Join(a.cfg.JailConfDir, name+".fstab")
	rctl := filepath.Join(a.cfg.JailConfDir, name+".rctl")
	if err := os.MkdirAll(a.cfg.JailConfDir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(fstab, []byte(fmt.Sprintf("%s\t%s/srv\tnullfs\trw\t0\t0\n%s\t%s/var/angel-build\tnullfs\tro\t0\t0\n",
		checkout, root, dir, root)), 0o600); err != nil {
		return err
	}
	var rules strings.Builder
	for _, r := range rctlRules(rel.BuildResources) {
		fmt.Fprintf(&rules, "rctl -a jail:%s:%s\n", name, r)
	}
	if err := os.WriteFile(rctl, []byte(rules.String()), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(conf, []byte(fmt.Sprintf(`%s {
	path = "%s";
	host.hostname = "build";
	persist;
	vnet;
	vnet.interface = "%sb";
	mount.devfs;
	devfs_ruleset = 10;
	mount.fstab = "%s";
	# mac_angelcloud hides every build-jail filesystem from statfs.
	enforce_statfs = 1;
	securelevel = 2;
	children.max = 0;
	allow.set_hostname = 0; allow.raw_sockets = 0; allow.mount = 0; allow.chflags = 0;
	allow.mlock = 0; allow.socket_af = 0; allow.reserved_ports = 0; allow.read_msgbuf = 0;
	allow.unprivileged_proc_debug = 0;
	sysvmsg = new; sysvsem = new; sysvshm = new;
	exec.clean;
	exec.created = "/bin/sh %s";
	exec.start = "/bin/sh /var/angel-build/net.sh";
	exec.poststop = "/sbin/ifconfig %sa destroy";
}
`, name, root, ep, fstab, rctl, ep)), 0o600); err != nil {
		return err
	}
	up, down := netBandwidth(rel.BuildResources)
	if err := platformLink(subnet, index, name, 0, up, down); err != nil {
		return err
	}
	if _, err := run("jail", "-f", conf, "-c", name); err != nil {
		return err
	}

	// The environment goes through the process environment, never the command line: other
	// users on the host can see command lines.
	ctx, cancel := context.WithTimeout(ctx, buildTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "jexec", "-U", "svc", name, "/bin/sh", "-c",
		`cd "$1" && exec /bin/sh -e /var/angel-build/build.sh`, "build", "/srv/"+strings.TrimPrefix(rel.RootDir, "/"))
	cmd.Env = buildEnv(rel.BuildEnv)
	out := &lineLog{emit: func(chunk string) {
		if a.logs != nil {
			a.logs.writeText(meta, chunk)
		}
	}}
	cmd.Stdout, cmd.Stderr = out, out
	err = cmd.Run()
	out.flush()
	if ctx.Err() == context.DeadlineExceeded {
		err = errBuildTimeout
	}
	return err
}

// teardownBuild removes a build's jail, network, limits and files. Its dataset is destroyed
// now if possible; otherwise it's returned, for the caller to queue as garbage.
func (a *Agent) teardownBuild(releaseID string, index int) string {
	name := buildJailName(releaseID)
	conf := filepath.Join(a.cfg.JailConfDir, name+".conf")
	if jailRunning(name) {
		if _, err := run("jail", "-f", conf, "-r", name); err != nil {
			a.log.Error("removing build jail", "release", releaseID, "error", err)
		}
	}
	_, _ = run("rctl", "-r", "jail:"+name)
	_, _ = run("pfctl", "-a", "angel/"+name, "-F", "rules")
	deletePipes(index)
	_, _ = run("ifconfig", epair(index)+"a", "destroy")
	for _, f := range []string{".conf", ".fstab", ".rctl"} {
		_ = os.Remove(filepath.Join(a.cfg.JailConfDir, name+f))
	}
	_ = os.RemoveAll(buildDir(releaseID))
	if ds := a.buildDataset(releaseID); zfsExists(ds) {
		if _, err := run("zfs", "destroy", "-r", ds); err != nil {
			return ds
		}
	}
	return ""
}

var errBuildTimeout = errors.New("build timed out")

// buildMessage explains a failed build to the service's owner. The log is in VictoriaLogs.
func buildMessage(err error) string {
	var exit *exec.ExitError
	switch {
	case errors.Is(err, errBuildTimeout):
		return fmt.Sprintf("The build took longer than %d minutes.", int(buildTimeout.Minutes()))
	case errors.As(err, &exit):
		return fmt.Sprintf("The build failed with exit status %d. See the build log.", exit.ExitCode())
	}
	return "The build couldn't be started. If this keeps happening, contact your administrator."
}

// buildEnv is a build's environment: the service's, with the svc account's variables winning.
func buildEnv(env map[string]string) []string {
	merged := map[string]string{}
	for k, v := range env {
		merged[k] = v
	}
	for k, v := range map[string]string{"HOME": "/home/svc", "USER": "svc", "LOGNAME": "svc", "SHELL": "/bin/sh", "PATH": "/usr/local/bin:/usr/bin:/bin"} {
		merged[k] = v
	}
	out := make([]string, 0, len(merged))
	for k, v := range merged {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}
