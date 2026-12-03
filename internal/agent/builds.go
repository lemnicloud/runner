package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"angelcloud/backend/api"
)

// Builds: a service's build script runs after each checkout, as svc, in a throwaway jail of
// the release's runtime version. The jail is a writable clone of the runtime template with
// the checkout mounted read-write at /srv, the cells' network isolation and the service's
// tier limits. Its output goes to the namespace's VictoriaLogs tenant. The jail and its
// clone are then destroyed.

// buildWaitDelay is how long cmd.Run waits for a build's output pipe after the shell has
// exited or been killed. A background process can hold the pipe open forever.
var buildWaitDelay = 10 * time.Second

// buildLimits are a namespace's build limits. A nil field is no limit; 0 allows no builds.
type buildLimits struct {
	Seconds *int64
	Bytes   *int64
}

// buildLimitsFor finds the build limits of one namespace in the snapshot's quotas.
func buildLimitsFor(quotas []api.NamespaceQuota, namespaceID string) buildLimits {
	for _, q := range quotas {
		if q.NamespaceID == namespaceID {
			return buildLimits{Seconds: q.BuildSeconds, Bytes: q.BuildBytes}
		}
	}
	return buildLimits{}
}

// none reports whether builds are not allowed.
func (l buildLimits) none() bool {
	return l.Seconds != nil && *l.Seconds <= 0 || l.Bytes != nil && *l.Bytes <= 0
}

// timeLimit is the longest a build may run; 0 means no limit.
func (l buildLimits) timeLimit() time.Duration {
	if l.Seconds == nil {
		return 0
	}
	return time.Duration(*l.Seconds) * time.Second
}

// newBuildCmd is the command that runs a build. It always has a WaitDelay, so Run returns
// even when a background process holds the output pipe, and kill runs when the context ends,
// to stop everything in the build jail and not only the shell.
func newBuildCmd(ctx context.Context, kill func(), argv ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.WaitDelay = buildWaitDelay
	cmd.Cancel = func() error {
		if kill != nil {
			kill()
		}
		return cmd.Process.Kill()
	}
	return cmd
}

func buildJailName(releaseID string) string { return "b" + releaseID }
func buildDir(releaseID string) string      { return "/var/run/angel/build-" + releaseID }

func (a *Agent) buildDataset(releaseID string) string {
	return a.cfg.ZFSPrefix + "/jails/" + releaseID + "-build"
}

// startBuild reserves an address for a release's build and runs it in the background, so a
// long build never holds up the rest of the runner. Called with a.mu held.
func (a *Agent) startBuild(ctx context.Context, snap *api.WatchResponse, rel api.Release, sha, checkout string, refs refCheck) {
	limits := buildLimitsFor(snap.Quotas, rel.NamespaceID)
	fail := func(msg string) {
		a.done[rel.ID] = true
		gone := a.destroyReleaseDataset(rel)
		a.report(ctx, "/internal/releases/"+rel.ID+"/status", refs.apply(api.ReleaseStatus{Status: "failed", Error: msg, DatasetGone: gone}))
	}
	if limits.none() {
		fail("Builds aren't allowed in this namespace.")
		return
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
	if a.cacheOwners == nil {
		a.cacheOwners = map[string]string{}
	}
	a.cacheOwners[rel.ID] = rel.GitStoreService()
	a.report(ctx, "/internal/releases/"+rel.ID+"/status", refs.apply(api.ReleaseStatus{Status: "building", CommitSHA: sha}))
	a.log.Info("building", "service", rel.ServiceID, "release", rel.ID, "commit", short(sha))

	subnet := snap.Runner.JailSubnet
	cachePath, cacheLine, cacheErr := a.prepareBuildCache(rel)
	if cacheErr != nil {
		delete(a.state.Builds, rel.ID)
		a.endBuild(rel.ID)
		fail("The build cache couldn't be prepared. If this keeps happening, contact your administrator.")
		a.log.Error("preparing the build cache", "release", rel.ID, "error", cacheErr)
		return
	}
	go func() {
		cacheEnvs := buildCacheEnvs(snap.Config)
		meta := buildLogMeta{
			AccountID:   rel.LogAccountID,
			NamespaceID: rel.NamespaceID,
			ServiceID:   rel.ServiceID,
			ServiceName: rel.ServiceName,
			ReleaseID:   rel.ID,
			RunnerID:    snap.Runner.ID,
		}
		err := a.build(ctx, rel, *rv, subnet, index, checkout, cachePath, cacheLine, cacheEnvs, meta, limits)
		garbage := a.teardownBuild(rel.ID, index)
		// Publish while this release still holds the family's turn, so the next checkout
		// cannot clone the dataset mid-swap.
		if err == nil && rel.Compiled {
			mount, merr := zfsMountpoint(a.releaseDataset(rel.NamespaceID, rel.ServiceID, rel.ID))
			if merr != nil {
				err = publishFail(merr)
			} else {
				var n int64
				n, err = a.publishCompiled(rel, mount)
				if err == nil && a.logs != nil {
					a.logs.writeText(meta, fmt.Sprintf("publishing %s (%d bytes)\n", rel.TargetBinary, n))
				}
			}
		}

		a.mu.Lock()
		if garbage != "" {
			a.state.Garbage = append(a.state.Garbage, garbage)
		}
		delete(a.state.Builds, rel.ID)
		a.endBuild(rel.ID)
		delete(a.cacheWaited, rel.ID)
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
func (a *Agent) build(ctx context.Context, rel api.Release, rv api.RuntimeVersion, subnet string, index int, checkout, cachePath, cacheLine string, cacheEnvs map[string]string, meta buildLogMeta, limits buildLimits) error {
	if err := requireResourceHiding(a.cfg.ResourceView); err != nil {
		return err
	}
	name := buildJailName(rel.ID)
	rules, err := jailResourceScript(name, rel.BuildResources, a.cfg.ResourceView, &a.cpus)
	if err != nil {
		return err
	}
	_, template := a.templateDataset(rv)
	ds := a.buildDataset(rel.ID)
	if zfsExists(ds) {
		_, _ = run("zfs", "destroy", "-r", ds)
	}
	// Writable: tools cache into $HOME and write to /tmp. It's thrown away afterwards.
	// A quota keeps a build from filling the pool through /tmp, /var/tmp or $HOME.
	clone := []string{"clone"}
	if limits.Bytes != nil {
		clone = append(clone, "-o", "quota="+strconv.FormatInt(*limits.Bytes, 10))
	}
	if _, err := run("zfs", append(clone, template, ds)...); err != nil {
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
	ep := epair(index)
	netLines, err := jailNetLines(subnet, index, a.cfg.IPv6)
	if err != nil {
		return err
	}
	files := map[string]string{
		"build.sh": rel.BuildScript + "\n",
		"net.sh":   strings.Join(append([]string{"set -e"}, netLines...), "\n") + "\n",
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
	if err := prepareCacheDir(root); err != nil {
		return err
	}
	if err := os.WriteFile(fstab, []byte(buildFstab(checkout, cachePath, root, dir)), 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(rctl, []byte(rules), 0o700); err != nil {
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
	if err := platformLink(subnet, index, name, 0, up, down, a.cfg.IPv6); err != nil {
		return err
	}
	if _, err := run("jail", "-f", conf, "-c", name); err != nil {
		return err
	}

	user, home, err := serviceAccount(root)
	if err != nil {
		return err
	}
	env := buildProcessEnv(cacheEnvs, rel.BuildEnv, user, home)
	envFile, err := inputPipe(envScript(env))
	if err != nil {
		return err
	}
	defer envFile.Close()
	if d := limits.timeLimit(); d > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, d)
		defer cancel()
	}
	killJail := func() { _, _ = run("jail", "-f", conf, "-r", name) }
	cmd := newBuildCmd(ctx, killJail, "jexec", "-U", user, name, "/bin/sh", "-c",
		jailEnvPrelude+`cd "$1" && exec /bin/sh -e /var/angel-build/build.sh`, "build", "/srv/"+strings.TrimPrefix(rel.RootDir, "/"))
	cmd.Env = jailExecEnv
	cmd.ExtraFiles = []*os.File{envFile}
	out := &lineLog{emit: func(chunk string) {
		if a.logs != nil {
			a.logs.writeText(meta, chunk)
		}
	}}
	cmd.Stdout, cmd.Stderr = out, out
	if a.logs != nil {
		a.logs.writeText(meta, cacheLine+"\n")
	}
	err = cmd.Run()
	out.flush()
	// The script finished, but something it started still held the output. Teardown ends it.
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	if ctx.Err() == context.DeadlineExceeded {
		return &buildTimeoutError{Limit: limits.timeLimit()}
	}
	if err != nil && limits.Bytes != nil && cloneFull(ds, *limits.Bytes) {
		return &buildDiskError{Bytes: *limits.Bytes}
	}
	return err
}

// cloneFull reports whether a build's clone has used its quota, give or take a block.
func cloneFull(ds string, quota int64) bool {
	out, err := run("zfs", "get", "-Hp", "-o", "value", "used", ds)
	if err != nil {
		return false
	}
	used, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
	return err == nil && used+(1<<20) >= quota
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
	a.cpus.settle(name)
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

// buildTimeoutError is a build stopped at its namespace's time limit.
type buildTimeoutError struct{ Limit time.Duration }

func (e *buildTimeoutError) Error() string { return "build timed out after " + e.Limit.String() }

// buildDiskError is a build that used its clone's whole quota.
type buildDiskError struct{ Bytes int64 }

func (e *buildDiskError) Error() string { return "build used its disk quota" }

// formatBuildTime is "5 minutes" for a whole number of minutes, and seconds otherwise.
func formatBuildTime(d time.Duration) string {
	s := int64(d / time.Second)
	if s >= 60 && s%60 == 0 {
		return countOf(s/60, "minute")
	}
	return countOf(s, "second")
}

// formatBuildBytes is "1 GB" for a whole number of gigabytes, and MB otherwise.
func formatBuildBytes(b int64) string {
	mb := b >> 20
	if mb >= 1024 && mb%1024 == 0 {
		return fmt.Sprintf("%d GB", mb/1024)
	}
	return fmt.Sprintf("%d MB", mb)
}

func countOf(n int64, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// buildMessage explains a failed build to the service's owner. The log is in VictoriaLogs.
func buildMessage(err error) string {
	var exit *exec.ExitError
	var pub *publishError
	var timeout *buildTimeoutError
	var disk *buildDiskError
	switch {
	case errors.As(err, &pub):
		return pub.reason
	case errors.As(err, &timeout):
		return fmt.Sprintf("The build took longer than %s.", formatBuildTime(timeout.Limit))
	case errors.As(err, &disk):
		return fmt.Sprintf("The build used more than %s of disk outside /srv and the build cache.", formatBuildBytes(disk.Bytes))
	case errors.As(err, &exit):
		return fmt.Sprintf("The build failed with exit status %d. See the build log.", exit.ExitCode())
	}
	return "The build couldn't be started. If this keeps happening, contact your administrator."
}

// buildFstab mounts the checkout and the family build cache read-write.
func buildFstab(checkout, cachePath, root, dir string) string {
	return fmt.Sprintf("%s\t%s/srv\tnullfs\trw\t0\t0\n%s\t%s/var/cache/angel\tnullfs\trw\t0\t0\n%s\t%s/var/angel-build\tnullfs\tro\t0\t0\n",
		checkout, root, cachePath, root, dir, root)
}

// buildProcessEnv is the build's environment, weakest first: the cache path, the runner's
// cache variables, the release's variables, then the account.
func buildProcessEnv(cacheEnvs, service map[string]string, user, home string) map[string]string {
	merged := map[string]string{"ANGEL_BUILD_CACHE": "/var/cache/angel"}
	for k, v := range cacheEnvs {
		merged[k] = v
	}
	for k, v := range service {
		merged[k] = v
	}
	return accountEnv(merged, user, home)
}

func buildCacheEnvs(config map[string]json.RawMessage) map[string]string {
	raw := config["runner.build_cache_envs"]
	if len(raw) == 0 {
		return nil
	}
	var obj map[string]string
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil
	}
	return obj
}

// prepareCacheDir creates /var/cache/angel in the build clone and refuses a symlink
// on any path component, the same rule volume mounts use.
func prepareCacheDir(root string) error {
	dir := root
	for _, seg := range []string{"var", "cache", "angel"} {
		dir = filepath.Join(dir, seg)
		fi, err := os.Lstat(dir)
		switch {
		case errors.Is(err, os.ErrNotExist):
			if err := os.Mkdir(dir, 0o755); err != nil {
				return err
			}
		case err != nil:
			return err
		case fi.Mode()&os.ModeSymlink != 0:
			return fmt.Errorf("refusing to mount the build cache through a symlink")
		case !fi.IsDir():
			return fmt.Errorf("refusing to mount the build cache onto a file")
		}
	}
	return nil
}

// reconcileBuildCaches replaces a family's cache when the snapshot's generation is ahead
// of the dataset. It runs before checkouts, so a full repository quota can still be freed.
// A cache a build is using is left until that build finishes.
func (a *Agent) reconcileBuildCaches(snap *api.WatchResponse) {
	if snap == nil {
		return
	}
	busy := busyBuildCaches(a.building, a.cacheOwners, snap)
	seen := map[string]bool{}
	for _, repo := range snap.Repos {
		if repo.Application {
			continue
		}
		id := repo.GitStoreService()
		if seen[id] || busy[id] {
			continue
		}
		seen[id] = true
		ds := a.cacheDataset(repo.NamespaceID, id)
		if !zfsExists(ds) {
			continue
		}
		out, err := run("zfs", "get", "-Hp", "-o", "value", "angelcloud:generation", ds)
		if err != nil {
			a.log.Error("reading a build cache generation", "service", id, "error", err)
			continue
		}
		if cacheGeneration(out) == repo.BuildCacheGeneration {
			continue
		}
		if _, err := run("zfs", "destroy", "-r", ds); err != nil {
			a.log.Error("clearing a build cache", "service", id, "error", err)
			continue
		}
		if _, err := a.ensureCacheDataset(repo.NamespaceID, id); err != nil {
			a.log.Error("recreating a build cache", "service", id, "error", err)
			continue
		}
		if _, err := run("zfs", "set", fmt.Sprintf("angelcloud:generation=%d", repo.BuildCacheGeneration), ds); err != nil {
			a.log.Error("recording a build cache generation", "service", id, "error", err)
		}
	}
}

// busyBuildCaches is the Git stores whose cache a running build still has mounted.
func busyBuildCaches(building, owners map[string]string, snap *api.WatchResponse) map[string]bool {
	byID := map[string]api.Release{}
	for _, rel := range snap.Releases {
		byID[rel.ID] = rel
	}
	stores := map[string]string{}
	for _, repo := range snap.Repos {
		stores[repo.ServiceID] = repo.GitStoreService()
	}
	busy := map[string]bool{}
	for id, svc := range building {
		if store := owners[id]; store != "" {
			busy[store] = true
			continue
		}
		if rel, ok := byID[id]; ok {
			busy[rel.GitStoreService()] = true
			continue
		}
		busy[svc] = true
		if store, ok := stores[svc]; ok {
			busy[store] = true
		}
	}
	return busy
}

// prepareBuildCache creates or reuses the family's cache. A missing generation
// property counts as 0. The dataset is replaced only when the number differs.
func (a *Agent) prepareBuildCache(rel api.Release) (string, string, error) {
	id := rel.GitStoreService()
	ds := a.cacheDataset(rel.NamespaceID, id)
	exists := zfsExists(ds)
	prop := "-"
	if exists {
		out, err := run("zfs", "get", "-Hp", "-o", "value", "angelcloud:generation", ds)
		if err != nil {
			return "", "", err
		}
		prop = strings.TrimSpace(out)
	}
	recreate, line := cachePlan(prop, rel.BuildCacheGeneration, exists)
	if recreate && exists {
		if _, err := run("zfs", "destroy", "-r", ds); err != nil {
			return "", "", err
		}
	}
	mp, err := a.ensureCacheDataset(rel.NamespaceID, id)
	if err != nil {
		return "", "", err
	}
	if recreate {
		if _, err := run("zfs", "set", fmt.Sprintf("angelcloud:generation=%d", rel.BuildCacheGeneration), ds); err != nil {
			return "", "", err
		}
	}
	return mp, line, nil
}

// cachePlan says whether the cache dataset must be created and what to log after preparation.
// A missing property ("-") is generation 0, so a new cache is kept.
func cachePlan(property string, generation int64, exists bool) (recreate bool, line string) {
	if !exists {
		return true, "Created a build cache at /var/cache/angel for future builds."
	}
	if cacheGeneration(property) != generation {
		return true, "Reset the build cache at /var/cache/angel on request."
	}
	return false, "Using the existing build cache at /var/cache/angel."
}

func cacheGeneration(raw string) int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "-" {
		return 0
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// ensureCacheDataset creates the cache beside the Git store and gives it to the build user.
func (a *Agent) ensureCacheDataset(namespaceID, serviceID string) (string, error) {
	if err := a.ensureServiceDataset(namespaceID, serviceID); err != nil {
		return "", err
	}
	ds := a.cacheDataset(namespaceID, serviceID)
	if !zfsExists(ds) {
		if _, err := run("zfs", "create", ds); err != nil {
			return "", err
		}
	}
	mp, err := zfsMountpoint(ds)
	if err != nil {
		return "", err
	}
	if err := os.Chown(mp, svcUID, svcUID); err != nil {
		return "", err
	}
	if err := os.Chmod(mp, 0o700); err != nil {
		return "", err
	}
	return mp, nil
}
