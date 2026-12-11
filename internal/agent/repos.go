package agent

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"angelcloud/backend/api"
)

const (
	checkoutTimeout = 15 * time.Minute
	checkoutSlots   = 4
)

// serviceDataset is repos/<namespace>/<service>: the parent of that service's checkouts.
// An application's cells mount it directly. It holds no files of its own.
func (a *Agent) serviceDataset(namespaceID, serviceID string) string {
	return a.cfg.ZFSPrefix + "/repos/" + namespaceID + "/" + serviceID
}

// releaseDataset is one release's checkout, mounted read-only at /srv by its cells.
func (a *Agent) releaseDataset(namespaceID, serviceID, releaseID string) string {
	return a.serviceDataset(namespaceID, serviceID) + "/" + releaseID
}

// gitDataset holds a service's git metadata, outside its checkouts: cells and builds see a
// checkout, never .git. A build runs untrusted code with the checkout writable, and git
// config or hooks it could plant there would run as root on the next checkout.
func (a *Agent) gitDataset(namespaceID, serviceID string) string {
	return a.serviceDataset(namespaceID, serviceID) + "/git"
}

// cacheDataset is the family's build cache, beside the Git store. A branch uses its parent's.
func (a *Agent) cacheDataset(namespaceID, serviceID string) string {
	return a.serviceDataset(namespaceID, serviceID) + "/cache"
}

// cellRepoDataset is the dataset a cell mounts at /srv: its release's checkout, or for an
// application the empty service dataset.
func (a *Agent) cellRepoDataset(cell api.Cell) (string, error) {
	if cell.Application {
		if err := a.ensureServiceDataset(cell.NamespaceID, cell.ServiceID); err != nil {
			return "", err
		}
		return a.serviceDataset(cell.NamespaceID, cell.ServiceID), nil
	}
	if ds := a.releaseDataset(cell.NamespaceID, cell.ServiceID, cell.TreeID); cell.TreeID != "" && zfsExists(ds) {
		return ds, nil
	}
	return "", fmt.Errorf("service repository: the checkout isn't on this machine")
}

// reconcileReleases checks out releases assigned to this runner into the service's
// live repository dataset, which its jail mounts read-only at /srv.
func (a *Agent) reconcileReleases(ctx context.Context, snap *api.WatchResponse) {
	// Builds this process isn't running were cut off by a restart: clean them up. Their
	// releases, still "building", are checked out and built again below.
	for id, index := range a.state.Builds {
		if _, running := a.building[id]; !running {
			a.log.Info("cleaning up an interrupted build", "release", id)
			if garbage := a.teardownBuild(id, index); garbage != "" {
				a.state.Garbage = append(a.state.Garbage, garbage)
			}
			delete(a.state.Builds, id)
		}
	}
	for _, step := range planReleases(a.building, a.cacheOwners, a.done, snap.Releases) {
		if step.wait {
			a.noteCacheWait(snap, step.rel, step.busyKey)
			continue
		}
		a.report(ctx, "/internal/releases/"+step.rel.ID+"/status", api.ReleaseStatus{Status: "checking_out"})
		a.building[step.rel.ID] = step.rel.ServiceID
		if a.cacheOwners == nil {
			a.cacheOwners = map[string]string{}
		}
		a.cacheOwners[step.rel.ID] = step.rel.GitStoreService()
		go a.runCheckout(ctx, snap, step.rel)
	}
}

// scheduledRelease is one release this pass either starts or leaves queued.
// owner is always the release's own service, which is what a.building stores.
type scheduledRelease struct {
	rel     api.Release
	busyKey string
	wait    bool
}

// planReleases serializes releases that share a family cache while other families start.
func planReleases(building, owners map[string]string, done map[string]bool, releases []api.Release) []scheduledRelease {
	byID := map[string]api.Release{}
	for _, rel := range releases {
		byID[rel.ID] = rel
	}
	busy := map[string]bool{}
	for id, svc := range building {
		key := svc
		// owners keeps the store after the release leaves the snapshot, so a newer
		// deploy of a sibling cannot start on the same cache.
		if store := owners[id]; store != "" {
			key = store
		} else if rel, ok := byID[id]; ok {
			key = rel.GitStoreService()
		}
		busy[key] = true
	}
	var out []scheduledRelease
	for _, rel := range releases {
		if done[rel.ID] {
			continue
		}
		if _, running := building[rel.ID]; running {
			continue
		}
		key := rel.GitStoreService()
		if busy[key] {
			out = append(out, scheduledRelease{rel: rel, busyKey: key, wait: true})
			continue
		}
		out = append(out, scheduledRelease{rel: rel, busyKey: key})
		busy[key] = true
	}
	return out
}

// endBuild forgets a checkout or build, including the cache it was holding.
func (a *Agent) endBuild(id string) {
	delete(a.building, id)
	delete(a.cacheOwners, id)
}

// noteCacheWait writes one build-log line when a release with a build script waits for
// the family that shares its cache. Releases without a script have no build log.
func (a *Agent) noteCacheWait(snap *api.WatchResponse, rel api.Release, store string) string {
	if rel.BuildScript == "" || a.cacheWaited[rel.ID] {
		return ""
	}
	a.cacheWaited[rel.ID] = true
	name := cacheWaitSibling(snap, a.building, store)
	line := fmt.Sprintf("Waiting for %s to finish. It shares this service's build cache.\n", name)
	if a.logs == nil {
		return line
	}
	a.logs.writeText(buildLogMeta{
		AccountID:   rel.LogAccountID,
		NamespaceID: rel.NamespaceID,
		ServiceID:   rel.ServiceID,
		ServiceName: rel.ServiceName,
		ReleaseID:   rel.ID,
		RunnerID:    snap.Runner.ID,
	}, line)
	return line
}

// cacheWaitSibling is the name of a release already using this family's cache.
func cacheWaitSibling(snap *api.WatchResponse, building map[string]string, store string) string {
	for id := range building {
		for _, rel := range snap.Releases {
			if rel.ID == id && rel.GitStoreService() == store && rel.ServiceName != "" {
				return rel.ServiceName
			}
		}
	}
	return "another service"
}

// runCheckout prepares a release in the background. A repository host is the tenant's to
// choose, so a slow or silent one must never hold up the rest of the runner: the fetch runs
// without a.mu, in a limited number of slots, with a deadline.
func (a *Agent) runCheckout(ctx context.Context, snap *api.WatchResponse, rel api.Release) {
	a.checkoutSlots <- struct{}{}
	checkoutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), checkoutTimeout)
	sha, refs, err := a.prepareRelease(checkoutCtx, rel)
	treeHere := false
	if rel.ReuseTree != "" {
		treeHere = zfsExists(a.releaseDataset(rel.NamespaceID, rel.ServiceID, rel.ReuseTree))
	}
	if err == nil && reuseCheckout(sha, rel, treeHere) {
		if a.destroyReleaseDataset(rel) {
			cancel()
			<-a.checkoutSlots
			a.mu.Lock()
			a.endBuild(rel.ID)
			delete(a.cacheWaited, rel.ID)
			a.done[rel.ID] = true
			a.mu.Unlock()
			a.log.Info("reusing the existing build", "service", rel.ServiceID, "commit", sha)
			a.report(ctx, "/internal/releases/"+rel.ID+"/status", refs.apply(api.ReleaseStatus{Status: "ready", CommitSHA: sha, DatasetGone: true}))
			return
		}
		a.log.Error("the new checkout could not be removed, so it will be built", "release", rel.ID)
	}
	if err == nil && rel.Compiled && rel.BuildScript == "" {
		mount, merr := zfsMountpoint(a.releaseDataset(rel.NamespaceID, rel.ServiceID, rel.ID))
		if merr != nil {
			err = publishFail(merr)
		} else if _, perr := a.publishCompiled(rel, mount); perr != nil {
			err = perr
		}
	}
	cancel()
	<-a.checkoutSlots

	a.mu.Lock()
	defer a.mu.Unlock()
	a.endBuild(rel.ID)
	delete(a.cacheWaited, rel.ID)
	fail := func(err error) {
		a.done[rel.ID] = true
		gone := a.destroyReleaseDataset(rel)
		a.report(ctx, "/internal/releases/"+rel.ID+"/status", refs.apply(api.ReleaseStatus{Status: "failed", Error: checkoutMessage(err), DatasetGone: gone}))
	}
	if err != nil {
		a.log.Error("checkout failed", "release", rel.ID, "error", redactURLs(err.Error()))
		fail(err)
		return
	}
	a.log.Info("checked out", "service", rel.ServiceID, "ref", rel.Ref, "commit", sha)
	if rel.BuildScript != "" {
		checkout, err := zfsMountpoint(a.releaseDataset(rel.NamespaceID, rel.ServiceID, rel.ID))
		if err != nil {
			fail(err)
			return
		}
		a.startBuild(ctx, snap, rel, sha, checkout, refs)
		return
	}
	a.done[rel.ID] = true
	a.report(ctx, "/internal/releases/"+rel.ID+"/status", refs.apply(api.ReleaseStatus{Status: "ready", CommitSHA: sha}))
}

// refCheck is what a fetch found of the branches a family deploys.
type refCheck struct {
	checked bool
	missing []string
}

// reuseCheckout reports whether this checkout should be discarded. The running
// tree has to be named, the fetched commit has to be that commit, and the tree
// has to still be on this runner. A failed destroy falls through and builds.
func reuseCheckout(sha string, rel api.Release, treeExists bool) bool {
	return rel.ReuseCommit != "" && rel.ReuseTree != "" && sha == rel.ReuseCommit && treeExists
}

func (r refCheck) apply(s api.ReleaseStatus) api.ReleaseStatus {
	s.RefsChecked, s.MissingRefs = r.checked, r.missing
	return s
}

func (a *Agent) prepareRelease(ctx context.Context, rel api.Release) (string, refCheck, error) {
	if err := a.recoverCompiledSwap(rel); err != nil {
		return "", refCheck{}, err
	}
	if rel.SourceFilename != "" {
		sha, err := a.writeEditorSource(rel)
		return sha, refCheck{}, err
	}
	return a.checkout(ctx, rel)
}

// gitStoreLock is the lock for one Git object store.
func (a *Agent) gitStoreLock(serviceID string) *sync.Mutex {
	l, _ := a.gitStores.LoadOrStore(serviceID, &sync.Mutex{})
	return l.(*sync.Mutex)
}

// writeEditorSource materializes a single-file release in the same checkout dataset Git
// releases use. Top-level directories containing volume mount points are preserved; everything
// else is replaced, so build output from an earlier release cannot leak into this one.
func (a *Agent) writeEditorSource(rel api.Release) (string, error) {
	if err := a.createReleaseDataset(rel); err != nil {
		return "", err
	}
	dir, err := zfsMountpoint(a.releaseDataset(rel.NamespaceID, rel.ServiceID, rel.ID))
	if err != nil {
		return "", err
	}
	if err := resetEditorCheckout(dir, rel.SourceFilename, rel.SourceCode, rel.KeepPaths); err != nil {
		return "", err
	}
	a.promoteRelease(rel)
	sum := sha256.Sum256([]byte(rel.SourceFilename + "\x00" + rel.SourceCode))
	return fmt.Sprintf("%x", sum), nil
}

func resetEditorCheckout(dir, filename, code string, keepPaths []string) error {
	keep := map[string]bool{}
	for _, path := range keepPaths {
		if first := strings.Split(filepath.ToSlash(path), "/")[0]; first != "" && first != "." {
			keep[first] = true
		}
	}
	if keep[filename] {
		return fmt.Errorf("source file conflicts with a volume mount")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if keep[entry.Name()] {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(dir, filename), []byte(code), 0o644)
}

// checkout fetches the repository into the store of the release's family (a branch uses its
// parent's, so the repository is fetched once per runner), then checks the release out into
// its own dataset. It reports which of the family's branches the fetch didn't find.
func (a *Agent) checkout(ctx context.Context, rel api.Release) (string, refCheck, error) {
	store := rel.GitStoreService()
	lock := a.gitStoreLock(store)
	lock.Lock()
	defer lock.Unlock()
	var refs refCheck
	if err := a.ensureGitDataset(rel.NamespaceID, store); err != nil {
		return "", refs, err
	}
	if err := a.createReleaseDataset(rel); err != nil {
		return "", refs, err
	}
	dir, err := zfsMountpoint(a.releaseDataset(rel.NamespaceID, rel.ServiceID, rel.ID))
	if err != nil {
		return "", refs, err
	}
	gitDir, err := zfsMountpoint(a.gitDataset(rel.NamespaceID, store))
	if err != nil {
		return "", refs, err
	}
	auth, cleanup, err := a.gitAuth(rel)
	if err != nil {
		return "", refs, err
	}
	defer cleanup()
	git := func(args ...string) (string, error) {
		return runContextEnv(ctx, auth, "git", append([]string{"--git-dir", gitDir, "--work-tree", dir,
			"-c", "safe.directory=*", "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false"}, args...)...)
	}

	// A checkout clones the previous release, whose build could write anything here. Whatever
	// is called .git is removed, never read: git run as root with that config runs its commands.
	if err := os.RemoveAll(filepath.Join(dir, ".git")); err != nil {
		return "", refs, err
	}

	// No remote is configured: the URL is passed to each fetch, and credentials come from
	// the environment gitAuth sets up for this checkout only.
	_, headErr := os.Stat(filepath.Join(gitDir, "HEAD"))
	if headErr != nil {
		if _, err := git("init", "--quiet"); err != nil {
			return "", refs, err
		}
	}
	// A new store, and one created this way, takes one commit of this release's ref.
	// A store that already has history keeps it. Either way only that ref is downloaded.
	oneCommit := headErr != nil
	if !oneCommit {
		if out, _ := git("rev-parse", "--is-shallow-repository"); strings.TrimSpace(out) == "true" {
			oneCommit = true
		}
	}
	listing, err := git("-c", "credential.helper=", "-c", "http.lowSpeedLimit=1024", "-c", "http.lowSpeedTime=60",
		"ls-remote", "--refs", rel.RepoURL)
	if err != nil {
		reason := fetchReason(listing)
		if ctx.Err() != nil {
			reason = "The repository took too long to fetch."
		}
		return "", refs, &fetchError{reason: reason, err: err}
	}
	// Names only. The other branches and tags are not downloaded.
	refs = missingListedRefs(listing, rel.WatchRefs)
	if spec := fetchSpec(listing, rel.Ref); spec != "" {
		args := []string{"-c", "credential.helper=", "-c", "http.lowSpeedLimit=1024", "-c", "http.lowSpeedTime=60",
			"fetch", "--no-tags", "--force"}
		if oneCommit {
			args = append(args, "--depth", "1")
		}
		args = append(args, rel.RepoURL, spec)
		if out, err := git(args...); err != nil {
			reason := fetchReason(out)
			if ctx.Err() != nil {
				reason = "The repository took too long to fetch."
			}
			return "", refs, &fetchError{reason: reason, err: err}
		}
	}

	sha, err := resolveRef(git, rel, oneCommit)
	if err != nil {
		return "", refs, err
	}
	if _, err := git("checkout", "--force", "--detach", sha); err != nil {
		return "", refs, err
	}
	// Volume mount points are untracked directories in the checkout; git clean keeps them.
	clean := []string{"clean", "-ffdx"}
	for _, p := range rel.KeepPaths {
		clean = append(clean, "-e", "/"+p)
	}
	if _, err := git(clean...); err != nil {
		return "", refs, err
	}
	a.promoteRelease(rel)
	return sha, refs, nil
}

// missingListedRefs is which of refs the remote listing has as neither a branch nor a tag.
// The listing is ls-remote output, so the objects behind those names are not in the store.
func missingListedRefs(listing string, refs []string) refCheck {
	out := refCheck{checked: true}
	for _, ref := range refs {
		if !lsRemoteHas(listing, ref) {
			out.missing = append(out.missing, ref)
		}
	}
	return out
}

// fetchSpec is the one ref a checkout downloads. A branch wins when the same name is both.
func fetchSpec(listing, ref string) string {
	if ref == "" || strings.ContainsAny(ref, " \t:*?[^~") || strings.HasPrefix(ref, "-") {
		return ""
	}
	switch listedRefKind(listing, ref) {
	case "branch":
		return "+refs/heads/" + ref + ":refs/remotes/origin/" + ref
	case "tag":
		return "+refs/tags/" + ref + ":refs/tags/" + ref
	}
	return ""
}

// listedRefKind reports whether ref is a branch, a tag, or absent in ls-remote output.
func listedRefKind(listing, ref string) string {
	branch, tag := false, false
	for _, line := range strings.Split(listing, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		switch fields[1] {
		case "refs/heads/" + ref:
			branch = true
		case "refs/tags/" + ref, "refs/tags/" + ref + "^{}":
			tag = true
		}
	}
	if branch {
		return "branch"
	}
	if tag {
		return "tag"
	}
	return ""
}

const gitGenerationProp = "angelcloud:git_generation"

// reconcileGitResets replaces a family's Git store when its generation changed, then downloads
// one commit of each ref the family deploys. It does not touch release checkouts. A runner
// that already has this generation reports it, so the backend can stop sending the URL here
// without stopping it for a runner that has not fetched yet.
func (a *Agent) reconcileGitResets(ctx context.Context, snap *api.WatchResponse) {
	if snap == nil {
		return
	}
	seen := map[string]bool{}
	for _, repo := range snap.Repos {
		if repo.Application || repo.RepoURL == "" || repo.GitGeneration <= 0 {
			continue
		}
		id := repo.GitStoreService()
		if seen[id] {
			continue
		}
		seen[id] = true
		if zfsUserProp(a.gitDataset(repo.NamespaceID, id), gitGenerationProp) == strconv.FormatInt(repo.GitGeneration, 10) {
			if told, ok := a.gitResetTold.Load(id); !ok || told.(int64) != repo.GitGeneration {
				a.gitResetTold.Store(id, repo.GitGeneration)
				a.gitResetNext.Delete(id)
				a.report(ctx, "/internal/git-stores/"+id+"/status", api.GitStatus{Generation: repo.GitGeneration})
			}
			continue
		}
		if a.gitResetCooling(id, repo.GitGeneration) {
			continue
		}
		if _, loaded := a.gitResets.LoadOrStore(id, true); loaded {
			continue
		}
		job := repo
		job.FetchRefs = append([]string(nil), repo.FetchRefs...)
		go func() {
			defer a.gitResets.Delete(id)
			a.resetGitStore(ctx, job)
		}()
	}
}

// gitResetHold is one failed attempt at a generation, and when it may be tried again.
type gitResetHold struct {
	generation int64
	until      time.Time
	tries      int
}

// gitResetCooling reports whether this generation failed recently and should wait.
func (a *Agent) gitResetCooling(id string, generation int64) bool {
	v, ok := a.gitResetNext.Load(id)
	if !ok {
		return false
	}
	hold := v.(gitResetHold)
	return hold.generation == generation && time.Now().Before(hold.until)
}

// gitResetBackoff waits longer after each failed fetch of the same generation, up to 5 minutes.
func (a *Agent) gitResetBackoff(id string, generation int64) {
	tries := 1
	if v, ok := a.gitResetNext.Load(id); ok {
		if hold := v.(gitResetHold); hold.generation == generation {
			tries = hold.tries + 1
		}
	}
	delay := time.Duration(tries) * 30 * time.Second
	if delay > 5*time.Minute {
		delay = 5 * time.Minute
	}
	a.gitResetNext.Store(id, gitResetHold{generation: generation, until: time.Now().Add(delay), tries: tries})
}

// resetGitStore fetches the family's refs into a new dataset, then swaps it in.
// A failed fetch leaves the current store in place. The lock is the same one a checkout
// holds, so the two never write the store together.
func (a *Agent) resetGitStore(ctx context.Context, repo api.Repo) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), checkoutTimeout)
	defer cancel()
	id := repo.GitStoreService()
	lock := a.gitStoreLock(id)
	lock.Lock()
	defer lock.Unlock()
	ds := a.gitDataset(repo.NamespaceID, id)
	if zfsUserProp(ds, gitGenerationProp) == strconv.FormatInt(repo.GitGeneration, 10) {
		a.gitResetTold.Store(id, repo.GitGeneration)
		a.gitResetNext.Delete(id)
		a.report(ctx, "/internal/git-stores/"+id+"/status", api.GitStatus{Generation: repo.GitGeneration})
		return
	}
	if err := a.replaceGitDataset(ctx, repo); err != nil {
		a.gitResetBackoff(id, repo.GitGeneration)
		a.log.Error("resetting a git store", "service", id, "error", redactURLs(err.Error()))
		msg := checkoutMessage(err)
		if len(msg) > 300 {
			msg = msg[:300]
		}
		a.report(ctx, "/internal/git-stores/"+id+"/status", api.GitStatus{Generation: repo.GitGeneration, Error: msg})
		return
	}
	a.gitResetTold.Store(id, repo.GitGeneration)
	a.gitResetNext.Delete(id)
	a.report(ctx, "/internal/git-stores/"+id+"/status", api.GitStatus{Generation: repo.GitGeneration})
}

// replaceGitDataset fetches into a sibling dataset and renames it over the store only
// after the fetch succeeds. The sibling is removed if the fetch fails.
func (a *Agent) replaceGitDataset(ctx context.Context, repo api.Repo) error {
	id := repo.GitStoreService()
	ds := a.gitDataset(repo.NamespaceID, id)
	fresh := ds + "next"
	if zfsExists(fresh) {
		if _, err := run("zfs", "destroy", "-r", fresh); err != nil {
			return err
		}
	}
	if err := a.ensureServiceDataset(repo.NamespaceID, id); err != nil {
		return err
	}
	if _, err := run("zfs", "create", fresh); err != nil {
		return err
	}
	if err := a.fetchFreshStore(ctx, repo, fresh); err != nil {
		_, _ = run("zfs", "destroy", "-r", fresh)
		return err
	}
	if zfsExists(ds) {
		if _, err := run("zfs", "destroy", "-r", ds); err != nil {
			_, _ = run("zfs", "destroy", "-r", fresh)
			return err
		}
	}
	if _, err := run("zfs", "rename", fresh, ds); err != nil {
		return err
	}
	_, err := run("zfs", "set", gitGenerationProp+"="+strconv.FormatInt(repo.GitGeneration, 10), ds)
	return err
}

// fetchFreshStore downloads one commit of each of the family's refs into an empty store.
func (a *Agent) fetchFreshStore(ctx context.Context, repo api.Repo, dataset string) error {
	gitDir, err := zfsMountpoint(dataset)
	if err != nil {
		return err
	}
	rel := api.Release{NamespaceID: repo.NamespaceID, RepoURL: repo.RepoURL, GitUsername: repo.GitUsername, GitPassword: repo.GitPassword, GitSSHKey: repo.GitSSHKey}
	auth, cleanup, err := a.gitAuth(rel)
	if err != nil {
		return err
	}
	defer cleanup()
	git := func(args ...string) (string, error) {
		return runContextEnv(ctx, auth, "git", append([]string{"--git-dir", gitDir,
			"-c", "safe.directory=*", "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false"}, args...)...)
	}
	if _, err := git("init", "--quiet"); err != nil {
		return err
	}
	listing, err := git("-c", "credential.helper=", "-c", "http.lowSpeedLimit=1024", "-c", "http.lowSpeedTime=60",
		"ls-remote", "--refs", repo.RepoURL)
	if err != nil {
		if ctx.Err() != nil {
			return &fetchError{reason: "The repository took too long to fetch.", err: err}
		}
		return &fetchError{reason: fetchReason(listing), err: err}
	}
	for _, ref := range repo.FetchRefs {
		spec := fetchSpec(listing, ref)
		if spec == "" {
			continue
		}
		out, err := git("-c", "credential.helper=", "-c", "http.lowSpeedLimit=1024", "-c", "http.lowSpeedTime=60",
			"fetch", "--no-tags", "--force", "--depth", "1", repo.RepoURL, spec)
		if err != nil {
			if ctx.Err() != nil {
				return &fetchError{reason: "The repository took too long to fetch.", err: err}
			}
			return &fetchError{reason: fetchReason(out), err: err}
		}
	}
	return nil
}

// ensureGitDataset makes the service's git object store.
func (a *Agent) ensureGitDataset(namespaceID, serviceID string) error {
	ds := a.gitDataset(namespaceID, serviceID)
	if zfsExists(ds) {
		return nil
	}
	if err := a.ensureServiceDataset(namespaceID, serviceID); err != nil {
		return err
	}
	_, err := run("zfs", "create", ds)
	return err
}

// createReleaseDataset makes the release's checkout. When the previous release's dataset
// is here, the new one is a clone of it, so unchanged files take no extra space.
func (a *Agent) createReleaseDataset(rel api.Release) error {
	if err := a.ensureServiceDataset(rel.NamespaceID, rel.ServiceID); err != nil {
		return err
	}
	dest := a.releaseDataset(rel.NamespaceID, rel.ServiceID, rel.ID)
	if zfsExists(dest) {
		return nil
	}
	if rel.CloneFrom != "" && rel.CloneFrom != rel.ID {
		src := a.releaseDataset(rel.NamespaceID, rel.ServiceID, rel.CloneFrom)
		if zfsExists(src) {
			// Named for this release, so a snapshot left by an earlier clone is never
			// reused. That leftover is the previous tree, not the files here now.
			snap := src + "@" + rel.ID
			if strings.ContainsAny(rel.ID, "@/ \t") || rel.ID == "" {
				return fmt.Errorf("release id %q cannot name a snapshot", rel.ID)
			}
			if !zfsExists(snap) {
				if _, err := run("zfs", "snapshot", snap); err != nil {
					return err
				}
			}
			_, err := run("zfs", "clone", snap, dest)
			return err
		}
	}
	_, err := run("zfs", "create", dest)
	return err
}

// promoteRelease lets the previous release's dataset be destroyed on its own once this
// clone no longer depends on it. It reports whether the checkout is safe to leave
// unpromoted: not a clone, already promoted, or the dataset is already gone. When
// promotion was needed but failed, the caller must not destroy any release of the
// service this pass, or the destroy can take this clone with it.
func (a *Agent) promoteRelease(rel api.Release) bool {
	ds := a.releaseDataset(rel.NamespaceID, rel.ServiceID, rel.ID)
	if !zfsExists(ds) {
		return true
	}
	out, err := run("zfs", "get", "-Hp", "-o", "value", "origin", ds)
	if err != nil {
		a.log.Error("reading checkout origin", "release", rel.ID, "error", err)
		return false
	}
	if origin := strings.TrimSpace(out); origin == "" || origin == "-" {
		return true
	}
	if _, err := run("zfs", "promote", ds); err != nil {
		a.log.Error("promoting checkout", "release", rel.ID, "error", err)
		return false
	}
	return true
}

// destroyReleaseDataset removes a release's checkout. It reports whether the dataset is gone.
// The snapshot it was cloned from goes with it, once nothing else is cloned from that snapshot.
func (a *Agent) destroyReleaseDataset(rel api.Release) bool {
	ds := a.releaseDataset(rel.NamespaceID, rel.ServiceID, rel.ID)
	gone := true
	if zfsExists(ds) {
		origin := zfsOrigin(ds)
		if _, err := run("zfs", "destroy", "-r", ds); err != nil {
			a.log.Error("destroying checkout", "release", rel.ID, "error", err)
			gone = false
		} else {
			a.dropCloneSnapshot(origin)
		}
	}
	// A compiled publish names these beside the checkout. Drop them with it.
	for _, extra := range []string{ds + "-bin", ds + "-full"} {
		if !zfsExists(extra) {
			continue
		}
		if _, err := run("zfs", "destroy", "-r", extra); err != nil {
			a.log.Error("destroying compiled dataset", "release", rel.ID, "dataset", extra, "error", err)
			gone = false
		}
	}
	return gone
}

// zfsOrigin is the snapshot a dataset was cloned from. Empty when it is not a clone.
func zfsOrigin(dataset string) string {
	out, err := run("zfs", "get", "-Hp", "-o", "value", "origin", dataset)
	if err != nil {
		return ""
	}
	origin := strings.TrimSpace(out)
	if origin == "" || origin == "-" {
		return ""
	}
	return origin
}

// dropCloneSnapshot removes a checkout's origin snapshot once no clone still uses it.
func (a *Agent) dropCloneSnapshot(origin string) {
	if origin == "" || !strings.HasPrefix(origin, a.cfg.ZFSPrefix+"/repos/") {
		return
	}
	if snapshotHasClones(origin) || !zfsExists(origin) {
		return
	}
	if _, err := run("zfs", "destroy", origin); err != nil {
		a.log.Error("removing checkout snapshot", "snapshot", origin, "error", err)
	}
}

// dropLingeringCloneSnapshots removes @next snapshots nothing is cloned from.
// Older runners left that snapshot on the new checkout after the previous one was destroyed.
// Once a pass finds none, later passes skip the listing.
func (a *Agent) dropLingeringCloneSnapshots() {
	if a.cloneSnapsSwept {
		return
	}
	root := a.cfg.ZFSPrefix + "/repos"
	if !zfsExists(root) {
		a.cloneSnapsSwept = true
		return
	}
	out, err := run("zfs", "list", "-H", "-t", "snapshot", "-o", "name", "-r", root)
	if err != nil {
		if strings.Contains(err.Error(), "no datasets available") {
			a.cloneSnapsSwept = true
			return
		}
		a.log.Error("listing checkout snapshots", "error", err)
		return
	}
	found := false
	for _, name := range strings.Split(strings.TrimSpace(out), "\n") {
		if strings.HasSuffix(name, "@next") {
			found = true
			a.dropCloneSnapshot(name)
		}
	}
	if !found {
		a.cloneSnapsSwept = true
	}
}

// snapshotHasClones reports whether a snapshot is still the origin of a dataset.
// A missing snapshot, or one we cannot read, is treated as in use.
func snapshotHasClones(snap string) bool {
	out, err := run("zfs", "get", "-Hp", "-o", "value", "clones", snap)
	if err != nil {
		return true
	}
	clones := strings.TrimSpace(out)
	return clones != "" && clones != "-"
}

// reconcileQuotas creates repos/<namespace> and sets its quota from the watch.
func (a *Agent) reconcileQuotas(snap *api.WatchResponse) {
	for _, q := range snap.Quotas {
		ds := a.cfg.ZFSPrefix + "/repos/" + q.NamespaceID
		if err := a.ensureNamespaceRoot("repos", q.NamespaceID); err != nil {
			a.log.Error("preparing repository storage", "namespace", q.NamespaceID, "error", err)
			continue
		}
		val := "none"
		if q.Bytes != nil {
			val = strconv.FormatInt(*q.Bytes, 10)
		}
		if _, err := run("zfs", "set", "quota="+val, ds); err != nil {
			a.log.Error("setting repository quota", "namespace", q.NamespaceID, "error", err)
		}
	}
}

// treesToPromote lists the checkout datasets to promote before a drop. A newer release can
// still be a clone of an older one, for example when two deploys overlap; until the
// current tree is promoted, the older release's dataset cannot be destroyed. A tree is
// promoted only for a service that has a pending drop, and only once per pass.
func treesToPromote(drops []api.RepoDrop, repos []api.Repo, cells []api.Cell) []api.Release {
	dropping := map[string]bool{}
	for _, d := range drops {
		dropping[d.ServiceID] = true
	}
	seen := map[string]bool{}
	var out []api.Release
	add := func(namespaceID, serviceID, treeID string) {
		if treeID == "" || !dropping[serviceID] {
			return
		}
		key := namespaceID + "\x00" + serviceID + "\x00" + treeID
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, api.Release{ID: treeID, NamespaceID: namespaceID, ServiceID: serviceID})
	}
	for _, r := range repos {
		add(r.NamespaceID, r.ServiceID, r.TreeID)
	}
	for _, c := range cells {
		add(c.NamespaceID, c.ServiceID, c.TreeID)
	}
	return out
}

// blockedDrops maps each service whose current checkout failed to promote to true.
// Destroying an old release then could destroy the clone with it, so its drops wait
// for a later pass.
func blockedDrops(failed []api.Release) map[string]bool {
	blocked := map[string]bool{}
	for _, rel := range failed {
		blocked[rel.NamespaceID+"\x00"+rel.ServiceID] = true
	}
	return blocked
}

// reconcileDrops destroys the release datasets the backend has marked, and only those.
func (a *Agent) reconcileDrops(ctx context.Context, snap *api.WatchResponse) {
	var failed []api.Release
	for _, rel := range treesToPromote(snap.Drops, snap.Repos, snap.Cells) {
		if !a.promoteRelease(rel) {
			failed = append(failed, rel)
		}
	}
	blocked := blockedDrops(failed)
	for _, d := range snap.Drops {
		if blocked[d.NamespaceID+"\x00"+d.ServiceID] {
			continue
		}
		existed := zfsExists(a.releaseDataset(d.NamespaceID, d.ServiceID, d.ID))
		if !a.destroyReleaseDataset(api.Release{ID: d.ID, NamespaceID: d.NamespaceID, ServiceID: d.ServiceID}) {
			continue
		}
		if existed {
			a.log.Info("checkout destroyed", "release", d.ID)
		}
		a.report(ctx, "/internal/releases/"+d.ID+"/status", api.ReleaseStatus{DatasetGone: true})
	}
	a.dropLingeringCloneSnapshots()
}

// measureRepoUsage records zfs used for each namespace dataset and each service under it,
// for the next heartbeat.
func (a *Agent) measureRepoUsage(snap *api.WatchResponse) {
	root := a.cfg.ZFSPrefix + "/repos"
	if !zfsExists(root) {
		a.setRepoUsage(a.withVolumeRoots(map[string]api.RepoDisk{}))
		return
	}
	// Depth 3 includes each family cache as well as namespace and service totals.
	space, err := zfsSpace(root, 3, "used")
	if err != nil {
		a.log.Warn("measuring repository usage", "error", err)
		return
	}
	usage := map[string]api.RepoDisk{}
	for _, q := range snap.Quotas {
		disk := usage[q.NamespaceID]
		if used, ok := space[root+"/"+q.NamespaceID]["used"]; ok {
			disk.Used = used
		}
		usage[q.NamespaceID] = disk
	}
	for _, repo := range snap.Repos {
		disk := usage[repo.NamespaceID]
		if disk.Services == nil {
			disk.Services = map[string]int64{}
		}
		if used, ok := space[a.serviceDataset(repo.NamespaceID, repo.ServiceID)]["used"]; ok {
			disk.Services[repo.ServiceID] = used
		}
		usage[repo.NamespaceID] = disk
	}
	for _, store := range cacheStores(snap) {
		disk := usage[store.namespaceID]
		ds := a.serviceDataset(store.namespaceID, store.serviceID)
		_, haveDataset := space[ds]
		var datasetUsed int64
		if haveDataset {
			datasetUsed = space[ds]["used"]
		}
		cache := a.cacheDataset(store.namespaceID, store.serviceID)
		cacheUsed, haveCache := space[cache]["used"]
		usage[store.namespaceID] = noteFamilyDataset(disk, store.serviceID, datasetUsed, haveDataset, cacheUsed, haveCache)
	}
	// Depth 2 under the root is repos/<namespace>/<service>. Every one is reported, so the
	// backend can tell which ones it no longer knows.
	for ds := range space {
		rel, ok := strings.CutPrefix(ds, root+"/")
		if !ok {
			continue
		}
		namespaceID, serviceID, hasService := strings.Cut(rel, "/")
		if strings.Contains(serviceID, "/") {
			continue
		}
		disk := usage[namespaceID]
		if hasService {
			disk.Datasets = append(disk.Datasets, serviceID)
		}
		usage[namespaceID] = disk
	}
	a.setRepoUsage(a.withVolumeRoots(usage))
}

// setRepoUsage publishes a fresh usage map for heartbeats. The map is never changed after.
func (a *Agent) setRepoUsage(usage map[string]api.RepoDisk) { a.repoUsage.Store(&usage) }

// loadRepoUsage is the last measured usage, or nil before the first measurement.
func (a *Agent) loadRepoUsage() map[string]api.RepoDisk {
	if p := a.repoUsage.Load(); p != nil {
		return *p
	}
	return nil
}

// cacheStore is a service that holds a family's Git store and build cache.
type cacheStore struct {
	namespaceID string
	serviceID   string
}

// cacheStores is every family store named by a repo or a release. A branch names its parent.
func cacheStores(snap *api.WatchResponse) []cacheStore {
	if snap == nil {
		return nil
	}
	seen := map[string]bool{}
	var out []cacheStore
	add := func(namespaceID, serviceID string) {
		if namespaceID == "" || serviceID == "" {
			return
		}
		key := namespaceID + "\x00" + serviceID
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, cacheStore{namespaceID: namespaceID, serviceID: serviceID})
	}
	for _, repo := range snap.Repos {
		id := repo.ServiceID
		if repo.GitStore != "" {
			id = repo.GitStore
		}
		add(repo.NamespaceID, id)
	}
	for _, rel := range snap.Releases {
		add(rel.NamespaceID, rel.GitStoreService())
	}
	return out
}

// noteFamilyDataset records a cache, and the parent dataset when the parent has nothing
// else on this runner. A service already listed keeps the used value from its own dataset.
func noteFamilyDataset(disk api.RepoDisk, serviceID string, datasetUsed int64, haveDataset bool, cacheUsed int64, haveCache bool) api.RepoDisk {
	if disk.Services == nil {
		disk.Services = map[string]int64{}
	}
	if _, ok := disk.Services[serviceID]; !ok && haveDataset {
		disk.Services[serviceID] = datasetUsed
	}
	if haveCache {
		if disk.Caches == nil {
			disk.Caches = map[string]int64{}
		}
		disk.Caches[serviceID] = cacheUsed
	}
	return disk
}

// withVolumeRoots adds every namespace with a volumes/<namespace>, so an empty one is reported.
func (a *Agent) withVolumeRoots(usage map[string]api.RepoDisk) map[string]api.RepoDisk {
	root := a.cfg.ZFSPrefix + "/volumes"
	if !zfsExists(root) {
		return usage
	}
	space, err := zfsSpace(root, 1, "used")
	if err != nil {
		a.log.Warn("listing volume roots", "error", err)
		return usage
	}
	for ds := range space {
		namespaceID, ok := strings.CutPrefix(ds, root+"/")
		if !ok {
			continue
		}
		disk := usage[namespaceID]
		disk.VolumeRoot = true
		usage[namespaceID] = disk
	}
	return usage
}

// reconcileNamespaceDrops destroys the roots of namespaces that no longer exist, or have
// nothing left on this runner, once they're empty. A root with anything in it stays: its
// children have their own rules, and a volume is never destroyed this way.
func (a *Agent) reconcileNamespaceDrops(snap *api.WatchResponse) {
	inUse := map[string]bool{}
	for _, c := range snap.Cells {
		inUse[c.NamespaceID] = true
	}
	for _, r := range snap.Releases {
		inUse[r.NamespaceID] = true
	}
	for _, r := range snap.Repos {
		inUse[r.NamespaceID] = true
	}
	for _, v := range snap.Volumes {
		inUse[v.NamespaceID] = true
	}
	for _, q := range snap.Quotas {
		inUse[q.NamespaceID] = true
	}
	for _, k := range snap.NamespaceKeys {
		inUse[k.NamespaceID] = true
	}
	for _, namespaceID := range snap.NamespaceDrops {
		if !recordIDRe.MatchString(namespaceID) {
			a.log.Error("refusing to drop a namespace root: invalid id", "namespace", namespaceID)
			continue
		}
		if inUse[namespaceID] {
			a.log.Error("refusing to drop a namespace root: still in use", "namespace", namespaceID)
			continue
		}
		for _, kind := range []string{"repos", "volumes"} {
			a.dropEmptyRoot(a.cfg.ZFSPrefix+"/"+kind+"/"+namespaceID, namespaceID)
		}
		if a.cfg.KnownHostsDir != "" {
			_ = os.Remove(a.knownHostsFile(namespaceID))
		}
	}
}

func (a *Agent) dropEmptyRoot(root, namespaceID string) {
	if !zfsExists(root) {
		return
	}
	children, err := run("zfs", "list", "-H", "-d", "1", "-t", "all", "-o", "name", root)
	if err != nil {
		a.log.Error("checking a namespace root", "dataset", root, "error", err)
		return
	}
	// The list includes the root itself.
	if strings.Count(strings.TrimSpace(children), "\n") > 0 {
		return
	}
	// A root holds no files of its own. If it's somehow got some, leave it for an operator.
	// A locked root can't be read, and the backend sends no key for a namespace it drops.
	dir, err := zfsMountpoint(root)
	switch {
	case err == nil:
		entries, err := os.ReadDir(dir)
		if err != nil {
			a.log.Error("checking a namespace root", "dataset", root, "error", err)
			return
		}
		if len(entries) > 0 {
			a.log.Warn("a deleted namespace's root isn't empty, and was left alone", "dataset", root)
			return
		}
	case errors.Is(err, errNotMounted):
		status, err := run("zfs", "get", "-H", "-o", "value", "keystatus", root)
		if err != nil || strings.TrimSpace(status) != "unavailable" {
			a.log.Warn("a deleted namespace's root isn't mounted, and was left alone", "dataset", root)
			return
		}
	default:
		a.log.Error("checking a namespace root", "dataset", root, "error", err)
		return
	}
	// Not recursive: if anything has appeared since, zfs refuses.
	if _, err := run("zfs", "destroy", root); err != nil {
		a.log.Error("destroying a namespace root", "dataset", root, "error", err)
		return
	}
	a.log.Info("destroyed a deleted namespace's root", "namespace", namespaceID, "dataset", root)
}

// A record id: 15 lowercase letters or digits. Nothing else may reach zfs destroy.
var recordIDRe = regexp.MustCompile(`^[a-z0-9]{15}$`)

// reconcileServiceDrops destroys the service datasets the backend has marked, because their
// services no longer exist, and only those. Anything still in use here is refused: that would
// mean the backend and this runner disagree, and data must never go on a disagreement.
func (a *Agent) reconcileServiceDrops(snap *api.WatchResponse) {
	inUse := map[string]bool{}
	for _, c := range snap.Cells {
		inUse[c.ServiceID] = true
	}
	for _, r := range snap.Releases {
		inUse[r.ServiceID] = true
	}
	for _, r := range snap.Repos {
		inUse[r.ServiceID] = true
	}
	for _, v := range snap.Volumes {
		if v.ServiceID != "" {
			inUse[v.ServiceID] = true
		}
	}
	for _, c := range a.state.Cells {
		inUse[c.Service] = true
	}
	for _, service := range a.building {
		inUse[service] = true
	}
	for _, d := range snap.ServiceDrops {
		if !recordIDRe.MatchString(d.NamespaceID) || !recordIDRe.MatchString(d.ServiceID) {
			a.log.Error("refusing to drop a service dataset: invalid id", "namespace", d.NamespaceID, "service", d.ServiceID)
			continue
		}
		if inUse[d.ServiceID] {
			a.log.Error("refusing to drop a service dataset: still in use", "namespace", d.NamespaceID, "service", d.ServiceID)
			continue
		}
		ds := a.serviceDataset(d.NamespaceID, d.ServiceID)
		if !zfsExists(ds) {
			continue
		}
		if _, err := run("zfs", "destroy", "-r", ds); err != nil {
			a.log.Error("destroying a leftover service dataset", "namespace", d.NamespaceID, "service", d.ServiceID, "error", err)
			continue
		}
		a.log.Info("destroyed a leftover service dataset", "namespace", d.NamespaceID, "service", d.ServiceID)
	}
}

type refError struct{ ref string }

// resolveRef is the commit a release checks out, after the fetch. The ref may be a branch, a
// tag or a commit. A pinned commit is checked out exactly, fetched by its hash if no branch has
// it any more, and is never looked up as a branch or tag. oneCommit fetches that hash as a
// single commit, which is how a new store is filled.
func resolveRef(git func(args ...string) (string, error), rel api.Release, oneCommit bool) (string, error) {
	if rel.Commit != "" {
		sha := ""
		for attempt := 0; attempt < 2 && sha != rel.Commit; attempt++ {
			if attempt == 1 {
				args := []string{"-c", "credential.helper=", "fetch", "--no-tags"}
				if oneCommit {
					args = append(args, "--depth", "1")
				}
				args = append(args, rel.RepoURL, rel.Commit)
				if _, err := git(args...); err != nil {
					break
				}
			}
			if out, err := git("rev-parse", "--verify", "--quiet", "--end-of-options", rel.Commit+"^{commit}"); err == nil {
				sha = strings.TrimSpace(out)
			}
		}
		if sha != rel.Commit {
			return "", &commitError{commit: rel.Commit}
		}
		return sha, nil
	}
	for _, candidate := range []string{"refs/remotes/origin/" + rel.Ref, "refs/tags/" + rel.Ref, rel.Ref} {
		if out, err := git("rev-parse", "--verify", "--quiet", candidate+"^{commit}"); err == nil {
			return strings.TrimSpace(out), nil
		}
	}
	return "", &refError{ref: rel.Ref}
}

// commitError is a pinned commit the repository doesn't have.
type commitError struct{ commit string }

func (e *commitError) Error() string { return "unknown commit " + e.commit }

func (e *refError) Error() string { return "unknown ref " + e.ref }

// fetchError is a failed fetch, with a reason the service's owner can act on.
type fetchError struct {
	reason string
	err    error
}

func (e *fetchError) Error() string { return e.err.Error() }
func (e *fetchError) Unwrap() error { return e.err }

// repoStorageFull is what the service's owner sees when the namespace's repository quota, or
// the disk itself, has no room for a fetch or a checkout.
const repoStorageFull = "This namespace has run out of repository storage. Clear a build cache, make the repository smaller, or ask your administrator for a higher limit."

// outOfSpace says whether a git or system error is the quota or the disk running out. Git only
// gives the system's text, which FreeBSD spells "Disc quota exceeded" and Linux "Disk".
func outOfSpace(err error, out string) bool {
	if err != nil && (errors.Is(err, syscall.EDQUOT) || errors.Is(err, syscall.ENOSPC)) {
		return true
	}
	s := strings.ToLower(out)
	return strings.Contains(s, "disc quota exceeded") || strings.Contains(s, "disk quota exceeded") || strings.Contains(s, "quota exceeded") || strings.Contains(s, "no space left on device")
}

// fetchReason explains git's fetch output in terms of the repository URL.
func fetchReason(out string) string {
	s := strings.ToLower(out)
	switch {
	case outOfSpace(nil, out):
		return repoStorageFull
	case strings.Contains(s, "authentication failed"), strings.Contains(s, "could not read username"),
		strings.Contains(s, "error: 401"), strings.Contains(s, "error: 403"):
		return "Authentication failed. Check the repository's credentials."
	case strings.Contains(s, "remote host identification has changed"), strings.Contains(s, "host key verification failed"):
		return "The repository host's identity changed since it was first trusted. Contact your administrator if you expected this."
	case strings.Contains(s, "permission denied (publickey"):
		return "Access denied. Add the secret's public key to the repository as a deploy key."
	case strings.Contains(s, "not found"), strings.Contains(s, "error: 404"), strings.Contains(s, "does not appear to be a git repository"):
		return "Repository not found. Check the URL, and add credentials if the repository is private."
	case strings.Contains(s, "certificate"), strings.Contains(s, "ssl"):
		return "The repository host's certificate couldn't be verified."
	case strings.Contains(s, "could not resolve host"), strings.Contains(s, "failed to connect"),
		strings.Contains(s, "connection refused"), strings.Contains(s, "timed out"),
		strings.Contains(s, "could not resolve hostname"), strings.Contains(s, "connection closed"):
		return "The repository host couldn't be reached."
	}
	return "The repository couldn't be fetched."
}

// checkoutMessage is what the service's owner sees for a failed checkout: never commands,
// paths or credentials. The full error goes to the runner's log.
func checkoutMessage(err error) string {
	var fe *fetchError
	var re *refError
	var ce *commitError
	var pub *publishError
	switch {
	case errors.As(err, &pub):
		return pub.reason
	case errors.As(err, &fe):
		return fe.reason
	case errors.As(err, &re):
		return "No branch, tag or commit named " + re.ref + " in the repository."
	case errors.As(err, &ce):
		return "Commit " + ce.commit[:min(12, len(ce.commit))] + " isn't in the repository. It may have been removed by a force push."
	case outOfSpace(err, err.Error()):
		return repoStorageFull
	}
	return "The checkout couldn't be prepared. If this keeps happening, contact your administrator."
}

func (a *Agent) report(ctx context.Context, path string, body any) {
	a.reportGRPC(ctx, path, body)
}

// userinfo matches the credentials part of a URL (scheme://user:secret@host).
var userinfo = regexp.MustCompile(`(://)[^/@\s]+@`)

// redactURLs removes credentials embedded in URLs from a message.
func redactURLs(s string) string {
	return userinfo.ReplaceAllString(s, "$1***@")
}
