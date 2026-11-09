package agent

import (
	"errors"
	"os/exec"
	"strings"
	"testing"

	"angelcloud/backend/api"
)

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestResolvePinnedCommit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	src := t.TempDir()
	gitIn(t, src, "init", "--quiet", "--initial-branch=main")
	gitIn(t, src, "config", "uploadpack.allowAnySHA1InWant", "true")
	gitIn(t, src, "commit", "--quiet", "--allow-empty", "-m", "first")
	first := gitIn(t, src, "rev-parse", "HEAD")
	gitIn(t, src, "commit", "--quiet", "--allow-empty", "-m", "second")
	tip := gitIn(t, src, "rev-parse", "HEAD")
	// A branch named like the first commit, pointing at the tip: a pinned commit never reads it.
	gitIn(t, src, "branch", first, tip)
	// A commit no branch has, like a force-pushed one a host still serves by hash.
	gitIn(t, src, "checkout", "--quiet", "--detach")
	gitIn(t, src, "commit", "--quiet", "--allow-empty", "-m", "orphaned")
	orphan := gitIn(t, src, "rev-parse", "HEAD")
	gitIn(t, src, "update-ref", "refs/pull/1/head", orphan)
	gitIn(t, src, "checkout", "--quiet", "main")

	store := t.TempDir()
	gitIn(t, store, "init", "--quiet", "--bare")
	git := func(args ...string) (string, error) {
		out, err := exec.Command("git", append([]string{"--git-dir", store}, args...)...).CombinedOutput()
		return string(out), err
	}
	if out, err := git("fetch", "--quiet", src, "+refs/heads/*:refs/remotes/origin/*"); err != nil {
		t.Fatalf("fetch: %v: %s", err, out)
	}

	for name, c := range map[string]struct {
		rel  api.Release
		want string
	}{
		"a branch follows its tip":                 {api.Release{RepoURL: src, Ref: "main"}, tip},
		"a pinned commit, not the tip":             {api.Release{RepoURL: src, Ref: first, Commit: first}, first},
		"a pinned commit only fetchable by hash":   {api.Release{RepoURL: src, Ref: orphan, Commit: orphan}, orphan},
		"an unpinned ref named like a commit wins": {api.Release{RepoURL: src, Ref: first}, tip},
	} {
		got, err := resolveRef(git, c.rel, false)
		if err != nil || got != c.want {
			t.Errorf("%s: got %q, %v, want %q", name, got, err, c.want)
		}
	}

	missing := strings.Repeat("ab", 20)
	_, err := resolveRef(git, api.Release{RepoURL: src, Ref: missing, Commit: missing}, false)
	var ce *commitError
	if !errors.As(err, &ce) {
		t.Fatalf("an unknown pinned commit: %v", err)
	}
	if msg := checkoutMessage(err); !strings.Contains(msg, "Commit abababababab isn't in the repository") {
		t.Errorf("message %q", msg)
	}
}
