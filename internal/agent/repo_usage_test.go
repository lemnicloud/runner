package agent

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"angelcloud/backend/api"
)

func TestRepoUsageBatchesFamilyCacheMeasurements(t *testing.T) {
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	t.Setenv("REPO_USAGE_CALLS", calls)
	script := `#!/bin/sh
printf '%s\n' "$*" >> "$REPO_USAGE_CALLS"
if [ "$1" = list ]; then
 case "$*" in *test/volumes) exit 1;; esac
 exit 0
fi
cat <<'DATA'
test/repos/ns\tused\t5000
test/repos/ns/parent\tused\t4200
test/repos/ns/parent/cache\tused\t800
test/repos/ns/branch\tused\t800
DATA
`
	script = strings.ReplaceAll(script, `\t`, "\t")
	if err := os.WriteFile(filepath.Join(dir, "zfs"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	a := &Agent{cfg: &Config{ZFSPrefix: "test"}, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	a.measureRepoUsage(&api.WatchResponse{Quotas: []api.NamespaceQuota{{NamespaceID: "ns"}}, Repos: []api.Repo{{NamespaceID: "ns", ServiceID: "branch", GitStore: "parent"}}})
	disk := a.loadRepoUsage()["ns"]
	if disk.Used != 5000 || disk.Services["parent"] != 4200 || disk.Caches["parent"] != 800 || disk.Services["branch"] != 800 {
		t.Fatalf("usage = %+v", disk)
	}
	data, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	commands := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(commands) != 3 || !strings.Contains(commands[1], "-d 3") {
		t.Fatalf("expected existence checks and one depth-3 batch, got %s", data)
	}
}
