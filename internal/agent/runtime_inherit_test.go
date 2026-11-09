package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"angelcloud/backend/api"
)

func TestFreeBSDTarget(t *testing.T) {
	got, err := freebsdTarget("15.1", "aarch64")
	if err != nil {
		t.Fatal(err)
	}
	if got.ABI != "FreeBSD:15:aarch64" || got.OSVersion != 1501000 {
		t.Fatalf("target = %+v", got)
	}
	if _, err := freebsdOSVersion("15"); err == nil {
		t.Fatal("accepted a release without a minor")
	}
	if _, err := freebsdTarget("15.1", ""); err == nil {
		t.Fatal("accepted an empty architecture")
	}
}

func TestRuntimeDatasetAction(t *testing.T) {
	child := api.RuntimeVersion{HasParent: true, ParentSnapshot: "templates/base/v1@ready"}
	if got := runtimeDatasetAction(child, false); got != "wait" {
		t.Fatalf("missing parent: %s", got)
	}
	if got := runtimeDatasetAction(child, true); got != "clone" {
		t.Fatalf("parent present: %s", got)
	}
	waiting := api.RuntimeVersion{HasParent: true}
	if got := runtimeDatasetAction(waiting, true); got != "wait" {
		t.Fatalf("child without a snapshot: %s", got)
	}
	if got := runtimeDatasetAction(api.RuntimeVersion{}, false); got != "create" {
		t.Fatalf("base or legacy: %s", got)
	}
}

func TestRuntimePass(t *testing.T) {
	building := api.RuntimeVersion{Status: "building"}
	if got := runtimePass(building, true, false, false); got != "cleanup" {
		t.Fatalf("a failed build was started again: %s", got)
	}
	if got := runtimePass(building, false, false, false); got != "build" {
		t.Fatalf("a first attempt did not build: %s", got)
	}
	queued := api.RuntimeVersion{Status: "queued", HasParent: true}
	if got := runtimePass(queued, false, false, false); got != "wait" {
		t.Fatalf("a child waiting for its base: %s", got)
	}
	if got := runtimePass(api.RuntimeVersion{Status: "ready"}, false, true, false); got != "skip" {
		t.Fatalf("a ready snapshot was reported again: %s", got)
	}
}

func TestPlanServiceAccount(t *testing.T) {
	const passwd = "root:*:0:0::0:0:Root:/root:/bin/sh\nsvc:*:1000:1000::0:0:Service:/home/svc:/usr/sbin/nologin\n"
	const group = "wheel:*:0:root\nsvc:*:1000:\n"
	create, err := planServiceAccount("", "", "svc")
	if err != nil || !create.create {
		t.Fatalf("missing account = %+v %v", create, err)
	}
	same, err := planServiceAccount(passwd, group, "svc")
	if err != nil || same.create || same.oldName != "" || same.oldGroup != "" {
		t.Fatalf("already svc = %+v %v", same, err)
	}
	renamed, err := planServiceAccount(passwd, group, "postgres")
	if err != nil || renamed.create || renamed.oldName != "svc" || renamed.oldGroup != "svc" {
		t.Fatalf("rename = %+v %v", renamed, err)
	}
	taken := "root:*:0:0::0:0:Root:/root:/bin/sh\npostgres:*:770:770::0:0:Postgres:/usr/local/pgsql:/bin/sh\nsvc:*:1000:1000::0:0:Service:/home/svc:/usr/sbin/nologin\n"
	if _, err := planServiceAccount(taken, group, "postgres"); err == nil || !strings.Contains(err.Error(), "UID 770") {
		t.Fatalf("taken login: %v", err)
	}
	groupTaken := group + "postgres:*:770:\n"
	if _, err := planServiceAccount(passwd, groupTaken, "postgres"); err == nil || !strings.Contains(err.Error(), "GID 770") {
		t.Fatalf("taken group: %v", err)
	}
}

func TestServiceAccountReadsPasswd(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := "root:*:0:0:Root:/root:/bin/sh\npostgres:*:1000:1000:Service:/home/svc:/usr/sbin/nologin\n"
	if err := os.WriteFile(filepath.Join(root, "etc/passwd"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	name, home, err := serviceAccount(root)
	if err != nil {
		t.Fatal(err)
	}
	if name != "postgres" || home != "/home/svc" {
		t.Fatalf("account = %s %s", name, home)
	}
}
