package agent

import (
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"angelcloud/backend/api"
)

func branchRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	src := t.TempDir()
	gitIn(t, src, "init", "--quiet", "--initial-branch=main")
	gitIn(t, src, "commit", "--quiet", "--allow-empty", "-m", "first")
	gitIn(t, src, "branch", "staging")
	gitIn(t, src, "tag", "-a", "v1", "-m", "v1")
	return src
}

func TestMissingListedRefs(t *testing.T) {
	listing := "aaa\trefs/heads/main\nbbb\trefs/heads/staging\nccc\trefs/tags/v1\n"
	got := missingListedRefs(listing, []string{"main", "staging", "v1", "gone"})
	if !got.checked || strings.Join(got.missing, ",") != "gone" {
		t.Fatalf("missing = %+v", got)
	}
	// A branch deleted upstream is absent from the next listing.
	listing = "aaa\trefs/heads/main\nccc\trefs/tags/v1\n"
	if got := missingListedRefs(listing, []string{"main", "staging"}); strings.Join(got.missing, ",") != "staging" {
		t.Fatalf("after delete = %+v", got)
	}
}

func TestFetchOneCommit(t *testing.T) {
	src := branchRepo(t)
	gitIn(t, src, "commit", "--quiet", "--allow-empty", "-m", "second")
	first := gitIn(t, src, "rev-parse", "HEAD~1")
	tip := gitIn(t, src, "rev-parse", "HEAD")
	store := t.TempDir()
	gitIn(t, store, "init", "--quiet", "--bare")
	git := func(args ...string) (string, error) {
		out, err := exec.Command("git", append([]string{"--git-dir", store}, args...)...).CombinedOutput()
		return string(out), err
	}
	listing, err := git("ls-remote", "--refs", src)
	if err != nil {
		t.Fatalf("ls-remote: %v: %s", err, listing)
	}
	spec := fetchSpec(listing, "main")
	if spec != "+refs/heads/main:refs/remotes/origin/main" {
		t.Fatalf("spec = %q", spec)
	}
	if spec := fetchSpec(listing, "v1"); spec != "+refs/tags/v1:refs/tags/v1" {
		t.Fatalf("tag spec = %q", spec)
	}
	if out, err := git("fetch", "--quiet", "--no-tags", "--depth", "1", src, spec); err != nil {
		t.Fatalf("fetch: %v: %s", err, out)
	}
	if got, err := git("rev-parse", "refs/remotes/origin/main"); err != nil || strings.TrimSpace(got) != tip {
		t.Fatalf("tip = %q, %v", got, err)
	}
	if shallow, err := git("rev-parse", "--is-shallow-repository"); err != nil || strings.TrimSpace(shallow) != "true" {
		t.Fatalf("shallow = %q, %v", shallow, err)
	}
	// The parent commit, the other branch, and the tag were not downloaded.
	if _, err := git("cat-file", "-t", first); err == nil {
		t.Fatalf("parent %s was downloaded", first)
	}
	if _, err := git("rev-parse", "--verify", "--quiet", "refs/tags/v1"); err == nil {
		t.Fatal("tag object was downloaded")
	}
	if _, err := git("rev-parse", "--verify", "--quiet", "refs/remotes/origin/staging"); err == nil {
		t.Fatal("staging was downloaded")
	}
}

func TestProbeRepository(t *testing.T) {
	src := branchRepo(t)
	a := &Agent{cfg: &Config{KnownHostsDir: t.TempDir()}, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	rel := api.Release{NamespaceID: testNamespace, RepoURL: src}
	for ref, want := range map[string]bool{"main": true, "staging": true, "v1": true, "": true, "nope": false} {
		ok, msg := a.probeRepository(context.Background(), rel, ref)
		if ok != want {
			t.Errorf("%q: ok = %v, %s", ref, ok, msg)
		}
		if !ok && msg != "No branch or tag named nope in the repository." {
			t.Errorf("%q: message %q", ref, msg)
		}
	}
	ok, msg := a.probeRepository(context.Background(), api.Release{NamespaceID: testNamespace, RepoURL: filepath.Join(t.TempDir(), "missing")}, "main")
	if ok || !strings.HasPrefix(msg, "Repository not found.") {
		t.Fatalf("missing repository: %v %q", ok, msg)
	}
}

func TestLsRemoteHas(t *testing.T) {
	out := "abc\trefs/heads/main\nabd\trefs/tags/v1\nabe\trefs/tags/v1^{}\n"
	for ref, want := range map[string]bool{"main": true, "v1": true, "mai": false, "heads/main": false} {
		if lsRemoteHas(out, ref) != want {
			t.Errorf("%q: want %v", ref, want)
		}
	}
}

func TestCopyVolumeTree(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(src, "data", "nested"), 0o750))
	must(os.WriteFile(filepath.Join(src, "data", "nested", "db.sqlite"), []byte("rows"), 0o640))
	must(os.WriteFile(filepath.Join(src, "top.txt"), []byte("hello"), 0o604))
	must(os.Symlink("data/nested/db.sqlite", filepath.Join(src, "link")))
	must(os.Symlink("/etc/passwd", filepath.Join(src, "outside")))
	must(syscall.Mkfifo(filepath.Join(src, "pipe"), 0o600))
	must(os.MkdirAll(filepath.Join(src, "._angelcloud-storage", "multipart-upload"), 0o700))
	old := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	must(os.Chtimes(filepath.Join(src, "top.txt"), old, old))
	must(os.Chtimes(filepath.Join(src, "data"), old, old))
	// Left over from a copy cut short: replaced.
	must(os.WriteFile(filepath.Join(dst, "stale"), []byte("x"), 0o600))

	from, err := os.Open(src)
	must(err)
	defer from.Close()
	to, err := os.Open(dst)
	must(err)
	defer to.Close()
	must(clearDir(context.Background(), to))
	must(copyVolumeTree(context.Background(), from, to))

	if b, err := os.ReadFile(filepath.Join(dst, "data", "nested", "db.sqlite")); err != nil || string(b) != "rows" {
		t.Fatalf("nested file: %q %v", b, err)
	}
	for path, mode := range map[string]os.FileMode{"top.txt": 0o604, "data": 0o750 | os.ModeDir, "data/nested/db.sqlite": 0o640} {
		if fi, err := os.Lstat(filepath.Join(dst, path)); err != nil || fi.Mode() != mode {
			t.Errorf("%s mode = %v, %v", path, fi.Mode(), err)
		}
	}
	for _, path := range []string{"top.txt", "data"} {
		if fi, _ := os.Lstat(filepath.Join(dst, path)); !fi.ModTime().Equal(old) {
			t.Errorf("%s mtime = %v", path, fi.ModTime())
		}
	}
	if target, err := os.Readlink(filepath.Join(dst, "link")); err != nil || target != "data/nested/db.sqlite" {
		t.Errorf("link = %q %v", target, err)
	}
	if target, err := os.Readlink(filepath.Join(dst, "outside")); err != nil || target != "/etc/passwd" {
		t.Errorf("a link out of the volume is copied as a link, not followed: %q %v", target, err)
	}
	for _, gone := range []string{"pipe", "stale", "._angelcloud-storage"} {
		if _, err := os.Lstat(filepath.Join(dst, gone)); !os.IsNotExist(err) {
			t.Errorf("%s copied: %v", gone, err)
		}
	}
}
