//go:build zfshost

package agent

// Namespace encryption on real ZFS. Make a throwaway pool, never a live one:
//   truncate -s 1g /var/tmp/actest.img
//   zpool create -O compression=off -O mountpoint=/actest actest /var/tmp/actest.img
// Build with
//   GOOS=freebsd go test -c -tags zfshost -o agent.test ./internal/agent
// and run as root: ZFSHOST_POOL=actest ZFSHOST_IMAGE=/var/tmp/actest.img ./agent.test -test.run TestEncryptionOnHost -test.v

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"angelcloud/backend/api"
)

func zfsProp(t *testing.T, ds, prop string) string {
	t.Helper()
	out, err := run("zfs", "get", "-H", "-o", "value", prop, ds)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(out)
}

func wantProp(t *testing.T, ds, prop, want string) {
	t.Helper()
	if got := zfsProp(t, ds, prop); got != want {
		t.Errorf("%s %s = %q, want %q", ds, prop, got, want)
	}
}

func hostKey(fill byte) string {
	// A NUL and a newline: a raw key is bytes, not a line of text.
	key := bytes.Repeat([]byte{fill}, 32)
	key[3], key[9] = 0, '\n'
	return string(key)
}

func lock(t *testing.T, root string) {
	t.Helper()
	if _, err := run("zfs", "unmount", "-f", root); err != nil {
		t.Fatal(err)
	}
	if _, err := run("zfs", "unload-key", root); err != nil {
		t.Fatal(err)
	}
	wantProp(t, root, "keystatus", "unavailable")
}

func TestEncryptionOnHost(t *testing.T) {
	pool, image := os.Getenv("ZFSHOST_POOL"), os.Getenv("ZFSHOST_IMAGE")
	if pool == "" || image == "" {
		t.Skip("set ZFSHOST_POOL and ZFSHOST_IMAGE to a throwaway pool and its file, as root")
	}
	prefix := pool + "/angelcloud"
	keys := map[string]string{"ns1": hostKey(0xa1), "ns2": hostKey(0xb2), "ns3": hostKey(0xc3)}
	a := &Agent{cfg: &Config{ZFSPrefix: prefix}, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	snap := func(names ...string) *api.WatchResponse {
		s := &api.WatchResponse{}
		for _, n := range names {
			s.NamespaceKeys = append(s.NamespaceKeys, api.NamespaceKey{NamespaceID: n, ZFSKey: []byte(keys[n])})
		}
		return s
	}
	a.reconcileNamespaceKeys(snap("ns1", "ns2", "ns3"))

	root := prefix + "/volumes/ns1"
	vol := a.volumeDataset("ns1", "vol1")
	const secretMarker = "ANGELCLOUD-ENCRYPTED-MARKER-7f3a91"
	const plainMarker = "ANGELCLOUD-PLAINTEXT-MARKER-55c2e0"

	t.Run("new root and volume are encrypted", func(t *testing.T) {
		if err := a.ensureNamespaceRoot("volumes", "ns1"); err != nil {
			t.Fatal(err)
		}
		wantProp(t, prefix+"/volumes", "encryption", "off")
		wantProp(t, root, "encryption", "aes-256-gcm")
		wantProp(t, root, "keyformat", "raw")
		wantProp(t, root, "keylocation", "prompt")
		wantProp(t, root, "encryptionroot", root)
		wantProp(t, root, "keystatus", "available")
		if err := ensureVolume(vol, 64); err != nil {
			t.Fatal(err)
		}
		wantProp(t, vol, "encryption", "aes-256-gcm")
		wantProp(t, vol, "encryptionroot", root)
		wantProp(t, vol, "refquota", "64M")
		wantProp(t, vol, "exec", "off")
		wantProp(t, vol, "setuid", "off")
		dir, err := zfsMountpoint(vol)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "data.txt"), []byte(secretMarker), 0o644); err != nil {
			t.Fatal(err)
		}
		// The checked open finds the dataset, and remembers its path.
		vroot, err := a.openVolumeRoot(vol)
		if err != nil {
			t.Fatal(err)
		}
		vroot.Close()
		if got, ok := a.mountpoints.Load(vol); !ok || got != dir {
			t.Fatalf("remembered mountpoint %v %v, want %s", got, ok, dir)
		}
		// A resize works as before.
		if err := ensureVolume(vol, 128); err != nil {
			t.Fatal(err)
		}
		wantProp(t, vol, "refquota", "128M")
	})

	t.Run("a locked volume is refused, and its mountpoint unused", func(t *testing.T) {
		dir := "/" + vol
		lock(t, root)
		if _, err := zfsMountpoint(vol); !errors.Is(err, errNotMounted) {
			t.Fatalf("zfsMountpoint: %v", err)
		}
		// The remembered path now leads to the parent dataset's empty mountpoint directory,
		// or nowhere. Either way the checked open refuses it.
		if _, err := a.openVolumeRoot(vol); !errors.Is(err, errNotMounted) {
			t.Fatalf("openVolumeRoot of a locked volume: %v", err)
		}
		if err := os.MkdirAll(dir, 0o755); err == nil {
			a.mountpoints.Store(vol, dir)
			if _, err := a.openVolumeRoot(vol); !errors.Is(err, errNotMounted) {
				t.Fatalf("openVolumeRoot through the parent's directory: %v", err)
			}
		}
		repo := t.TempDir()
		_, err := a.volumeMounts(api.Cell{Volumes: []api.CellVolume{{ID: "vol1", NamespaceID: "ns1", Path: "data"}}}, repo, "/jail")
		var ce *cellError
		if !errors.As(err, &ce) {
			t.Fatalf("volumeMounts: %v", err)
		}
		if err := ensureVolume(a.volumeDataset("ns1", "vol2"), 64); err == nil {
			t.Fatal("created a volume under a locked root")
		}
		if _, err := os.Stat(filepath.Join(dir, "data.txt")); err == nil {
			t.Fatal("a locked volume's file is readable")
		}
	})

	t.Run("no key or a wrong key leaves it locked", func(t *testing.T) {
		a.reconcileNamespaceKeys(snap("ns2"))
		wantProp(t, root, "keystatus", "unavailable")
		saved := keys["ns1"]
		keys["ns1"] = hostKey(0xee)
		a.reconcileNamespaceKeys(snap("ns1"))
		keys["ns1"] = saved
		wantProp(t, root, "keystatus", "unavailable")
		if out, err := runInput(keys["ns2"], "zfs", "load-key", root); err == nil {
			t.Fatalf("another namespace's key opened it: %s", out)
		}
	})

	checkMarker := func(t *testing.T) {
		t.Helper()
		wantProp(t, root, "keystatus", "available")
		wantProp(t, vol, "mounted", "yes")
		dir, err := zfsMountpoint(vol)
		if err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(dir, "data.txt"))
		if err != nil || string(got) != secretMarker {
			t.Fatalf("data = %q, %v", got, err)
		}
	}

	t.Run("the right key unlocks and mounts it", func(t *testing.T) {
		a.reconcileNamespaceKeys(snap("ns1", "ns2", "ns3"))
		checkMarker(t)
	})

	t.Run("a repeat pass changes nothing", func(t *testing.T) {
		a.reconcileNamespaceKeys(snap("ns1", "ns2", "ns3"))
		checkMarker(t)
	})

	t.Run("a dataset that failed to mount is mounted next pass", func(t *testing.T) {
		if _, err := run("zfs", "unmount", "-f", vol); err != nil {
			t.Fatal(err)
		}
		a.reconcileNamespaceKeys(snap("ns1"))
		checkMarker(t)
	})

	var legacyVol string
	t.Run("an existing unencrypted namespace keeps working", func(t *testing.T) {
		if _, err := run("zfs", "create", "-p", prefix+"/volumes/old"); err != nil {
			t.Fatal(err)
		}
		a.reconcileNamespaceKeys(snap())
		if err := a.ensureNamespaceRoot("volumes", "old"); err != nil {
			t.Fatal(err)
		}
		legacyVol = a.volumeDataset("old", "v")
		if err := ensureVolume(legacyVol, 64); err != nil {
			t.Fatal(err)
		}
		wantProp(t, legacyVol, "encryption", "off")
		dir, err := zfsMountpoint(legacyVol)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "plain.txt"), []byte(plainMarker), 0o644); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("a new namespace with no key is refused", func(t *testing.T) {
		a.reconcileNamespaceKeys(snap("ns1"))
		if err := a.ensureNamespaceRoot("volumes", "ns2"); err == nil {
			t.Fatal("created a root with no key")
		}
		if zfsExists(prefix + "/volumes/ns2") {
			t.Fatal("the dataset exists")
		}
		a.reconcileNamespaceKeys(snap("ns1", "ns2", "ns3"))
	})

	t.Run("data on disk is unreadable without the key", func(t *testing.T) {
		if _, err := run("zpool", "sync", pool); err != nil {
			t.Fatal(err)
		}
		img, err := os.ReadFile(image)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(img, []byte(plainMarker)) {
			t.Fatal("control failed: the unencrypted marker isn't in the image, so this test proves nothing")
		}
		if bytes.Contains(img, []byte(secretMarker)) {
			t.Fatal("the encrypted marker is readable in the pool's image")
		}
		if bytes.Contains(img, []byte(keys["ns1"])) {
			t.Fatal("the raw key is in the pool's image")
		}
	})

	t.Run("a pool import, as after a reboot, stays locked until the key comes", func(t *testing.T) {
		if _, err := run("zpool", "export", pool); err != nil {
			t.Fatal(err)
		}
		if _, err := run("zpool", "import", "-d", filepath.Dir(image), pool); err != nil {
			t.Fatal(err)
		}
		wantProp(t, root, "keystatus", "unavailable")
		wantProp(t, vol, "mounted", "no")
		wantProp(t, legacyVol, "mounted", "yes")
		a.reconcileNamespaceKeys(snap("ns1", "ns2", "ns3"))
		checkMarker(t)
	})

	t.Run("repositories, clones and promotion stay inside the root", func(t *testing.T) {
		quota := int64(512 << 20)
		a.reconcileQuotas(&api.WatchResponse{Quotas: []api.NamespaceQuota{{NamespaceID: "ns2", Bytes: &quota}}})
		repos := prefix + "/repos/ns2"
		wantProp(t, repos, "encryptionroot", repos)
		wantProp(t, repos, "quota", "512M")
		if err := a.ensureGitDataset("ns2", "svc"); err != nil {
			t.Fatal(err)
		}
		wantProp(t, a.gitDataset("ns2", "svc"), "encryptionroot", repos)
		r1 := api.Release{ID: "r1", NamespaceID: "ns2", ServiceID: "svc"}
		if err := a.createReleaseDataset(r1); err != nil {
			t.Fatal(err)
		}
		dir, err := zfsMountpoint(a.releaseDataset("ns2", "svc", "r1"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "app.py"), []byte("one"), 0o644); err != nil {
			t.Fatal(err)
		}
		r2 := api.Release{ID: "r2", NamespaceID: "ns2", ServiceID: "svc", CloneFrom: "r1"}
		if err := a.createReleaseDataset(r2); err != nil {
			t.Fatal(err)
		}
		ds2 := a.releaseDataset("ns2", "svc", "r2")
		wantProp(t, ds2, "encryptionroot", repos)
		wantProp(t, ds2, "origin", a.releaseDataset("ns2", "svc", "r1")+"@r2")
		a.promoteRelease(r2)
		wantProp(t, ds2, "origin", "-")
		kept := ds2 + "@r2"
		if !zfsExists(kept) {
			t.Fatal("promoted snapshot missing")
		}
		if !a.destroyReleaseDataset(r1) {
			t.Fatal("couldn't destroy the old checkout")
		}
		if zfsExists(kept) {
			t.Fatal("clone snapshot still exists after the old checkout was destroyed")
		}
		dir, err = zfsMountpoint(ds2)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(filepath.Join(dir, "app.py")); err != nil || string(got) != "one" {
			t.Fatalf("clone's file = %q, %v", got, err)
		}
		// An application's cells mount the service dataset.
		ds, err := a.cellRepoDataset(api.Cell{Application: true, NamespaceID: "ns3", ServiceID: "appsvc"})
		if err != nil {
			t.Fatal(err)
		}
		wantProp(t, ds, "encryptionroot", prefix+"/repos/ns3")
	})

	t.Run("file operations and a jail's nullfs mount work", func(t *testing.T) {
		dir, err := zfsMountpoint(vol)
		if err != nil {
			t.Fatal(err)
		}
		fs, err := openVolumeFS(dir, os.Getuid())
		if err != nil {
			t.Fatal(err)
		}
		fs.root.Close()
		target := t.TempDir()
		if out, err := exec.Command("mount", "-t", "nullfs", "-o", "rw,noexec,nosuid", dir, target).CombinedOutput(); err != nil {
			t.Fatalf("mount: %v: %s", err, out)
		}
		defer exec.Command("umount", "-f", target).Run()
		out, err := exec.Command("jail", "-c", "path=/", "name=enctest", "command=/bin/cat", filepath.Join(target, "data.txt")).CombinedOutput()
		if err != nil || !strings.Contains(string(out), secretMarker) {
			t.Fatalf("read inside a jail: %v: %s", err, out)
		}
	})

	t.Run("leftover service datasets are reported and destroyed", func(t *testing.T) {
		const ns, kept, gone, used = "namespaceaaaaaa", "keptaaaaaaaaaaa", "goneaaaaaaaaaaa", "usedaaaaaaaaaaa"
		keys[ns] = hostKey(0xd4)
		s := snap("ns1", "ns2", "ns3", ns)
		a.reconcileNamespaceKeys(s)
		for _, service := range []string{kept, gone, used} {
			if err := a.ensureGitDataset(ns, service); err != nil {
				t.Fatal(err)
			}
		}
		if err := a.createReleaseDataset(api.Release{ID: "rel", NamespaceID: ns, ServiceID: gone}); err != nil {
			t.Fatal(err)
		}
		a.measureRepoUsage(s)
		got := a.loadRepoUsage()[ns].Datasets
		slices.Sort(got)
		if !slices.Equal(got, []string{gone, kept, used}) {
			t.Fatalf("reported %q", got)
		}
		a.state = &state{Cells: map[string]*localCell{"c": {Service: used}}}
		a.reconcileServiceDrops(&api.WatchResponse{ServiceDrops: []api.ServiceDrop{{NamespaceID: ns, ServiceID: gone}, {NamespaceID: ns, ServiceID: used}}})
		if zfsExists(a.serviceDataset(ns, gone)) {
			t.Fatal("the leftover is still there")
		}
		for _, service := range []string{kept, used} {
			if !zfsExists(a.gitDataset(ns, service)) {
				t.Fatalf("%s was destroyed", service)
			}
		}
		// A locked namespace's leftovers go too.
		repos := prefix + "/repos/" + ns
		if _, err := run("zfs", "unmount", "-f", repos); err != nil {
			t.Fatal(err)
		}
		if _, err := run("zfs", "unload-key", repos); err != nil {
			t.Fatal(err)
		}
		a.reconcileServiceDrops(&api.WatchResponse{ServiceDrops: []api.ServiceDrop{{NamespaceID: ns, ServiceID: kept}}})
		if zfsExists(a.serviceDataset(ns, kept)) {
			t.Fatal("a locked leftover is still there")
		}
		a.reconcileNamespaceKeys(s)
		a.measureRepoUsage(s)
		if got := a.loadRepoUsage()[ns].Datasets; !slices.Equal(got, []string{used}) {
			t.Fatalf("reported after drops %q", got)
		}
	})

	t.Run("a deleted namespace's empty roots are destroyed, and only empty ones", func(t *testing.T) {
		const gone, full, locked, live = "gonenamespaceaa", "fullnamespaceaa", "lockednamespace", "livenamespaceaa"
		for _, ns := range []string{gone, full, locked, live} {
			keys[ns] = hostKey(0xe5)
		}
		s := snap(gone, full, locked, live)
		a.reconcileNamespaceKeys(s)
		for _, ns := range []string{gone, full, locked, live} {
			for _, kind := range []string{"repos", "volumes"} {
				if err := a.ensureNamespaceRoot(kind, ns); err != nil {
					t.Fatal(err)
				}
			}
		}
		fullVol := a.volumeDataset(full, "volaaaaaaaaaaaa")
		if err := ensureVolume(fullVol, 64); err != nil {
			t.Fatal(err)
		}
		a.measureRepoUsage(s)
		if disk := a.loadRepoUsage()[gone]; !disk.VolumeRoot || len(disk.Datasets) != 0 {
			t.Fatalf("usage = %+v, in %d namespaces", disk, len(a.loadRepoUsage()))
		}
		// A file in a root that should hold none.
		strayRoot := prefix + "/repos/" + full
		dir, err := zfsMountpoint(strayRoot)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "stray"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		lock(t, prefix+"/repos/"+locked)
		// Keys are gone from the snapshot, as they are once a namespace is deleted.
		a.reconcileNamespaceDrops(&api.WatchResponse{
			NamespaceDrops: []string{gone, full, locked, live, "../../etc"},
			Quotas:         []api.NamespaceQuota{{NamespaceID: live}},
		})
		for ds, want := range map[string]bool{
			prefix + "/repos/" + gone:     false,
			prefix + "/volumes/" + gone:   false,
			strayRoot:                     true, // has a file
			prefix + "/volumes/" + full:   true, // has a volume
			fullVol:                       true,
			prefix + "/repos/" + locked:   false, // locked, and empty as far as zfs can tell
			prefix + "/volumes/" + locked: false,
			prefix + "/repos/" + live:     true, // still in the snapshot
			prefix + "/volumes/" + live:   true,
		} {
			if got := zfsExists(ds); got != want {
				t.Errorf("%s exists = %v, want %v", ds, got, want)
			}
		}
	})

	t.Run("deleting needs no key", func(t *testing.T) {
		lock(t, root)
		if _, err := run("zfs", "destroy", "-r", vol); err != nil {
			t.Fatal(err)
		}
		if zfsExists(vol) {
			t.Fatal("still there")
		}
		if _, err := run("zfs", "destroy", "-r", root); err != nil {
			t.Fatal(err)
		}
	})
}
