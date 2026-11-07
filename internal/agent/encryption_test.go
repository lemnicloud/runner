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

// fakeZFS puts a zfs on PATH that records each call and its stdin. exists lists datasets
// that exist, and list is what `zfs list -r` prints.
func fakeZFS(t *testing.T, exists []string, list string) (calls func() []string) {
	t.Helper()
	dir := t.TempDir()
	logFile := filepath.Join(dir, "calls")
	existsFile := filepath.Join(dir, "exists")
	listFile := filepath.Join(dir, "list")
	if err := os.WriteFile(existsFile, []byte(strings.Join(exists, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(listFile, []byte(list), 0o600); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
stdin=""
case "$1 $*" in
  *load-key*|*encryption=*) stdin=$(cat) ;;
esac
if [ "$1" = list ] && [ "$2" = -H ]; then
  ds=""; for a in "$@"; do ds=$a; done
  grep -qx "$ds" "` + existsFile + `"
  exit $?
fi
if [ "$1" = list ]; then
  cat "` + listFile + `"
  exit 0
fi
echo "$* stdin=[$stdin]" >> "` + logFile + `"
if [ "$1" = create ]; then
  for a in "$@"; do ds=$a; done
  echo "$ds" >> "` + existsFile + `"
fi
`
	if err := os.WriteFile(filepath.Join(dir, "zfs"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	return func() []string {
		b, err := os.ReadFile(logFile)
		if err != nil {
			return nil
		}
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}
}

func encryptionAgent(keys map[string]string) *Agent {
	a := &Agent{cfg: &Config{ZFSPrefix: "tank/ac"}, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	a.namespaceKeys.Store(&keys)
	return a
}

func TestEnsureNamespaceRootCreatesEncrypted(t *testing.T) {
	calls := fakeZFS(t, nil, "")
	a := encryptionAgent(map[string]string{"ns1": "KEYBYTES"})
	if err := a.ensureNamespaceRoot("volumes", "ns1"); err != nil {
		t.Fatal(err)
	}
	got := calls()
	if len(got) != 2 || got[0] != "create -p tank/ac/volumes stdin=[]" {
		t.Fatalf("calls = %q", got)
	}
	want := "create -o encryption=aes-256-gcm -o keyformat=raw -o keylocation=prompt tank/ac/volumes/ns1 stdin=[KEYBYTES]"
	if got[1] != want {
		t.Fatalf("create = %q", got[1])
	}
	// Only stdin carries the key, never the arguments.
	if strings.Contains(strings.Split(got[1], " stdin=")[0], "KEYBYTES") {
		t.Fatal("the key is in the arguments")
	}
}

func TestEnsureNamespaceRootNeverFallsBackToPlain(t *testing.T) {
	calls := fakeZFS(t, []string{"tank/ac/volumes"}, "")
	a := encryptionAgent(nil)
	if err := a.ensureNamespaceRoot("volumes", "ns1"); err == nil {
		t.Fatal("created a root with no key")
	}
	if got := calls(); got != nil {
		t.Fatalf("ran %q", got)
	}
}

func TestEnsureNamespaceRootKeepsExisting(t *testing.T) {
	calls := fakeZFS(t, []string{"tank/ac/repos/ns1"}, "")
	a := encryptionAgent(nil)
	if err := a.ensureNamespaceRoot("repos", "ns1"); err != nil {
		t.Fatal(err)
	}
	if got := calls(); got != nil {
		t.Fatalf("touched an existing dataset: %q", got)
	}
}

func TestEnsureServiceDatasetCreatesRootFirst(t *testing.T) {
	calls := fakeZFS(t, []string{"tank/ac/repos"}, "")
	a := encryptionAgent(map[string]string{"ns1": "K"})
	if err := a.ensureServiceDataset("ns1", "svc"); err != nil {
		t.Fatal(err)
	}
	got := calls()
	if len(got) != 2 || !strings.Contains(got[0], "encryption=aes-256-gcm") || !strings.HasSuffix(got[0], "tank/ac/repos/ns1 stdin=[K]") || got[1] != "create -p tank/ac/repos/ns1/svc stdin=[]" {
		t.Fatalf("calls = %q", got)
	}
}

func TestUnlockNamespaces(t *testing.T) {
	row := func(f ...string) string { return strings.Join(f, "\t") + "\n" }
	list := row("tank/ac/volumes", "-", "-", "yes", "on") +
		// Locked, with a key: load it, then mount the root before its child.
		row("tank/ac/volumes/ns1", "tank/ac/volumes/ns1", "unavailable", "no", "on") +
		row("tank/ac/volumes/ns1/v1", "tank/ac/volumes/ns1", "unavailable", "no", "on") +
		// Locked, with no key: left alone.
		row("tank/ac/volumes/ns2", "tank/ac/volumes/ns2", "unavailable", "no", "on") +
		row("tank/ac/volumes/ns2/v2", "tank/ac/volumes/ns2", "unavailable", "no", "on") +
		// Unlocked, but one child failed to mount last time.
		row("tank/ac/volumes/ns3", "tank/ac/volumes/ns3", "available", "yes", "on") +
		row("tank/ac/volumes/ns3/v3", "tank/ac/volumes/ns3", "available", "no", "on") +
		// From before encryption: not ours to mount.
		row("tank/ac/volumes/old", "-", "-", "no", "on")
	calls := fakeZFS(t, []string{"tank/ac/volumes"}, list)
	a := encryptionAgent(nil)
	a.reconcileNamespaceKeys(&api.WatchResponse{NamespaceKeys: []api.NamespaceKey{{NamespaceID: "ns1", ZFSKey: []byte("K1")}, {NamespaceID: "ns3", ZFSKey: []byte("K3")}}})
	want := []string{
		"load-key tank/ac/volumes/ns1 stdin=[K1]",
		"mount tank/ac/volumes/ns1 stdin=[]",
		"mount tank/ac/volumes/ns1/v1 stdin=[]",
		"mount tank/ac/volumes/ns3/v3 stdin=[]",
	}
	if got := calls(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestReconcileServiceDrops(t *testing.T) {
	const ns, gone, busy, cell = "namespaceaaaaaa", "goneaaaaaaaaaaa", "busyaaaaaaaaaaa", "cellaaaaaaaaaaa"
	var exists []string
	for _, s := range []string{gone, busy, cell} {
		exists = append(exists, "tank/ac/repos/"+ns+"/"+s)
	}
	calls := fakeZFS(t, exists, "")
	a := encryptionAgent(nil)
	a.state = &state{Cells: map[string]*localCell{"c": {Service: cell}}}
	a.reconcileServiceDrops(&api.WatchResponse{
		Repos: []api.Repo{{NamespaceID: ns, ServiceID: busy}},
		ServiceDrops: []api.ServiceDrop{
			{NamespaceID: ns, ServiceID: gone},
			{NamespaceID: ns, ServiceID: busy},                // in the snapshot
			{NamespaceID: ns, ServiceID: cell},                // has a cell here
			{NamespaceID: ns, ServiceID: "../../etc"},         // not an id
			{NamespaceID: "..", ServiceID: "goneaaaaaaaaaaa"}, // not an id
			{NamespaceID: ns, ServiceID: "missingaaaaaaaa"},   // already gone
		},
	})
	got := calls()
	if len(got) != 1 || got[0] != "destroy -r tank/ac/repos/"+ns+"/"+gone+" stdin=[]" {
		t.Fatalf("calls = %q", got)
	}
}

func TestReconcileNamespaceDropsRefusesUse(t *testing.T) {
	const ns = "namespaceaaaaaa"
	calls := fakeZFS(t, []string{"tank/ac/repos/" + ns}, "")
	a := encryptionAgent(nil)
	a.reconcileNamespaceDrops(&api.WatchResponse{NamespaceDrops: []string{ns, "../../etc"}, Cells: []api.Cell{{NamespaceID: ns}}})
	if got := calls(); got != nil {
		t.Fatalf("calls = %q", got)
	}
}
