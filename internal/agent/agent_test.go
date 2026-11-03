package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"angelcloud/backend/api"
)

func TestAddresses(t *testing.T) {
	host, jail := addresses("100.96.1.0/24", 11)
	if host != "100.96.1.22" || jail != "100.96.1.23" {
		t.Errorf("got %s / %s", host, jail)
	}
}

func TestFreeIndexSkipsUsed(t *testing.T) {
	s := &state{Cells: map[string]*localCell{"a": {Index: 1}, "b": {Index: 3}}}
	if n, ok := s.freeIndex(); !ok || n != 2 {
		t.Errorf("freeIndex = %d, %v; want 2", n, ok)
	}
}

func TestLogCaptureMigrationCompletesOnce(t *testing.T) {
	lc := &localCell{Generation: 3}
	if !needsLogMigration(lc) {
		t.Fatal("version-zero cell did not request migration")
	}
	beginLogMigration(lc)
	if needsLogMigration(lc) {
		t.Fatal("pending migration would restart the cell again")
	}
	legacy := t.TempDir()
	if err := os.WriteFile(filepath.Join(legacy, "service.log"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	finishLogMigration(lc, legacy)
	if lc.LogCaptureVersion != 1 || lc.LogMigrationPending {
		t.Fatalf("migration state = %+v", lc)
	}
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Fatalf("legacy directory remains: %v", err)
	}
	if needsLogMigration(lc) {
		t.Fatal("completed migration would run again")
	}
	s := &state{Cells: map[string]*localCell{"old": {Generation: 1}, "not-started": {}}}
	if s.logCaptureMigrated() {
		t.Fatal("state with a running legacy cell was marked migrated")
	}
	s.Cells["old"].LogCaptureVersion = 1
	if !s.logCaptureMigrated() {
		t.Fatal("not-started cells should not hold up managed log cleanup")
	}
}

func TestShellProgram(t *testing.T) {
	if shellProgram("/bin/sh") != "/bin/sh" || shellProgram("/usr/local/bin/bash") != "/usr/local/bin/bash" {
		t.Fatal("a plain path was refused")
	}
	for _, bad := range []string{"", "sh", "/bin/sh -i", "/bin/../sh", "/bin/sh;id"} {
		if shellProgram(bad) != "" {
			t.Fatalf("accepted %q", bad)
		}
	}
}

func TestShellQuote(t *testing.T) {
	if got := shellQuote(`it's`); got != `'it'\''s'` {
		t.Errorf("got %s", got)
	}
	if got, ok := unshellQuote(shellQuote(`it's`)); !ok || got != `it's` {
		t.Errorf("unquote = %q %v", got, ok)
	}
	if got, ok := unshellQuote(shellQuote("")); !ok || got != "" {
		t.Errorf("unquote empty = %q %v", got, ok)
	}
}

func TestRedactURLs(t *testing.T) {
	in := "git fetch https://ada:tok3n@git.example.com/acme/app.git: exit status 128"
	if got := redactURLs(in); got != "git fetch https://***@git.example.com/acme/app.git: exit status 128" {
		t.Errorf("got %s", got)
	}
}

func TestCheckoutMessage(t *testing.T) {
	cases := map[string]error{
		"Authentication failed. Check the access token in the repository URL.":                           &fetchError{reason: fetchReason("remote: unauthorized\nfatal: Authentication failed for 'https://h/r.git/'"), err: errors.New("git -C /zroot/x fetch")},
		"Repository not found. Check the URL, and include an access token if the repository is private.": &fetchError{reason: fetchReason("fatal: repository 'https://h/r.git/' not found"), err: errors.New("x")},
		"The repository host couldn't be reached.":                                                       &fetchError{reason: fetchReason("fatal: unable to access 'https://h/r.git/': Could not resolve host: h"), err: errors.New("x")},
		"No branch, tag or commit named dev in the repository.":                                          fmt.Errorf("wrapped: %w", &refError{ref: "dev"}),
		"The checkout couldn't be prepared. If this keeps happening, contact your administrator.":        errors.New("zfs create -p zroot/angelcloud/repos/x: exit status 1"),
	}
	for want, err := range cases {
		if got := checkoutMessage(err); got != want {
			t.Errorf("checkoutMessage(%v) = %q, want %q", err, got, want)
		}
	}
}

func TestRenderDNS(t *testing.T) {
	net := &api.CellNetwork{ID: "net1", Name: "backend", VXLANID: 1, Bits: 16}
	snap := &api.WatchResponse{
		Cells: []api.Cell{
			{ID: "a", DesiredState: "running", Network: net},
			{ID: "b", DesiredState: "stopped", Network: net}, // retired: no longer answered
			{ID: "c", DesiredState: "running"},               // not in a network
		},
		Networks: []api.NetworkDNS{{ID: "net1", Name: "backend", Records: map[string][]string{"api": {"10.10.0.2", "10.10.0.3"}}}},
	}
	ips := map[string]string{"a": "100.96.1.3", "b": "100.96.1.5", "c": "100.96.1.7"}
	got := renderDNS(snap, func(id string) string { return ips[id] })
	for _, want := range []string{
		`local-zone: "internal." static`,
		`access-control-view: 100.96.1.3/32 "n-net1"`,
		`local-zone: "backend.internal." static`,
		`local-data: "api.backend.internal. 5 IN A 10.10.0.2"`,
		`local-data: "api.backend.internal. 5 IN A 10.10.0.3"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "100.96.1.5") || strings.Contains(got, "100.96.1.7") {
		t.Errorf("only running networked cells get the view:\n%s", got)
	}
}

func TestPrepareMountPoint(t *testing.T) {
	repo := t.TempDir()
	if err := os.Symlink("/etc", filepath.Join(repo, "evil")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "README"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := prepareMountPoint(repo, "data/uploads"); err != nil {
		t.Fatalf("nested mount point: %v", err)
	}
	if fi, err := os.Lstat(filepath.Join(repo, "data", "uploads")); err != nil || !fi.IsDir() {
		t.Errorf("data/uploads wasn't created as a directory: %v", err)
	}
	var ce *cellError
	for path, want := range map[string]string{"evil": "symlink", "evil/x": "symlink", "README": "file", "README/x": "file", "a/../b": "isn't valid"} {
		err := prepareMountPoint(repo, path)
		if !errors.As(err, &ce) || !strings.Contains(ce.msg, want) {
			t.Errorf("prepareMountPoint(%q) = %v, want a %q error", path, err, want)
		}
	}
	if _, err := os.Lstat("/etc/x"); err == nil {
		t.Fatal("followed a symlink out of the checkout")
	}
}

func TestBuildHelpers(t *testing.T) {
	tl := &tail{max: 8}
	fmt.Fprint(tl, "hello ")
	fmt.Fprint(tl, "world!")
	if tl.String() != "o world!" {
		t.Errorf("tail = %q", tl.String())
	}
	env := strings.Join(buildEnv(map[string]string{"HOME": "/tmp", "NODE_ENV": "production"}), " ")
	if !strings.Contains(env, "HOME=/home/svc") || !strings.Contains(env, "NODE_ENV=production") || strings.Contains(env, "HOME=/tmp") {
		t.Errorf("build env = %s", env)
	}
	if msg := buildMessage(errBuildTimeout); !strings.Contains(msg, "30 minutes") {
		t.Errorf("timeout message = %q", msg)
	}
	exit := exec.Command("sh", "-c", "exit 3").Run()
	if msg := buildMessage(exit); !strings.Contains(msg, "exit status 3") {
		t.Errorf("exit message = %q", msg)
	}
}

func TestNetworkCaps(t *testing.T) {
	up, down := pipesFor(11)
	if up != 23 || down != 24 {
		t.Errorf("pipesFor(11) = %d, %d", up, down)
	}
	if bwArg(0) != "0" || bwArg(100) != "100Mbit/s" {
		t.Errorf("bwArg = %q, %q", bwArg(0), bwArg(100))
	}
	gotUp, gotDown := netBandwidth(json.RawMessage(`{"net_up_mbps":100}`))
	if gotUp != 100 || gotDown != 0 {
		t.Errorf("one cap = %d up, %d down", gotUp, gotDown)
	}
	if u, d := netBandwidth(json.RawMessage(`{"net_up_mbps":-5,"net_down_mbps":40}`)); u != 0 || d != 40 {
		t.Errorf("negative cap = %d up, %d down", u, d)
	}
	cfg := pipeConfig(23, 0)
	if strings.Join(cfg, " ") != "pipe 23 config bw 0 queue 256KB" {
		t.Errorf("unlimited pipe = %v", cfg)
	}
	del := deletePipeArgs(11)
	if len(del) != 2 || strings.Join(del[0], " ") != "pipe delete 23" || strings.Join(del[1], " ") != "pipe delete 24" {
		t.Errorf("delete args = %v", del)
	}

	const ep, host, jailIP = "aj11", "100.96.1.22", "100.96.1.23"
	plain := anchorRules(ep, host, jailIP, 3000, 0, 0)
	if plain != "pass in quick on aj11a inet to any keep state\n"+
		"pass out quick on aj11a inet proto tcp from 100.96.1.22 to 100.96.1.23 port 3000\n" {
		t.Errorf("uncapped rules =\n%s", plain)
	}
	capped := anchorRules(ep, host, jailIP, 3000, 23, 24)
	if !strings.Contains(capped, "keep state dnpipe (23, 24)\n") || !strings.Contains(capped, "port 3000 dnpipe (24, 23)\n") {
		t.Errorf("capped rules =\n%s", capped)
	}
	worker := anchorRules(ep, host, jailIP, 0, 23, 24)
	if strings.Contains(worker, "pass out") || !strings.Contains(worker, "dnpipe (23, 24)") {
		t.Errorf("worker rules =\n%s", worker)
	}
}

func TestRctlRules(t *testing.T) {
	got := rctlRules(json.RawMessage(`{"cpu": 0.5, "memory_mb": 256, "disk_read_mbps": 20, "disk_write_mbps": 10}`))
	for _, want := range []string{"pcpu:deny=50", "memoryuse:sigkill=256M", "readbps:throttle=20m", "writebps:throttle=10m"} {
		if !slices.Contains(got, want) {
			t.Errorf("rules %v lack %s", got, want)
		}
	}
	// No disk limits on the tier: no disk rules.
	for _, r := range rctlRules(json.RawMessage(`{"cpu": 0.5, "memory_mb": 256}`)) {
		if strings.Contains(r, "bps") || strings.Contains(r, "iops") {
			t.Errorf("unexpected rule %s", r)
		}
	}
}
