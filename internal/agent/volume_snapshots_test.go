package agent

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"angelcloud/backend/api"
)

// Emulate the on-disk snapshot state across commands and repeated reconciliations.
func snapshotZFS(t *testing.T, initial string) (string, func() string) {
	t.Helper()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	log := filepath.Join(dir, "calls")
	if err := os.WriteFile(state, []byte(initial), 0600); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
 echo "$*" >> '` + log + `'
 case "$1" in
 list) cat '` + state + `';;
 snapshot) printf '%s\t0\t4096\n' "$2" > '` + state + `';;
 destroy) : > '` + state + `';;
 get) printf 'tank/ac/volumes/ns/v\tused\t8192\ntank/ac/volumes/ns/v\tusedbydataset\t4096\ntank/ac/volumes/ns/v\tusedbysnapshots\t4096\ntank/ac/volumes/ns/v\trefquota\t1048576\n';;
 esac
 `
	if err := os.WriteFile(filepath.Join(dir, "zfs"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	return state, func() string { b, _ := os.ReadFile(log); return string(b) }
}
func TestVolumeSnapshotReconciliation(t *testing.T) {
	const id = "abcdefghijklmno"
	const ds = "tank/ac/volumes/ns/v"
	state, calls := snapshotZFS(t, "")
	a := encryptionAgent(nil)
	volume := api.Volume{ID: "v", NamespaceID: "ns", Snapshots: []api.VolumeSnapshot{{ID: id, DesiredState: "present", Status: "pending"}}}
	result := a.reconcileVolumeSnapshots(context.Background(), volume, ds)
	if len(result) != 1 || result[0].Status != "ready" || result[0].ReferencedBytes != 4096 {
		t.Fatalf("create: %+v", result)
	}
	result = a.reconcileVolumeSnapshots(context.Background(), volume, ds)
	if result[0].Status != "ready" || strings.Count(calls(), "snapshot "+ds+"@") == 2 {
		t.Fatalf("recreated existing snapshot: %s", calls())
	}
	// Restores keep deletion pending, without blocking live volume operations.
	volume.Snapshots[0].DesiredState = "deleted"
	lock := a.volumeFileLock("snapshot:" + id)
	if err := lock.lock(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	result = a.reconcileVolumeSnapshots(context.Background(), volume, ds)
	lock.unlock(false)
	if len(result) != 0 || strings.Contains(calls(), "destroy ") {
		t.Fatal("deleted a snapshot being restored")
	}
	result = a.reconcileVolumeSnapshots(context.Background(), volume, ds)
	if len(result) != 1 || result[0].Status != "destroyed" {
		t.Fatalf("delete: %+v", result)
	}
	result = a.reconcileVolumeSnapshots(context.Background(), volume, ds)
	if result[0].Status != "destroyed" || strings.Count(calls(), "destroy ") != 1 {
		t.Fatalf("delete not idempotent: %s", calls())
	}
	// A captured snapshot disappearing must not create a new recovery point under its old name.
	_ = os.WriteFile(state, nil, 0600)
	volume.Snapshots[0].DesiredState = "present"
	volume.Snapshots[0].Status = "ready"
	volume.Snapshots[0].Backup = &api.VolumeBackup{ID: id, ScheduleID: id}
	result = a.reconcileVolumeSnapshots(context.Background(), volume, ds)
	if result[0].Status != "failed" || strings.Count(calls(), "snapshot "+ds+"@") == 2 {
		t.Fatalf("recreated missing capture: %+v %s", result, calls())
	}
	if result[0].Backup == nil || result[0].Backup.Status != "failed" {
		t.Fatal("missing captured snapshot did not fail its backup")
	}
	a.backupWork.Store(id, &volumeBackupWork{})
	volume.Snapshots[0].DesiredState = "deleted"
	a.reconcileVolumeSnapshots(context.Background(), volume, ds)
	if _, exists := a.backupWork.Load(id); exists {
		t.Fatal("deleted snapshot retained backup worker state")
	}
}
func TestVolumeSnapshotReadFailureNeverDestroys(t *testing.T) {
	_, calls := snapshotZFS(t, "malformed measurement")
	a := encryptionAgent(nil)
	result := a.reconcileVolumeSnapshots(context.Background(), api.Volume{Snapshots: []api.VolumeSnapshot{{ID: "abcdefghijklmno", DesiredState: "deleted"}}}, "tank/ac/volumes/ns/v")
	if result[0].Status != "failed" || strings.Contains(calls(), "destroy") {
		t.Fatalf("unsafe deletion after measurement error: %+v %s", result, calls())
	}
	result = a.reconcileVolumeSnapshots(context.Background(), api.Volume{Snapshots: []api.VolumeSnapshot{{ID: "abcdefghijklmno", DesiredState: "present", Status: "ready", Backup: &api.VolumeBackup{ID: "abcdefghijklmno"}}}}, "tank/ac/volumes/ns/v")
	if result[0].Backup != nil {
		t.Fatal("transient measurement error permanently failed a backup")
	}
}
func TestNamespaceVolumeBudgets(t *testing.T) {
	volumes := []api.Volume{{NamespaceID: "one", SizeMB: 10}, {NamespaceID: "one", SizeMB: 20, DesiredState: "deleted"}, {NamespaceID: "two", SizeMB: 5}}
	budgets := volumeBudgets(volumes)
	if budgets["one"] != 30<<20 || budgets["two"] != 5<<20 {
		t.Fatalf("budgets: %v", budgets)
	}
	calls := fakeZFS(t, []string{"tank/ac/volumes/one", "tank/ac/volumes/two"}, "")
	a := encryptionAgent(nil)
	if failures := a.reconcileVolumeQuotas(context.Background(), volumes); len(failures) != 0 {
		t.Fatal(failures)
	}
	got := strings.Join(calls(), "\n")
	if !strings.Contains(got, "set quota=31457280 tank/ac/volumes/one") || !strings.Contains(got, "set quota=5242880 tank/ac/volumes/two") {
		t.Fatal(got)
	}
}
func TestVolumeSnapshotMetrics(t *testing.T) {
	snapshotZFS(t, "")
	a := &Agent{cfg: &Config{ZFSPrefix: "tank/ac"}, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	labels := labelSet("namespace_id", "ns", "volume_id", "v", "service_id", "", "storage_type", "disk")
	a.metricsTargets.Store(&metricsTargets{volumes: []metricsVolume{{dataset: "tank/ac/volumes/ns/v", labels: labels}}})
	w := httptest.NewRecorder()
	a.handleMetrics(w, httptest.NewRequest("GET", "/metrics", nil))
	body := w.Body.String()
	for _, sample := range []string{"angelcloud_volume_used_bytes{" + labels + "} 8192", "angelcloud_volume_live_used_bytes{" + labels + "} 4096", "angelcloud_volume_snapshot_used_bytes{" + labels + "} 4096"} {
		if !strings.Contains(body, sample) {
			t.Fatalf("missing %s in %s", sample, body)
		}
	}
}
func TestSnapshotDirectoryIsPrivate(t *testing.T) {
	fs, dir := fileFixture(t)
	mustFile(t, os.MkdirAll(filepath.Join(dir, ".zfs", "snapshot", "old"), 0755))
	mustFile(t, os.WriteFile(filepath.Join(dir, ".zfs", "snapshot", "old", "secret"), []byte("private"), 0600))
	listed, err := fs.list(context.Background(), api.FileRequest{Op: "list"})
	mustFile(t, err)
	if len(listed.Entries) != 0 {
		t.Fatalf("snapshot directory listed in browser: %+v", listed)
	}
	keys, err := fs.listKeys(context.Background(), api.FileRequest{Recursive: true, MaxKeys: 100})
	mustFile(t, err)
	if len(keys.Entries) != 0 {
		t.Fatalf("snapshot contents listed in S3: %+v", keys)
	}
	for _, path := range []string{".zfs", ".zfs/snapshot/old/secret", "folder/.zfs/snapshot"} {
		if _, err := cleanFilePath(path); err == nil {
			t.Fatalf("accepted %q", path)
		}
	}
}

func TestVolumeQuotaFailureWithholdsNewSnapshots(t *testing.T) {
	for _, desired := range []string{"present", "deleted"} {
		t.Run(desired, func(t *testing.T) {
			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			script := `#!/bin/sh
 echo "$*" >> '` + calls + `'
 case "$1" in
 set) exit 1;;
 list) if [ "$2" = -Hp ]; then printf 'tank/ac/volumes/ns/v@angelcloud-abcdefghijklmno\t4096\t4096\n'; fi;;
 get) printf 'tank/ac/volumes/ns/v\tused\t8192\ntank/ac/volumes/ns/v\tusedbydataset\t4096\ntank/ac/volumes/ns/v\tusedbysnapshots\t4096\n';;
 esac
 `
			if err := os.WriteFile(filepath.Join(dir, "zfs"), []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
			a := encryptionAgent(nil)
			a.reportedVolumes = map[string]api.VolumeStatus{}
			a.reconcileVolumes(context.Background(), &api.WatchResponse{Volumes: []api.Volume{{ID: "v", NamespaceID: "ns", SizeMB: 1, Snapshots: []api.VolumeSnapshot{{ID: "abcdefghijklmno", DesiredState: desired}}}}})
			b, _ := os.ReadFile(calls)
			got := string(b)
			if strings.Contains(got, "snapshot tank/") {
				t.Fatalf("created snapshot without enforced budget: %s", got)
			}
			rep := a.pending["volume:v"].GetVolume()
			if rep.GetError() == "" || rep.GetUsedBytes() != 8192 {
				t.Fatalf("lost quota error or known usage: %+v", rep)
			}
			if desired == "deleted" && (!strings.Contains(got, "destroy tank/") || len(rep.GetSnapshots()) != 1 || rep.GetSnapshots()[0].GetStatus() != "destroyed") {
				t.Fatalf("could not reclaim space: %+v %s", rep, got)
			}
		})
	}
}

func TestVolumeBackupRejectsWrongArchiveFilename(t *testing.T) {
	for _, name := range []string{"", "export.tar.gz", "export.zip"} {
		a := &Agent{}
		status := a.volumeBackupStatus(context.Background(), api.Volume{}, api.VolumeSnapshot{ID: "abcdefghijklmno", Backup: &api.VolumeBackup{ID: "abcdefghijklmno", ScheduleID: "abcdefghijklmno", Filename: name}}, "")
		if status == nil || status.Status != "failed" {
			t.Fatalf("accepted unsupported export filename %q", name)
		}
	}
}

func TestVolumeBackupStatusReportsArchivedBytes(t *testing.T) {
	a := &Agent{}
	work := &volumeBackupWork{result: api.VolumeBackupStatus{Status: "failed"}}
	work.archived.Store(4096)
	a.backupWork.Store("abcdefghijklmno", work)
	status := a.volumeBackupStatus(context.Background(), api.Volume{}, api.VolumeSnapshot{ID: "abcdefghijklmno", Backup: &api.VolumeBackup{ID: "abcdefghijklmno", ScheduleID: "abcdefghijklmno", Filename: "v.tar.zst"}}, "")
	if status == nil || status.Status != "failed" || status.Archived != 4096 {
		t.Fatalf("status = %+v, want the failed attempt's archived bytes", status)
	}
}
