package agent

import (
	"strings"
	"testing"

	"angelcloud/backend/api"
)

func TestBuildProcessEnv(t *testing.T) {
	got := buildProcessEnv("/mnt/cache", nil, map[string]string{"FOO": "from-service"}, "svc", "/home/svc")
	if got["ANGEL_BUILD_CACHE"] != "/var/cache/angel" || got["FOO"] != "from-service" || got["HOME"] != "/home/svc" {
		t.Fatalf("unset runner envs: %+v", got)
	}
	got = buildProcessEnv("/mnt/cache", map[string]string{}, map[string]string{"FOO": "from-service"}, "svc", "/home/svc")
	if got["ANGEL_BUILD_CACHE"] != "/var/cache/angel" || got["FOO"] != "from-service" {
		t.Fatalf("empty runner envs: %+v", got)
	}
	got = buildProcessEnv("/mnt/cache", map[string]string{"npm_config_cache": "/var/cache/angel/npm", "FOO": "from-runner"}, map[string]string{"FOO": "from-service", "ANGEL_BUILD_CACHE": "/custom"}, "svc", "/home/svc")
	if got["FOO"] != "from-service" || got["npm_config_cache"] != "/var/cache/angel/npm" || got["ANGEL_BUILD_CACHE"] != "/custom" || got["USER"] != "svc" {
		t.Fatalf("precedence: %+v", got)
	}
	got = buildProcessEnv("", nil, map[string]string{"FOO": "1"}, "svc", "/home/svc")
	if _, ok := got["ANGEL_BUILD_CACHE"]; ok {
		t.Fatalf("flag off set the cache: %+v", got)
	}
}

func TestBranchUsesParentCache(t *testing.T) {
	a := &Agent{cfg: &Config{ZFSPrefix: "zroot/angelcloud"}}
	rel := api.Release{NamespaceID: "ns", ServiceID: "branch", GitStore: "parent"}
	if got := a.cacheDataset(rel.NamespaceID, rel.GitStoreService()); got != "zroot/angelcloud/repos/ns/parent/cache" {
		t.Fatalf("cache = %s", got)
	}
}

func TestCachePlan(t *testing.T) {
	recreate, line := cachePlan("-", 0, true)
	if recreate || line != "warm" {
		t.Fatalf("missing property with generation 0: recreate=%v line=%s", recreate, line)
	}
	recreate, line = cachePlan("0", 0, true)
	if recreate || line != "warm" {
		t.Fatalf("generation 0 kept: recreate=%v line=%s", recreate, line)
	}
	recreate, line = cachePlan("1", 2, true)
	if !recreate || line != "cleared on request" {
		t.Fatalf("mismatch: recreate=%v line=%s", recreate, line)
	}
	recreate, line = cachePlan("-", 0, false)
	if !recreate || line != "empty" {
		t.Fatalf("missing dataset: recreate=%v line=%s", recreate, line)
	}
	if cacheGeneration("-") != 0 || cacheGeneration("") != 0 || cacheGeneration("3") != 3 {
		t.Fatal("generation parse")
	}
}

func TestBuildFstabCache(t *testing.T) {
	got := buildFstab("/checkout", "/cache", "/root", "/dir")
	if !strings.Contains(got, "/cache\t/root/var/cache/angel\tnullfs\trw") {
		t.Fatalf("fstab = %q", got)
	}
	if strings.Contains(buildFstab("/checkout", "", "/root", "/dir"), "var/cache/angel") {
		t.Fatal("flag off still mounted the cache")
	}
}

func TestPlanReleasesFamily(t *testing.T) {
	parent := api.Release{ID: "rp", ServiceID: "parent", ServiceName: "api", BuildScript: "make"}
	branch := api.Release{ID: "rb", ServiceID: "branch", GitStore: "parent", ServiceName: "staging", BuildScript: "make"}
	other := api.Release{ID: "ro", ServiceID: "other", ServiceName: "web", BuildScript: "make"}

	building := map[string]string{"rp": "parent"}
	steps := planReleases(true, building, nil, nil, []api.Release{parent, branch, other})
	if len(steps) != 2 || !steps[0].wait || steps[0].rel.ID != "rb" || steps[0].busyKey != "parent" || steps[1].rel.ID != "ro" || steps[1].wait {
		t.Fatalf("branch waits, other family starts: %+v", steps)
	}
	if steps[0].rel.ServiceID != "branch" {
		t.Fatal("a waiting branch is still its own service")
	}

	building = map[string]string{"rb": "branch"}
	steps = planReleases(true, building, nil, nil, []api.Release{parent, branch})
	if len(steps) != 1 || !steps[0].wait || steps[0].rel.ID != "rp" || steps[0].busyKey != "parent" {
		t.Fatalf("parent waits for the branch: %+v", steps)
	}

	steps = planReleases(false, map[string]string{"rp": "parent"}, nil, nil, []api.Release{branch, other})
	if len(steps) != 2 || steps[0].wait || steps[0].busyKey != "branch" || steps[1].wait || steps[1].busyKey != "other" {
		t.Fatalf("flag off keeps one build per service: %+v", steps)
	}

	steps = planReleases(true, map[string]string{"rb": "branch"}, map[string]string{"rb": "parent"}, nil, []api.Release{parent})
	if len(steps) != 1 || !steps[0].wait || steps[0].rel.ID != "rp" || steps[0].busyKey != "parent" {
		t.Fatalf("a branch build dropped from the snapshot still holds the cache: %+v", steps)
	}
}

func TestCacheWaitLine(t *testing.T) {
	parent := api.Release{ID: "rp", ServiceID: "parent", ServiceName: "api", GitStore: "", BuildScript: "make"}
	branch := api.Release{ID: "rb", ServiceID: "branch", GitStore: "parent", ServiceName: "staging", BuildScript: "make"}
	plain := branch
	plain.BuildScript = ""
	snap := &api.WatchResponse{Releases: []api.Release{parent, branch}}
	a := &Agent{cfg: &Config{BuildCache: true}, building: map[string]string{"rp": "parent"}, cacheWaited: map[string]bool{}}
	if a.noteCacheWait(snap, plain, "parent") != "" {
		t.Fatal("a release without a build script was logged")
	}
	line := a.noteCacheWait(snap, branch, "parent")
	if line != "Waiting for api to finish. It shares this service's build cache.\n" {
		t.Fatalf("line = %q", line)
	}
	if again := a.noteCacheWait(snap, branch, "parent"); again != "" {
		t.Fatalf("second line = %q", again)
	}
	off := &Agent{cfg: &Config{}, building: map[string]string{"rp": "parent"}, cacheWaited: map[string]bool{}}
	if off.noteCacheWait(snap, branch, "parent") != "" {
		t.Fatal("flag off wrote a waiting line")
	}
}

func TestCacheUsageWithoutParentRelease(t *testing.T) {
	snap := &api.WatchResponse{
		Repos: []api.Repo{{NamespaceID: "ns", ServiceID: "branch", GitStore: "parent"}},
		Releases: []api.Release{
			{ID: "rb", NamespaceID: "ns", ServiceID: "branch", GitStore: "parent"},
		},
	}
	stores := cacheStores(snap)
	if len(stores) != 1 || stores[0].serviceID != "parent" || stores[0].namespaceID != "ns" {
		t.Fatalf("stores = %+v", stores)
	}
	during := noteFamilyDataset(api.RepoDisk{}, "parent", 5000, true, 800, true)
	if during.Services["parent"] != 5000 || during.Caches["parent"] != 800 {
		t.Fatalf("during build = %+v", during)
	}
	after := noteFamilyDataset(api.RepoDisk{}, "parent", 4200, true, 800, true)
	if after.Services["parent"] != 4200 || after.Caches["parent"] != 800 {
		t.Fatalf("after build = %+v", after)
	}
	kept := noteFamilyDataset(api.RepoDisk{Services: map[string]int64{"parent": 9000}}, "parent", 5000, true, 800, true)
	if kept.Services["parent"] != 9000 || kept.Caches["parent"] != 800 {
		t.Fatalf("existing service used was replaced: %+v", kept)
	}
}
