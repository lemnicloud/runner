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
	"strings"

	"angelcloud/backend/api"
)

func (a *Agent) repoDataset(serviceID string) string {
	return a.cfg.ZFSPrefix + "/repos/" + serviceID
}

// gitDataset holds a service's git metadata, outside its checkout: cells and builds see the
// checkout, never .git. A build runs untrusted code with the checkout writable, and git
// config or hooks it could plant there would run as root on the next checkout.
func (a *Agent) gitDataset(serviceID string) string {
	return a.cfg.ZFSPrefix + "/gitdirs/" + serviceID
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
			a.report(ctx, "/internal/releases/"+rel.ID+"/status", api.ReleaseStatus{Status: "failed", Error: checkoutMessage(err)})
			continue
		}
		a.log.Info("checked out", "service", rel.ServiceID, "ref", rel.Ref, "commit", sha)
		if rel.BuildScript != "" {
			checkout, err := zfsMountpoint(a.repoDataset(rel.ServiceID))
			if err != nil {
				a.done[rel.ID] = true
				a.report(ctx, "/internal/releases/"+rel.ID+"/status", api.ReleaseStatus{Status: "failed", Error: checkoutMessage(err)})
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
	dataset := a.repoDataset(rel.ServiceID)
	if !zfsExists(dataset) {
		if _, err := run("zfs", "create", "-p", dataset); err != nil {
			return "", err
		}
	}
	dir, err := zfsMountpoint(dataset)
	if err != nil {
		return "", err
	}
	if err := resetEditorCheckout(dir, rel.SourceFilename, rel.SourceCode, rel.KeepPaths); err != nil {
		return "", err
	}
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
	var dir, gitDir string
	for _, d := range []struct {
		ds   string
		path *string
	}{{a.repoDataset(rel.ServiceID), &dir}, {a.gitDataset(rel.ServiceID), &gitDir}} {
		if !zfsExists(d.ds) {
			if _, err := run("zfs", "create", "-p", d.ds); err != nil {
				return "", err
			}
		}
		mp, err := zfsMountpoint(d.ds)
		if err != nil {
			return "", err
		}
		*d.path = mp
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
	return sha, nil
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
