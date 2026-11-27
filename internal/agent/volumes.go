package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"

	"angelcloud/backend/api"
)

// Volumes: a namespace's persistent storage on this runner, one ZFS dataset each under
// volumes/<namespace>/<volume>, thinly provisioned (refquota is the size), owned by the
// cells' svc user. Cells mount them read-write at /srv/<path>.

const svcUID = 1000 // the svc user every runtime template has

func (a *Agent) volumeDataset(namespaceID, volumeID string) string {
	return a.cfg.ZFSPrefix + "/volumes/" + namespaceID + "/" + volumeID
}

// reconcileVolumes creates, resizes and destroys this runner's volume datasets. Only a volume
// the backend marks deleted is ever destroyed: one missing from the snapshot is left alone.
func (a *Agent) reconcileVolumes(ctx context.Context, snap *api.WatchResponse) {
	quotaErrors := a.reconcileVolumeQuotas(ctx, snap.Volumes)
	for _, v := range snap.Volumes {
		lock := a.volumeFileLock(v.ID)
		if !lock.tryLock() {
			continue
		}
		if quotaErrors[v.NamespaceID] != nil && v.DesiredState != "deleted" {
			status := api.VolumeStatus{Status: "failed", Error: "The namespace storage budget could not be applied. The runner will retry."}
			// Deletion remains available to reclaim space even if setting the quota failed.
			cleanup := v
			cleanup.Snapshots = nil
			for _, snapshot := range v.Snapshots {
				if snapshot.DesiredState == "deleted" {
					cleanup.Snapshots = append(cleanup.Snapshots, snapshot)
				}
			}
			ds := a.volumeDataset(v.NamespaceID, v.ID)
			if zfsExists(ds) {
				status.Snapshots = a.reconcileVolumeSnapshots(ctx, cleanup, ds)
				if space, err := zfsSpace(ds, 0, "used,usedbydataset,usedbysnapshots,logicalreferenced"); err == nil {
					status.UsedBytes = space[ds]["used"]
					status.LiveUsedBytes = space[ds]["usedbydataset"]
					status.SnapshotUsedBytes = space[ds]["usedbysnapshots"]
					status.LogicalBytes = space[ds]["logicalreferenced"]
				} else {
					lock.unlock(true)
					continue
				}
			}
			a.reportVolume(ctx, v.ID, status)
		} else {
			a.reconcileVolume(ctx, v)
		}
		lock.unlock(true)
	}
}

func (a *Agent) reconcileVolume(ctx context.Context, v api.Volume) {
	ds := a.volumeDataset(v.NamespaceID, v.ID)
	if v.DesiredState == "deleted" {
		if len(v.Snapshots) > 0 {
			return
		} // Never destroy snapshots implicitly.
		if zfsExists(ds) {
			if _, err := run("zfs", "destroy", "-r", ds); err != nil {
				a.log.Error("destroying volume", "volume", v.ID, "error", err)
				return // busy (a stopping cell still has it mounted): next pass
			}
			a.log.Info("volume destroyed", "volume", v.ID)
		}
		a.report(ctx, "/internal/volumes/"+v.ID+"/status", api.VolumeStatus{Destroyed: true})
		return
	}
	// A volume made as a copy is ready only once its files are in.
	if v.CopyFrom != "" && !a.reconcileVolumeCopy(ctx, v, ds) {
		return
	}
	status := api.VolumeStatus{Status: "ready"}
	err := a.ensureNamespaceRoot("volumes", v.NamespaceID)
	if err == nil {
		err = ensureVolume(ds, v.SizeMB)
	}
	var shrink *volumeShrinkError
	switch {
	case errors.As(err, &shrink):
		// The volume still works at its old size. Only the resize didn't happen.
		a.log.Error("shrinking volume", "volume", v.ID, "error", err)
		status.Error = "This volume stores more than its new size, so it kept its previous size."
	case err != nil:
		a.log.Error("preparing volume", "volume", v.ID, "error", err)
		status = api.VolumeStatus{Status: "failed", Error: "The volume couldn't be prepared. If this keeps happening, contact your administrator."}
	}
	if status.Status == "ready" {
		status.Snapshots = a.reconcileVolumeSnapshots(ctx, v, ds)
		if space, err := zfsSpace(ds, 0, "used,usedbydataset,usedbysnapshots,logicalreferenced"); err == nil {
			status.UsedBytes = space[ds]["used"]
			status.LiveUsedBytes = space[ds]["usedbydataset"]
			status.SnapshotUsedBytes = space[ds]["usedbysnapshots"]
			status.LogicalBytes = space[ds]["logicalreferenced"]
		} else {
			return
		} // Do not replace known usage with zero on a failed measurement.
	}
	if status.Status == "ready" {
		if root, err := a.openVolumeRoot(ds); err == nil {
			fs := &volumeFS{root: root, uid: svcUID}
			fs.sweepMultipart(ctx)
			root.Close()
		}
	}
	if prev, ok := a.reportedVolumes[v.ID]; !ok || !reflect.DeepEqual(prev, status) {
		a.reportedVolumes[v.ID] = status
		a.report(ctx, "/internal/volumes/"+v.ID+"/status", status)
	}
}

// noteUnknownVolumes logs volume datasets the backend doesn't list. They hold the only copy of
// someone's data, so they're never destroyed automatically: an operator decides.
func (a *Agent) noteUnknownVolumes(snap *api.WatchResponse) {
	root := a.cfg.ZFSPrefix + "/volumes"
	if !zfsExists(root) {
		return
	}
	known := map[string]bool{}
	for _, v := range snap.Volumes {
		known[a.volumeDataset(v.NamespaceID, v.ID)] = true
	}
	space, err := zfsSpace(root, 2, "used")
	if err != nil {
		return
	}
	for ds := range space {
		if strings.Count(strings.TrimPrefix(ds, root+"/"), "/") != 1 || !strings.HasPrefix(ds, root+"/") || known[ds] || a.unknownVolumes[ds] {
			continue
		}
		if a.unknownVolumes == nil {
			a.unknownVolumes = map[string]bool{}
		}
		a.unknownVolumes[ds] = true
		a.log.Warn("a volume dataset isn't known to the backend, and was left alone", "dataset", ds)
	}
}

// ensureVolume creates a volume's dataset, or brings its size up to date. props are ZFS
// properties, as name=value, set as the dataset is created.
func ensureVolume(ds string, sizeMB int, props ...string) error {
	quota := strconv.FormatInt(int64(sizeMB)<<20, 10)
	if !zfsExists(ds) {
		// exec=off: files written at run time (uploads, caches) are data, never programs.
		args := []string{"create", "-p", "-o", "refquota=" + quota, "-o", "exec=off", "-o", "setuid=off"}
		for _, p := range props {
			args = append(args, "-o", p)
		}
		if _, err := run("zfs", append(args, ds)...); err != nil {
			return err
		}
		dir, err := zfsMountpoint(ds)
		if err != nil {
			return err
		}
		if err := os.Chown(dir, svcUID, svcUID); err != nil {
			return err
		}
		return os.Chmod(dir, 0o750)
	}
	current, err := run("zfs", "get", "-Hp", "-o", "value", "refquota", ds)
	if err != nil {
		return err
	}
	current = strings.TrimSpace(current)
	if current == quota {
		return nil
	}
	if _, err = run("zfs", "set", "refquota="+quota, ds); err != nil {
		if now, parseErr := strconv.ParseInt(current, 10, 64); parseErr == nil && int64(sizeMB)<<20 < now {
			return &volumeShrinkError{err}
		}
	}
	return err
}

// volumeShrinkError is a smaller size ZFS refused, because the data doesn't fit.
type volumeShrinkError struct{ err error }

func (e *volumeShrinkError) Error() string { return e.err.Error() }
func (e *volumeShrinkError) Unwrap() error { return e.err }

// cellError is a cell failure whose message the service's owner can act on.
type cellError struct{ msg string }

func (e *cellError) Error() string { return e.msg }

// prepareMountPoint makes sure /srv/<path> in the checkout is a real directory, creating it
// if needed. fstab mounts are resolved on the host, so a symlink anywhere on the path (a
// repository with uploads -> /etc) would mount the volume over a host directory.
func prepareMountPoint(repoDir, rel string) error {
	dir := repoDir
	for _, seg := range strings.Split(rel, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return &cellError{fmt.Sprintf("The volume path %s isn't valid.", rel)}
		}
		dir = filepath.Join(dir, seg)
		fi, err := os.Lstat(dir)
		switch {
		case errors.Is(err, os.ErrNotExist):
			if err := os.Mkdir(dir, 0o755); err != nil {
				return err
			}
		case err != nil:
			return err
		case fi.Mode()&os.ModeSymlink != 0:
			return &cellError{fmt.Sprintf("The volume can't be mounted at %s: the repository has a symlink there.", rel)}
		case !fi.IsDir():
			return &cellError{fmt.Sprintf("The volume can't be mounted at %s: the repository has a file there.", rel)}
		}
	}
	return nil
}

// volumeMounts returns the fstab lines that mount a cell's volumes into its jail root.
func (a *Agent) volumeMounts(cell api.Cell, repoDir, root string) (string, error) {
	var b strings.Builder
	for _, v := range cell.Volumes {
		ds := a.volumeDataset(v.NamespaceID, v.ID)
		if !zfsExists(ds) {
			return "", &cellError{"The service's volume isn't ready yet."}
		}
		src, err := zfsMountpoint(ds)
		if errors.Is(err, errNotMounted) {
			return "", &cellError{"The service's volume isn't available yet."}
		}
		if err != nil {
			return "", err
		}
		if err := prepareMountPoint(repoDir, v.Path); err != nil {
			return "", err
		}
		// The dataset's exec=off doesn't carry over to a nullfs mount of it: say it again here.
		fmt.Fprintf(&b, "%s\t%s/srv/%s\tnullfs\trw,noexec,nosuid\t0\t0\n", src, root, v.Path)
	}
	return b.String(), nil
}
