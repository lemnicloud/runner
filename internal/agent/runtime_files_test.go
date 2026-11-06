package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"angelcloud/backend/api"
	"golang.org/x/sys/unix"
)

func runtimeFilesFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if e := os.MkdirAll(filepath.Join(dir, "etc"), 0755); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(dir, "etc/passwd"), []byte("root:*:0:0:Root:/root:/bin/sh\nsvc:*:1000:1000:Service:/home/svc:/usr/sbin/nologin\n"), 0644); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(dir, "etc/group"), []byte("wheel:*:0:root\nsvc:*:1000:\n"), 0644); e != nil {
		t.Fatal(e)
	}
	return dir
}
func TestRuntimeOwnerResolution(t *testing.T) {
	dir := runtimeFilesFixture(t)
	root, e := os.OpenRoot(dir)
	if e != nil {
		t.Fatal(e)
	}
	defer root.Close()
	for _, tc := range []struct {
		value string
		group bool
		want  int
	}{{"svc", false, 1000}, {"root", false, 0}, {"1000", false, 1000}, {"1000", true, 1000}, {"svc", true, 1000}, {"wheel", true, 0}, {"", true, -1}} {
		id, e := runtimeOwnerID(root, tc.value, tc.group)
		if e != nil || id != tc.want {
			t.Fatalf("%+v: %d %v", tc, id, e)
		}
	}
	if _, e := runtimeOwnerID(root, "daemon", false); e == nil {
		t.Fatal("resolved a host account missing from the template")
	}
}
func TestInstallRuntimeFiles(t *testing.T) {
	dir := runtimeFilesFixture(t)
	spec := api.RuntimeFile{Path: "/home/svc/file", Contents: "hello", Mode: "0600"}
	if e := installRuntimeFilesLogged(dir, []api.RuntimeFile{spec}, nil); e != nil {
		t.Fatal(e)
	}
	info, e := os.Stat(filepath.Join(dir, "home/svc/file"))
	if e != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("mode: %v %v", info, e)
	}
	spec.Mode = "0755"
	if e := installRuntimeFilesLogged(dir, []api.RuntimeFile{spec}, nil); e != nil {
		t.Fatal(e)
	}
	info, e = os.Stat(filepath.Join(dir, "home/svc/file"))
	if e != nil || info.Mode().Perm() != 0755 {
		t.Fatalf("updated mode: %v %v", info, e)
	}
	spec.Owner = json.RawMessage(`"missing-user"`)
	if e := installRuntimeFilesLogged(dir, []api.RuntimeFile{spec}, nil); e == nil {
		t.Fatal("accepted missing owner")
	}
}
func TestInstallRuntimeFilesOwnership(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("ownership changes require a root-runner test")
	}
	dir := runtimeFilesFixture(t)
	for i, owner := range []string{`1000`, `"1000:1000"`, `"svc"`, `"root"`, `"svc:svc"`} {
		name := []string{"uid", "pair", "svc", "root", "named-pair"}[i]
		if e := installRuntimeFilesLogged(dir, []api.RuntimeFile{{Path: "/" + name, Contents: "owned", Mode: "0600", Owner: json.RawMessage(owner)}}, nil); e != nil {
			t.Fatal(e)
		}
		var stat unix.Stat_t
		if e := unix.Stat(filepath.Join(dir, name), &stat); e != nil {
			t.Fatal(e)
		}
		want := uint32(1000)
		if owner == `"root"` {
			want = 0
		}
		if stat.Uid != want {
			t.Errorf("%s UID=%d", owner, stat.Uid)
		}
		if (owner == `"1000:1000"` || owner == `"svc:svc"`) && stat.Gid != 1000 {
			t.Fatal("explicit group ignored")
		}
	}
}
