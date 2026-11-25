package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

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
}

// The script on fd 3 reaches the command, multi-line values included, and the shell closes it.
func TestJailEnvPrelude(t *testing.T) {
	envFile, err := inputPipe(envScript(map[string]string{"KEY": "line one\nit's two", "bad name": "x", "OTHER": "2"}))
	if err != nil {
		t.Fatal(err)
	}
	defer envFile.Close()
	cmd := exec.Command("/bin/sh", "-c", jailEnvPrelude+`printf '%s|%s|%s' "$KEY" "$OTHER" "$(ls /dev/fd/3 2>/dev/null)"`)
	cmd.Env = jailExecEnv
	cmd.ExtraFiles = []*os.File{envFile}
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if want := "line one\nit's two|2|"; string(out) != want {
		t.Errorf("got %q, want %q", out, want)
	}
	if strings.Contains(strings.Join(cmd.Env, " "), "KEY") {
		t.Error("the variables reached the host process")
	}
}

// A deadline ends the command and everything it started, even one holding the output open.
func TestRunContextKillsChildren(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := runContext(ctx, "/bin/sh", "-c", "sleep 30 & wait")
	if err == nil {
		t.Fatal("no error at the deadline")
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("took %s", took)
	}
}

func TestShellEnvScript(t *testing.T) {
	path := filepath.Join(t.TempDir(), "env")
	if err := os.WriteFile(path, []byte(envScript(map[string]string{"PEM": "a\nb"})), 0o400); err != nil {
		t.Fatal(err)
	}
	if got := shellEnvScript(path, "svc", "/home/svc"); !strings.Contains(got, "export PEM='a\nb'\n") || !strings.HasSuffix(got, "export TERM=xterm-256color\n") {
		t.Errorf("script = %q", got)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if got := shellEnvScript(link, "svc", "/home/svc"); strings.Contains(got, "PEM") {
		t.Errorf("followed a symlink: %q", got)
	}
}

func TestWriteNewFileReplacesSymlink(t *testing.T) {
	dir := t.TempDir()
	victim := filepath.Join(dir, "victim")
	if err := os.WriteFile(victim, []byte("host file"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "env")
	if err := os.Symlink(victim, path); err != nil {
		t.Fatal(err)
	}
	if err := writeNewFile(path, "new", 0o600, -1); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "host file" {
		t.Errorf("wrote through the symlink: %q", b)
	}
	if b, _ := os.ReadFile(path); string(b) != "new" {
		t.Errorf("file = %q", b)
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
		"Authentication failed. Check the repository's credentials.":                              &fetchError{reason: fetchReason("remote: unauthorized\nfatal: Authentication failed for 'https://h/r.git/'"), err: errors.New("git -C /zroot/x fetch")},
		"Repository not found. Check the URL, and add credentials if the repository is private.":  &fetchError{reason: fetchReason("fatal: repository 'https://h/r.git/' not found"), err: errors.New("x")},
		"The repository host couldn't be reached.":                                                &fetchError{reason: fetchReason("fatal: unable to access 'https://h/r.git/': Could not resolve host: h"), err: errors.New("x")},
		"No branch, tag or commit named dev in the repository.":                                   fmt.Errorf("wrapped: %w", &refError{ref: "dev"}),
		"The checkout couldn't be prepared. If this keeps happening, contact your administrator.": errors.New("zfs create -p zroot/angelcloud/repos/x: exit status 1"),
	}
	for want, err := range cases {
		if got := checkoutMessage(err); got != want {
			t.Errorf("checkoutMessage(%v) = %q, want %q", err, got, want)
		}
	}
	// Out of room, as git reports it on FreeBSD and Linux, and as a system error.
	for _, err := range []error{
		errors.New("git --git-dir /angelcloud/repos/n/s/git checkout --force --detach 28fc02b: exit status 128: error: unable to create file a.png: Disc quota exceeded"),
		&fetchError{reason: fetchReason("error: unable to write file: Disk quota exceeded\nfatal: index-pack failed"), err: errors.New("x")},
		&fetchError{reason: fetchReason("fatal: write error: No space left on device"), err: errors.New("x")},
		fmt.Errorf("writing the source: %w", &os.PathError{Op: "write", Path: "/x", Err: syscall.EDQUOT}),
	} {
		if got := checkoutMessage(err); got != repoStorageFull {
			t.Errorf("checkoutMessage(%v) = %q", err, got)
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

func TestResetEditorCheckout(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "old.js"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "data", "uploads"), 0o755); err != nil {
		t.Fatal(err)
	}
	kept := filepath.Join(dir, "data", "uploads", "avatar.png")
	if err := os.WriteFile(kept, []byte("image"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := resetEditorCheckout(dir, "server.js", "console.log('hello')\n", []string{"data/uploads"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "old.js")); !os.IsNotExist(err) {
		t.Fatal("old source was not removed")
	}
	if got, err := os.ReadFile(filepath.Join(dir, "server.js")); err != nil || string(got) != "console.log('hello')\n" {
		t.Fatalf("source = %q, %v", got, err)
	}
	if got, err := os.ReadFile(kept); err != nil || string(got) != "image" {
		t.Fatalf("volume content = %q, %v", got, err)
	}
}

func TestBuildHelpers(t *testing.T) {
	var got string
	tl := &lineLog{emit: func(chunk string) { got += chunk }}
	fmt.Fprint(tl, "hello ")
	fmt.Fprint(tl, "world!\n")
	fmt.Fprint(tl, "tail")
	tl.flush()
	if got != "hello world!\ntail" {
		t.Errorf("log = %q", got)
	}
	env := envScript(accountEnv(map[string]string{"HOME": "/tmp", "NODE_ENV": "production"}, "postgres", "/home/svc"))
	if !strings.Contains(env, "HOME='/home/svc'") || !strings.Contains(env, "USER='postgres'") || !strings.Contains(env, "NODE_ENV='production'") || strings.Contains(env, "/tmp") {
		t.Errorf("build env = %s", env)
	}
	if msg := buildMessage(&buildTimeoutError{Limit: 5 * time.Minute}); msg != "The build took longer than 5 minutes." {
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
	plain := anchorRules(ep, host, jailIP, 3000, 0, 0, false)
	if plain != "pass in quick on aj11a inet to any keep state\n"+
		"pass out quick on aj11a inet proto tcp from 100.96.1.22 to 100.96.1.23 port 3000\n" {
		t.Errorf("uncapped rules =\n%s", plain)
	}
	capped := anchorRules(ep, host, jailIP, 3000, 23, 24, false)
	if !strings.Contains(capped, "keep state dnpipe (23, 24)\n") || !strings.Contains(capped, "port 3000 dnpipe (24, 23)\n") {
		t.Errorf("capped rules =\n%s", capped)
	}
	worker := anchorRules(ep, host, jailIP, 0, 23, 24, false)
	if strings.Contains(worker, "pass out") || !strings.Contains(worker, "dnpipe (23, 24)") {
		t.Errorf("worker rules =\n%s", worker)
	}

	// IPv6 egress shares the cell's pipes; the edge stays IPv4.
	dual := anchorRules(ep, host, jailIP, 3000, 23, 24, true)
	if dual != "pass in quick on aj11a inet to any keep state dnpipe (23, 24)\n"+
		"pass in quick on aj11a inet6 to any keep state dnpipe (23, 24)\n"+
		"pass out quick on aj11a inet proto tcp from 100.96.1.22 to 100.96.1.23 port 3000 dnpipe (24, 23)\n" {
		t.Errorf("IPv6 rules =\n%s", dual)
	}
	if open6 := anchorRules(ep, host, jailIP, 0, 0, 0, true); open6 != "pass in quick on aj11a inet to any keep state\n"+
		"pass in quick on aj11a inet6 to any keep state\n" {
		t.Errorf("uncapped IPv6 rules =\n%s", open6)
	}
}

func TestAddresses6(t *testing.T) {
	for _, c := range []struct {
		subnet     string
		index      int
		host, jail string
	}{
		{"100.96.1.0/24", 11, "fd00:b1e5:5ed:1::16", "fd00:b1e5:5ed:1::17"},
		{"100.97.44.0/24", 126, "fd00:b1e5:5ed:12c::fc", "fd00:b1e5:5ed:12c::fd"}, // runner 300
		{"100.127.255.0/24", 1, "fd00:b1e5:5ed:1fff::2", "fd00:b1e5:5ed:1fff::3"},
	} {
		host, jail, err := addresses6(c.subnet, c.index)
		if err != nil || host != c.host || jail != c.jail {
			t.Errorf("addresses6(%s, %d) = %s, %s, %v; want %s, %s", c.subnet, c.index, host, jail, err, c.host, c.jail)
		}
	}
	for _, bad := range []string{"", "10.0.1.0/24", "100.128.0.0/24", "100.96.1.0/25", "fd00::/64"} {
		if _, _, err := addresses6(bad, 1); err == nil {
			t.Errorf("addresses6(%q) succeeded", bad)
		}
	}
}

func TestJailNetLines(t *testing.T) {
	v4 := []string{
		"ifconfig lo0 inet 127.0.0.1/8 up",
		"ifconfig aj11b inet 100.96.1.23/31 up",
		"route -q add default 100.96.1.22",
	}
	got, err := jailNetLines("100.96.1.0/24", 11, false)
	if err != nil || !slices.Equal(got, v4) {
		t.Errorf("IPv4 only = %q, %v", got, err)
	}
	got, err = jailNetLines("100.96.1.0/24", 11, true)
	want := append(slices.Clone(v4),
		"ifconfig aj11b inet6 fd00:b1e5:5ed:1::17/127 -ifdisabled -accept_rtadv no_dad",
		"route -6 -q add default fd00:b1e5:5ed:1::16",
		"ip6addrctl add ::1/128 50 0",
		"ip6addrctl add ::/0 40 1",
		"ip6addrctl add ::ffff:0.0.0.0/96 35 4",
		"ip6addrctl add 2002::/16 30 2",
		"ip6addrctl add 2001::/32 5 5",
		"ip6addrctl add fc00::/7 3 13",
		"ip6addrctl add ::/96 1 3",
		"ip6addrctl add fec0::/10 1 11",
		"ip6addrctl add 3ffe::/16 1 12",
	)
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("with IPv6 = %q, %v", got, err)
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

func TestScratchLines(t *testing.T) {
	root := t.TempDir()
	if scratchMB(json.RawMessage(`{"memory_mb":256}`)) != 0 {
		t.Fatal("a cell without tmpfs_mb should get no scratch mount")
	}
	if scratchMB(json.RawMessage(`{"tmpfs_mb":64}`)) != 64 {
		t.Fatal("tmpfs_mb was not read")
	}
	if lines, err := scratchLines(root, ""); err != nil || lines != "" {
		t.Fatalf("no source = %q, %v", lines, err)
	}
	if err := os.Mkdir(filepath.Join(root, "tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	lines, err := scratchLines(root, "/var/run/angel-tmp/c1-g2")
	if err != nil {
		t.Fatal(err)
	}
	want := "/var/run/angel-tmp/c1-g2\t" + filepath.Join(root, "tmp") + "\tnullfs\trw,nosuid\t0\t0\n"
	if lines != want {
		t.Fatalf("lines = %q, want %q", lines, want)
	}
	if err := os.MkdirAll(filepath.Join(root, "var", "tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	lines, err = scratchLines(root, "/src")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(lines, filepath.Join(root, "tmp")+"\t") || !strings.Contains(lines, filepath.Join(root, "var/tmp")+"\t") {
		t.Fatalf("lines = %q", lines)
	}
	if err := os.Remove(filepath.Join(root, "tmp")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("var", filepath.Join(root, "tmp")); err != nil {
		t.Fatal(err)
	}
	if _, err := scratchLines(root, "/src"); err == nil {
		t.Fatal("a symlink at /tmp was accepted")
	}
}

func TestVolumeStorageType(t *testing.T) {
	for _, c := range []struct {
		s3, public bool
		want       string
	}{{false, false, "disk"}, {false, true, "disk"}, {true, false, "s3_private"}, {true, true, "s3_public"}} {
		if got := volumeStorageType(api.Volume{S3: c.s3, Public: c.public}); got != c.want {
			t.Errorf("s3=%v public=%v: %s, want %s", c.s3, c.public, got, c.want)
		}
	}
}

func TestAccountEnvPath(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{"default", nil, "/usr/local/bin:/usr/bin:/bin"},
		{"runtime override", map[string]string{"PATH": "/opt/python/bin:/usr/local/bin:/usr/bin:/bin"}, "/opt/python/bin:/usr/local/bin:/usr/bin:/bin"},
		{"explicit empty", map[string]string{"PATH": ""}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := accountEnv(tc.env, "svc", "/home/svc")["PATH"]; got != tc.want {
				t.Fatalf("PATH = %q, want %q", got, tc.want)
			}
		})
	}
}

// Runtime executables outside the default path must resolve in all jailed processes.
func TestRuntimePathCommandLookup(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "runtime-python"), []byte("#!/bin/sh\nprintf runtime-path-ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	runtimeEnv := map[string]string{"PATH": bin + ":/usr/local/bin:/usr/bin:/bin"}
	serviceScript := envScript(accountEnv(runtimeEnv, "svc", "/home/svc"))
	envPath := filepath.Join(t.TempDir(), "env")
	if err := os.WriteFile(envPath, []byte(serviceScript), 0o400); err != nil {
		t.Fatal(err)
	}
	for name, script := range map[string]string{
		"service": serviceScript,
		"build":   envScript(buildProcessEnv(nil, runtimeEnv, "svc", "/home/svc")),
		"console": shellEnvScript(envPath, "svc", "/home/svc"),
	} {
		t.Run(name, func(t *testing.T) {
			envFile, err := inputPipe(script)
			if err != nil {
				t.Fatal(err)
			}
			defer envFile.Close()
			cmd := exec.Command("/bin/sh", "-c", jailEnvPrelude+"exec runtime-python")
			cmd.Env = jailExecEnv
			cmd.ExtraFiles = []*os.File{envFile}
			if out, err := cmd.CombinedOutput(); err != nil || string(out) != "runtime-path-ok" {
				t.Fatalf("runtime command output = %q, error = %v", out, err)
			}
		})
	}
}
