package agent

import (
	"context"
	"net"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"angelcloud/backend/api"
)

const testNamespace = "namespaceaaaaaa"

// bareRepo makes a repository with one commit, and returns the bare copy's path.
func bareRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	work := filepath.Join(root, "work")
	for _, args := range [][]string{
		{"init", "--quiet", "-b", "main", work},
		{"-C", work, "-c", "user.name=t", "-c", "user.email=t@example.test", "commit", "--quiet", "--allow-empty", "-m", "first"},
		{"clone", "--quiet", "--bare", work, filepath.Join(root, "repo.git")},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	return filepath.Join(root, "repo.git")
}

// fetch tests credentials against local fixtures; network policy is tested separately.
func fetch(t *testing.T, a *Agent, rel api.Release) (string, error) {
	t.Helper()
	env, cleanup, err := a.gitCredentialEnv(rel)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	gitDir := t.TempDir()
	if out, err := exec.Command("git", "init", "--quiet", "--bare", gitDir).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return runContextEnv(ctx, env, "git", "--git-dir", gitDir, "-c", "credential.helper=", "fetch", rel.RepoURL, "+refs/heads/*:refs/remotes/origin/*")
}

func TestGitAuthHTTPS(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git isn't installed")
	}
	repo := bareRepo(t)
	gitPath, _ := exec.LookPath("git")
	backend := &cgi.Handler{Path: gitPath, Args: []string{"http-backend"},
		Env: []string{"GIT_PROJECT_ROOT=" + filepath.Dir(repo), "GIT_HTTP_EXPORT_ALL=1"}}
	var sawUser string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || p != "ghp_secret" {
			w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		sawUser = u
		backend.ServeHTTP(w, r)
	}))
	defer srv.Close()
	a := &Agent{cfg: &Config{KnownHostsDir: t.TempDir()}}
	url := srv.URL + "/repo.git"

	if _, err := fetch(t, a, api.Release{NamespaceID: testNamespace, RepoURL: url, GitUsername: "erin", GitPassword: "ghp_secret"}); err != nil || sawUser != "erin" {
		t.Fatalf("fetch with credentials: %v, user %q", err, sawUser)
	}
	if _, err := fetch(t, a, api.Release{NamespaceID: testNamespace, RepoURL: url, GitPassword: "ghp_secret"}); err != nil || sawUser != "git" {
		t.Fatalf("fetch with a token only: %v, user %q", err, sawUser)
	}
	out, err := fetch(t, a, api.Release{NamespaceID: testNamespace, RepoURL: url, GitPassword: "wrong"})
	if err == nil || fetchReason(out) != "Authentication failed. Check the repository's credentials." {
		t.Fatalf("wrong password: %v, %q", err, fetchReason(out))
	}
	if strings.Contains(err.Error(), "wrong") {
		t.Fatal("the password reached the error")
	}
	out, err = fetch(t, a, api.Release{NamespaceID: testNamespace, RepoURL: url})
	if err == nil || fetchReason(out) != "Authentication failed. Check the repository's credentials." {
		t.Fatalf("no credentials: %v, %q", err, fetchReason(out))
	}
}

func TestGitAuthSSH(t *testing.T) {
	sshd := "/usr/sbin/sshd"
	if _, err := os.Stat(sshd); err != nil {
		t.Skip("sshd isn't installed")
	}
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("ssh-keygen isn't installed")
	}
	me, _ := user.Current()
	repo := bareRepo(t)
	dir := t.TempDir()
	keygen := func(path string) {
		if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", path).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	keygen(filepath.Join(dir, "client"))
	keygen(filepath.Join(dir, "host1"))
	keygen(filepath.Join(dir, "host2"))
	pub, _ := os.ReadFile(filepath.Join(dir, "client.pub"))
	if err := os.WriteFile(filepath.Join(dir, "authorized_keys"), pub, 0o600); err != nil {
		t.Fatal(err)
	}
	private, _ := os.ReadFile(filepath.Join(dir, "client"))

	start := func(hostKey string) (string, func()) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
		l.Close()
		cmd := exec.Command(sshd, "-D", "-e", "-f", "/dev/null", "-p", port, "-o", "ListenAddress=127.0.0.1",
			"-h", filepath.Join(dir, hostKey), "-o", "AuthorizedKeysFile="+filepath.Join(dir, "authorized_keys"),
			"-o", "StrictModes=no", "-o", "UsePAM=no", "-o", "PasswordAuthentication=no",
			"-o", "PidFile=none", "-o", "AllowUsers="+me.Username)
		if err := cmd.Start(); err != nil {
			t.Skip("sshd can't run here:", err)
		}
		for i := 0; i < 50; i++ {
			if c, err := net.Dial("tcp", "127.0.0.1:"+port); err == nil {
				c.Close()
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		return "ssh://" + me.Username + "@127.0.0.1:" + port + repo, func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait() }
	}

	a := &Agent{cfg: &Config{KnownHostsDir: t.TempDir()}}
	url, stop := start("host1")
	rel := api.Release{NamespaceID: testNamespace, RepoURL: url, GitSSHKey: string(private)}
	if out, err := fetch(t, a, rel); err != nil {
		if strings.Contains(out, "Connection closed") || strings.Contains(out, "Connection reset") {
			stop()
			t.Skip("sshd refuses this user here:", out)
		}
		t.Fatalf("first fetch: %v", err)
	}
	if b, _ := os.ReadFile(a.knownHostsFile(testNamespace)); !strings.Contains(string(b), "ssh-ed25519") {
		t.Fatalf("the host key wasn't trusted: %q", b)
	}
	if _, err := fetch(t, a, rel); err != nil {
		t.Fatalf("second fetch: %v", err)
	}
	other := api.Release{NamespaceID: testNamespace, RepoURL: url}
	if out, err := fetch(t, a, other); err == nil || fetchReason(out) != "Access denied. Add the secret's public key to the repository as a deploy key." {
		t.Fatalf("without the key: %v, %q", err, fetchReason(out))
	}
	stop()

	// A host whose key differs from the one trusted for its address is refused.
	url2, stop2 := start("host2")
	defer stop2()
	port := strings.Split(strings.TrimPrefix(url2, "ssh://"+me.Username+"@127.0.0.1:"), "/")[0]
	h1pub, _ := os.ReadFile(filepath.Join(dir, "host1.pub"))
	fields := strings.Fields(string(h1pub))
	if err := os.WriteFile(a.knownHostsFile(testNamespace), []byte("[127.0.0.1]:"+port+" "+fields[0]+" "+fields[1]+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := fetch(t, a, api.Release{NamespaceID: testNamespace, RepoURL: url2, GitSSHKey: string(private)})
	if err == nil || !strings.HasPrefix(fetchReason(out), "The repository host's identity changed") {
		t.Fatalf("changed host key: %v, %q", err, fetchReason(out))
	}
	if strings.Contains(out, "PRIVATE KEY") {
		t.Fatal("the key reached git's output")
	}
}

func TestPinnedHostsRefuseOthers(t *testing.T) {
	a := &Agent{cfg: &Config{KnownHostsDir: t.TempDir()}}
	if err := a.prepareKnownHosts(testNamespace); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(a.cfg.KnownHostsDir, "pinned"))
	for _, h := range []string{"github.com ssh-ed25519", "gitlab.com ssh-ed25519", "bitbucket.org ssh-ed25519"} {
		if !strings.Contains(string(b), h) {
			t.Errorf("%s isn't pinned", h)
		}
	}
	if err := a.prepareKnownHosts("../etc"); err == nil {
		t.Fatal("accepted a path as a namespace")
	}
}
