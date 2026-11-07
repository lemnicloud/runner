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
		wantProp(t, ds2, "origin", a.releaseDataset("ns2", "svc", "r1")+"@next")
		a.promoteRelease(r2)
		wantProp(t, ds2, "origin", "-")
		if !a.destroyReleaseDataset(r1) {
			t.Fatal("couldn't destroy the old checkout")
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
