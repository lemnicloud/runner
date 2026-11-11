//go:build zfshost

package agent

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"angelcloud/backend/api"
	"golang.org/x/sys/unix"
)

// Uses only a generated subtree of the explicitly supplied throwaway test pool.
func TestVolumeSnapshotsOnHost(t *testing.T) {
	pool := os.Getenv("ZFSHOST_POOL")
	if pool == "" || os.Getenv("ZFSHOST_IMAGE") == "" {
		t.Skip("set ZFSHOST_POOL and ZFSHOST_IMAGE to a throwaway pool and its file, as root")
	}
	prefix := pool + "/snapshot-tests-" + strings.TrimPrefix(randomFileName(), "._angelcloud-")
	if _, err := run("zfs", "create", "-o", "compression=off", prefix); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := run("zfs", "destroy", "-r", prefix); err != nil {
			t.Error(err)
		}
	})
	a := &Agent{cfg: &Config{ZFSPrefix: prefix}, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	keys := map[string]string{"ns": hostKey(0xab)}
	a.namespaceKeys.Store(&keys)
	ctx := context.Background()
	source := api.Volume{ID: "source", NamespaceID: "ns", SizeMB: 32}
	if failures := a.reconcileVolumeQuotas(ctx, []api.Volume{source}); len(failures) > 0 {
		t.Fatal(failures)
	}
	ds := a.volumeDataset("ns", "source")
	if err := ensureVolume(ds, 32); err != nil {
		t.Fatal(err)
	}
	mount, err := zfsMountpoint(ds)
	if err != nil {
		t.Fatal(err)
	}
	original := bytes.Repeat([]byte("a"), 8<<20)
	name := filepath.Join(mount, "data")
	if err = os.WriteFile(name, original, 0640); err != nil {
		t.Fatal(err)
	}
	if err = os.Chown(name, svcUID, svcUID); err != nil {
		t.Fatal(err)
	}
	source.Snapshots = []api.VolumeSnapshot{{ID: "abcdefghijklmno", DesiredState: "present", Status: "pending"}}
	state := a.reconcileVolumeSnapshots(ctx, source, ds)
	if len(state) != 1 || state[0].Status != "ready" {
		t.Fatalf("create: %+v", state)
	}
	source.Snapshots[0].Status = "ready"
	if err = os.WriteFile(name, bytes.Repeat([]byte("b"), len(original)), 0640); err != nil {
		t.Fatal(err)
	}
	if _, err = run("zpool", "sync", pool); err != nil {
		t.Fatal(err)
	}
	used, err := run("zfs", "get", "-Hp", "-o", "value", "usedbysnapshots", ds)
	if err != nil {
		t.Fatal(err)
	}
	retained, err := strconv.ParseInt(strings.TrimSpace(used), 10, 64)
	if err != nil || retained <= 0 {
		t.Fatalf("snapshot retained bytes: %s %v", used, err)
	}
	// Parent quota must stop live writes before the dataset's own live-data ceiling.
	fill, err := os.Create(filepath.Join(mount, "fill"))
	if err != nil {
		t.Fatal(err)
	}
	chunk := bytes.Repeat([]byte("x"), 1<<20)
	var written int64
	var writeErr error
	for written < 64<<20 {
		n, e := fill.Write(chunk)
		written += int64(n)
		if e != nil {
			writeErr = e
			break
		}
	}
	if writeErr == nil {
		writeErr = fill.Sync()
	}
	_ = fill.Close()
	if !errors.Is(writeErr, unix.EDQUOT) && !errors.Is(writeErr, unix.ENOSPC) {
		t.Fatalf("expected quota failure, wrote %d: %v", written, writeErr)
	}
	if written >= 24<<20 {
		t.Fatalf("parent quota did not include snapshots: fill wrote %d bytes", written)
	}
	if err = os.Remove(filepath.Join(mount, "fill")); err != nil {
		t.Fatal(err)
	}
	if _, err = run("zpool", "sync", pool); err != nil {
		t.Fatal(err)
	}
	restored := api.Volume{ID: "restored", NamespaceID: "ns", SizeMB: 32, CopyFrom: source.ID, RestoreSnapshot: source.Snapshots[0].ID}
	if failures := a.reconcileVolumeQuotas(ctx, []api.Volume{source, restored}); len(failures) > 0 {
		t.Fatal(failures)
	}
	target := a.volumeDataset("ns", restored.ID)
	if err = ensureVolume(target, 32); err != nil {
		t.Fatal(err)
	}
	if err = a.copyVolumeData(ctx, restored, target); err != nil {
		t.Fatal(err)
	}
	targetMount, err := zfsMountpoint(target)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(targetMount, "data"))
	if err != nil || !bytes.Equal(data, original) {
		t.Fatalf("restored contents: %v", err)
	}
	source.Snapshots[0].DesiredState = "deleted"
	state = a.reconcileVolumeSnapshots(ctx, source, ds)
	if len(state) != 1 || state[0].Status != "destroyed" {
		t.Fatalf("delete: %+v", state)
	}
	data, err = os.ReadFile(filepath.Join(targetMount, "data"))
	if err != nil || !bytes.Equal(data, original) {
		t.Fatalf("independent restored contents: %v", err)
	}
	if got := zfsProp(t, target, "origin"); got != "-" {
		t.Fatalf("restore is a dependent clone: %s", got)
	}
}
