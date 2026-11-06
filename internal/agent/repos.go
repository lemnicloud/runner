package agent

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"angelcloud/backend/api"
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

// legacyRepoDataset is a checkout from before each release had its own dataset.
func (a *Agent) legacyRepoDataset(serviceID string) string {
	return a.cfg.ZFSPrefix + "/repos/" + serviceID
}

func (a *Agent) legacyGitDataset(serviceID string) string {
	return a.cfg.ZFSPrefix + "/gitdirs/" + serviceID
}

// cellRepoDataset is the dataset a cell mounts at /srv. A release dataset wins. An
// application mounts the empty service dataset. Anything older falls back to repos/<service>.
func (a *Agent) cellRepoDataset(cell api.Cell) (string, error) {
	if cell.Application {
		ds := a.serviceDataset(cell.NamespaceID, cell.ServiceID)
		if !zfsExists(ds) {
			if _, err := run("zfs", "create", "-p", ds); err != nil {
				return "", err
			}
		}
		return ds, nil
	}
	if cell.TreeID != "" {
		if ds := a.releaseDataset(cell.NamespaceID, cell.ServiceID, cell.TreeID); zfsExists(ds) {
			return ds, nil
		}
	}
	legacy := a.legacyRepoDataset(cell.ServiceID)
	if !zfsExists(legacy) {
		return "", fmt.Errorf("service repository: the checkout isn't on this machine")
	}
	return legacy, nil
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
	busy := map[string]bool{} // services with a build running: their checkout is in use
	for _, svc := range a.building {
		busy[svc] = true
	}
	for _, rel := range snap.Releases {
		if _, running := a.building[rel.ID]; a.done[rel.ID] || running {
			continue
		}
		if busy[rel.ServiceID] {
			continue // after the current build
		}
		a.report(ctx, "/internal/releases/"+rel.ID+"/status", api.ReleaseStatus{Status: "checking_out"})
		sha, err := a.prepareRelease(rel)
		if err != nil {
			a.log.Error("checkout failed", "release", rel.ID, "error", redactURLs(err.Error()))
			a.done[rel.ID] = true
			gone := a.destroyReleaseDataset(rel)
			a.report(ctx, "/internal/releases/"+rel.ID+"/status", api.ReleaseStatus{Status: "failed", Error: checkoutMessage(err), DatasetGone: gone})
			continue
		}
		a.log.Info("checked out", "service", rel.ServiceID, "ref", rel.Ref, "commit", sha)
		if rel.BuildScript != "" {
			checkout, err := zfsMountpoint(a.releaseDataset(rel.NamespaceID, rel.ServiceID, rel.ID))
			if err != nil {
				a.done[rel.ID] = true
				gone := a.destroyReleaseDataset(rel)
				a.report(ctx, "/internal/releases/"+rel.ID+"/status", api.ReleaseStatus{Status: "failed", Error: checkoutMessage(err), DatasetGone: gone})
				continue
			}
			a.startBuild(ctx, snap, rel, sha, checkout)
			busy[rel.ServiceID] = true
			continue
		}
		a.done[rel.ID] = true
		a.report(ctx, "/internal/releases/"+rel.ID+"/status", api.ReleaseStatus{Status: "ready", CommitSHA: sha})
	}
}

func (a *Agent) prepareRelease(rel api.Release) (string, error) {
	if rel.SourceFilename != "" {
		return a.writeEditorSource(rel)
	}
	return a.checkout(rel)
}

// writeEditorSource materializes a single-file release in the same checkout dataset Git
// releases use. Top-level directories containing volume mount points are preserved; everything
// else is replaced, so build output from an earlier release cannot leak into this one.
func (a *Agent) writeEditorSource(rel api.Release) (string, error) {
	if _, err := a.createReleaseDataset(rel); err != nil {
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

func (a *Agent) checkout(rel api.Release) (string, error) {
	if err := a.ensureGitDataset(rel.NamespaceID, rel.ServiceID); err != nil {
		return "", err
	}
	if _, err := a.createReleaseDataset(rel); err != nil {
		return "", err
	}
	dir, err := zfsMountpoint(a.releaseDataset(rel.NamespaceID, rel.ServiceID, rel.ID))
	if err != nil {
		return "", err
	}
	gitDir, err := zfsMountpoint(a.gitDataset(rel.NamespaceID, rel.ServiceID))
	if err != nil {
		return "", err
	}
	git := func(args ...string) (string, error) {
		return run("git", append([]string{"--git-dir", gitDir, "--work-tree", dir,
			"-c", "safe.directory=*", "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false"}, args...)...)
	}

	// Checkouts from before gitdirs kept .git in the checkout: move it out once. Anything
	// else called .git there (a build could make one) is removed, never trusted.
	if fi, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
		if _, err := os.Stat(filepath.Join(gitDir, "HEAD")); err != nil && fi.IsDir() && fi.Mode()&os.ModeSymlink == 0 {
			if _, err := run("cp", "-Rp", filepath.Join(dir, ".git")+"/.", gitDir); err != nil {
				return "", err
			}
		}
		if err := os.RemoveAll(filepath.Join(dir, ".git")); err != nil {
			return "", err
		}
	}

	// The URL may carry credentials (https://user:token@host/repo.git). It is passed to
	// each fetch and never stored: no remote is configured, so nothing contains it.
	if _, err := os.Stat(filepath.Join(gitDir, "HEAD")); err != nil {
		if _, err := git("init", "--quiet"); err != nil {
			return "", err
		}
	}
	_, _ = git("remote", "remove", "origin") // checkouts made before this change stored one
	if out, err := git("-c", "credential.helper=", "fetch", "--prune", "--tags", "--force", rel.RepoURL,
		"+refs/heads/*:refs/remotes/origin/*"); err != nil {
		return "", &fetchError{reason: fetchReason(out), err: err}
	}

	// The ref may be a branch, a tag or a commit.
	var sha string
	for _, candidate := range []string{"refs/remotes/origin/" + rel.Ref, "refs/tags/" + rel.Ref, rel.Ref} {
		if out, err := git("rev-parse", "--verify", "--quiet", candidate+"^{commit}"); err == nil {
			sha = strings.TrimSpace(out)
			break
		}
	}
	if sha == "" {
		return "", &refError{ref: rel.Ref}
	}
	if _, err := git("checkout", "--force", "--detach", sha); err != nil {
		return "", err
	}
	// Volume mount points are untracked directories in the checkout; git clean keeps them.
	clean := []string{"clean", "-ffdx"}
	for _, p := range rel.KeepPaths {
		clean = append(clean, "-e", "/"+p)
	}
	if _, err := git(clean...); err != nil {
		return "", err
	}
	a.promoteRelease(rel)
	return sha, nil
}

// ensureGitDataset makes the service's git object store, moving one left at the old
// gitdirs/<service> path the first time.
func (a *Agent) ensureGitDataset(namespaceID, serviceID string) error {
	ds := a.gitDataset(namespaceID, serviceID)
	if zfsExists(ds) {
		return nil
	}
	parent := a.serviceDataset(namespaceID, serviceID)
	if !zfsExists(parent) {
		if _, err := run("zfs", "create", "-p", parent); err != nil {
			return err
		}
	}
	if old := a.legacyGitDataset(serviceID); zfsExists(old) {
		_, err := run("zfs", "rename", old, ds)
		return err
	}
	_, err := run("zfs", "create", ds)
	return err
}

// createReleaseDataset makes the release's checkout. When the previous release's dataset
// is here, the new one is a clone of it, so unchanged files take no extra space.
func (a *Agent) createReleaseDataset(rel api.Release) (bool, error) {
	parent := a.serviceDataset(rel.NamespaceID, rel.ServiceID)
	if !zfsExists(parent) {
		if _, err := run("zfs", "create", "-p", parent); err != nil {
			return false, err
		}
	}
	dest := a.releaseDataset(rel.NamespaceID, rel.ServiceID, rel.ID)
	if zfsExists(dest) {
		return false, nil
	}
	if rel.CloneFrom != "" && rel.CloneFrom != rel.ID {
		src := a.releaseDataset(rel.NamespaceID, rel.ServiceID, rel.CloneFrom)
		if zfsExists(src) {
			snap := src + "@next"
			if !zfsExists(snap) {
				if _, err := run("zfs", "snapshot", snap); err != nil {
					return false, err
				}
			}
			if _, err := run("zfs", "clone", snap, dest); err != nil {
				return false, err
			}
			return true, nil
		}
	}
	_, err := run("zfs", "create", dest)
	return false, err
}

// promoteRelease lets the previous release's dataset be destroyed on its own once this
// clone no longer depends on it.
func (a *Agent) promoteRelease(rel api.Release) {
	ds := a.releaseDataset(rel.NamespaceID, rel.ServiceID, rel.ID)
	out, err := run("zfs", "get", "-Hp", "-o", "value", "origin", ds)
	if err != nil {
		return
	}
	if origin := strings.TrimSpace(out); origin == "" || origin == "-" {
		return
	}
	if _, err := run("zfs", "promote", ds); err != nil {
		a.log.Error("promoting checkout", "release", rel.ID, "error", err)
	}
}

// destroyReleaseDataset removes a release's checkout. It reports whether the dataset is gone.
func (a *Agent) destroyReleaseDataset(rel api.Release) bool {
	ds := a.releaseDataset(rel.NamespaceID, rel.ServiceID, rel.ID)
	if !zfsExists(ds) {
		return true
	}
	_, err := run("zfs", "destroy", "-r", ds)
	if err != nil {
		a.log.Error("destroying checkout", "release", rel.ID, "error", err)
	}
	return err == nil
}

// reconcileQuotas creates repos/<namespace> and sets its quota from the watch.
func (a *Agent) reconcileQuotas(snap *api.WatchResponse) {
	for _, q := range snap.Quotas {
		ds := a.cfg.ZFSPrefix + "/repos/" + q.NamespaceID
		if !zfsExists(ds) {
			if _, err := run("zfs", "create", "-p", ds); err != nil {
				a.log.Error("preparing repository storage", "namespace", q.NamespaceID, "error", err)
				continue
			}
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

// reconcileDrops destroys the release datasets the backend has marked, and only those.
func (a *Agent) reconcileDrops(ctx context.Context, snap *api.WatchResponse) {
	for _, d := range snap.Drops {
		ds := a.releaseDataset(d.NamespaceID, d.ServiceID, d.ID)
		if zfsExists(ds) {
			if _, err := run("zfs", "destroy", "-r", ds); err != nil {
				a.log.Error("destroying checkout", "release", d.ID, "error", err)
				continue
			}
			a.log.Info("checkout destroyed", "release", d.ID)
		}
		a.report(ctx, "/internal/releases/"+d.ID+"/status", api.ReleaseStatus{DatasetGone: true})
	}
}

// retireLegacyRepos removes a checkout left at repos/<service> once a cell no longer mounts it
// and the service has a dataset under its namespace.
func (a *Agent) retireLegacyRepos(snap *api.WatchResponse) {
	for _, repo := range snap.Repos {
		if !zfsExists(a.serviceDataset(repo.NamespaceID, repo.ServiceID)) {
			continue
		}
		legacy := a.legacyRepoDataset(repo.ServiceID)
		if !zfsExists(legacy) {
			continue
		}
		mp, err := zfsMountpoint(legacy)
		if err != nil || mp == "" || mp == "none" || a.fstabReferences(mp) {
			continue
		}
		if _, err := run("zfs", "destroy", "-r", legacy); err != nil {
			a.log.Error("removing the old checkout", "service", repo.ServiceID, "error", err)
			continue
		}
		a.log.Info("removed the old checkout", "service", repo.ServiceID)
	}
}

// fstabReferences reports whether a jail fstab still mounts this host path.
func (a *Agent) fstabReferences(mountpoint string) bool {
	entries, err := os.ReadDir(a.cfg.JailConfDir)
	if err != nil {
		return true // keep the dataset until the directory can be read
	}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".fstab") {
			continue
		}
		body, err := os.ReadFile(filepath.Join(a.cfg.JailConfDir, entry.Name()))
		if err != nil {
			return true
		}
		if strings.Contains(string(body), mountpoint+"\t") {
			return true
		}
	}
	return false
}

// measureRepoUsage records zfs used for each namespace dataset and each service under it,
// plus a checkout still at the old path, for the next heartbeat.
func (a *Agent) measureRepoUsage(snap *api.WatchResponse) {
	root := a.cfg.ZFSPrefix + "/repos"
	if !zfsExists(root) {
		a.repoUsage = map[string]api.RepoDisk{}
		return
	}
	// Depth 2 is repos/<namespace>/<service>. used on the service includes its git store and releases.
	space, err := zfsSpace(root, 2, "used")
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
		if used, ok := space[a.legacyRepoDataset(repo.ServiceID)]["used"]; ok {
			disk.Used += used
			disk.Services[repo.ServiceID] += used
		}
		usage[repo.NamespaceID] = disk
	}
	a.repoUsage = usage
}

type refError struct{ ref string }

func (e *refError) Error() string { return "unknown ref " + e.ref }

// fetchError is a failed fetch, with a reason the service's owner can act on.
type fetchError struct {
	reason string
	err    error
}

func (e *fetchError) Error() string { return e.err.Error() }
func (e *fetchError) Unwrap() error { return e.err }

// fetchReason explains git's fetch output in terms of the repository URL.
func fetchReason(out string) string {
	s := strings.ToLower(out)
	switch {
	case strings.Contains(s, "authentication failed"), strings.Contains(s, "could not read username"),
		strings.Contains(s, "error: 401"), strings.Contains(s, "error: 403"):
		return "Authentication failed. Check the access token in the repository URL."
	case strings.Contains(s, "not found"), strings.Contains(s, "error: 404"), strings.Contains(s, "does not appear to be a git repository"):
		return "Repository not found. Check the URL, and include an access token if the repository is private."
	case strings.Contains(s, "certificate"), strings.Contains(s, "ssl"):
		return "The repository host's certificate couldn't be verified."
	case strings.Contains(s, "could not resolve host"), strings.Contains(s, "failed to connect"),
		strings.Contains(s, "connection refused"), strings.Contains(s, "timed out"):
		return "The repository host couldn't be reached."
	}
	return "The repository couldn't be fetched."
}

// checkoutMessage is what the service's owner sees for a failed checkout: never commands,
// paths or credentials. The full error goes to the runner's log.
func checkoutMessage(err error) string {
	var fe *fetchError
	var re *refError
	switch {
	case errors.As(err, &fe):
		return fe.reason
	case errors.As(err, &re):
		return "No branch, tag or commit named " + re.ref + " in the repository."
	}
	return "The checkout couldn't be prepared. If this keeps happening, contact your administrator."
}

func (a *Agent) report(ctx context.Context, path string, body any) {
	if a.cfg.GRPCTarget != "" {
		a.reportGRPC(ctx, path, body)
		return
	}
	if _, err := a.client.call(ctx, http.MethodPost, path, body, nil); err != nil {
		a.log.Warn("report failed", "path", path, "error", err)
	}
}

// userinfo matches the credentials part of a URL (scheme://user:secret@host).
var userinfo = regexp.MustCompile(`(://)[^/@\s]+@`)

// redactURLs removes credentials embedded in URLs from a message.
func redactURLs(s string) string {
	return userinfo.ReplaceAllString(s, "$1***@")
}
