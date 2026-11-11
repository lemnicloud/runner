package agent

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"angelcloud/backend/api"
)

// A volume made for a branch can start with a copy of its parent volume's files. It's a plain
// file copy, not a ZFS snapshot or clone, so the two share nothing afterwards. The copy's state
// lives on the dataset, so a restart picks it up: angelcloud:copy is "pending" from the moment
// the dataset is created until every file is in, then removed, or "failed" with the reason in
// angelcloud:copy_error. The volume is reported ready only once the copy is done.

const (
	volumeCopyProp      = "angelcloud:copy"
	volumeCopyErrorProp = "angelcloud:copy_error"
)

var errCopySourceMissing = errors.New("the volume to copy isn't on this runner")

// reconcileVolumeCopy creates a copied volume's dataset and runs its copy. It says whether the
// copy is done, so the volume is reconciled as usual.
func (a *Agent) reconcileVolumeCopy(ctx context.Context, v api.Volume, ds string) bool {
	if !zfsExists(ds) {
		err := a.ensureNamespaceRoot("volumes", v.NamespaceID)
		if err == nil {
			err = ensureVolume(ds, v.SizeMB, volumeCopyProp+"=pending")
		}
		if err != nil {
			a.log.Error("preparing volume", "volume", v.ID, "error", err)
			a.reportVolume(ctx, v.ID, api.VolumeStatus{Status: "failed", Error: "The volume couldn't be prepared. If this keeps happening, contact your administrator."})
			return false
		}
	}
	switch zfsUserProp(ds, volumeCopyProp) {
	case "pending":
		a.startVolumeCopy(ctx, v, ds)
		return false
	case "failed":
		a.reportVolume(ctx, v.ID, api.VolumeStatus{Status: "failed", Error: zfsUserProp(ds, volumeCopyErrorProp)})
		return false
	}
	return true
}

// reportVolume reports a volume's status when it changed. The caller holds a.mu.
func (a *Agent) reportVolume(ctx context.Context, id string, status api.VolumeStatus) {
	if prev, ok := a.reportedVolumes[id]; !ok || !reflect.DeepEqual(prev, status) {
		a.reportedVolumes[id] = status
		a.report(ctx, "/internal/volumes/"+id+"/status", status)
	}
}

// startVolumeCopy runs a volume's copy in the background, once at a time.
func (a *Agent) startVolumeCopy(ctx context.Context, v api.Volume, ds string) {
	if _, running := a.volumeCopies.LoadOrStore(v.ID, true); running {
		return
	}
	go func() {
		defer a.volumeCopies.Delete(v.ID)
		err := a.copyVolumeData(ctx, v, ds)
		if ctx.Err() != nil || !zfsExists(ds) {
			return // stopping, or the volume was deleted: a restart copies again
		}
		var status api.VolumeStatus
		if err != nil {
			a.log.Error("copying volume", "volume", v.ID, "from", v.CopyFrom, "error", err)
			msg := volumeCopyMessage(err)
			_, _ = run("zfs", "set", volumeCopyErrorProp+"="+msg, ds)
			if _, setErr := run("zfs", "set", volumeCopyProp+"=failed", ds); setErr != nil {
				return // still pending: the next pass tries again
			}
			status = api.VolumeStatus{Status: "failed", Error: msg}
		} else {
			if _, err := run("zfs", "inherit", volumeCopyProp, ds); err != nil {
				return
			}
			status = api.VolumeStatus{Status: "ready"}
			if used, err := run("zfs", "get", "-Hp", "-o", "value", "used", ds); err == nil {
				status.UsedBytes, _ = strconv.ParseInt(strings.TrimSpace(used), 10, 64)
			}
			a.log.Info("volume copied", "volume", v.ID, "from", v.CopyFrom)
		}
		a.mu.Lock()
		a.reportVolume(ctx, v.ID, status)
		a.mu.Unlock()
	}()
}

// copyVolumeData fills a volume with another volume's files, replacing anything a copy cut short
// left behind.
func (a *Agent) copyVolumeData(ctx context.Context, v api.Volume, ds string) error {
	if v.RestoreSnapshot != "" {
		if !snapshotIDPattern.MatchString(v.RestoreSnapshot) {
			return errors.New("invalid snapshot id")
		}
		// Keep the source snapshot and destination dataset alive throughout the independent copy.
		// Snapshot locks do not block writes to the live source volume.
		sourceLock := a.volumeFileLock("snapshot:" + v.RestoreSnapshot)
		if err := sourceLock.lock(ctx, false); err != nil {
			return err
		}
		defer sourceLock.unlock(false)
		destinationLock := a.volumeFileLock(v.ID)
		if err := destinationLock.lock(ctx, true); err != nil {
			return err
		}
		defer destinationLock.unlock(true)
	}
	src := a.volumeDataset(v.NamespaceID, v.CopyFrom)
	if !zfsExists(src) {
		return errCopySourceMissing
	}
	srcRoot, err := a.openVolumeRoot(src)
	if err != nil {
		return err
	}
	defer srcRoot.Close()
	copyRoot := srcRoot
	if v.RestoreSnapshot != "" {
		// The id is backend-generated, and the mounted root was verified above.
		snapshotName := "angelcloud-" + v.RestoreSnapshot
		copyRoot, err = openMountedDataset(filepath.Join(srcRoot.Name(), ".zfs", "snapshot", snapshotName), src+"@"+snapshotName)
		if err != nil {
			return err
		}
		defer copyRoot.Close()
	}
	dstRoot, err := a.openVolumeRoot(ds)
	if err != nil {
		return err
	}
	defer dstRoot.Close()
	if err := clearDir(ctx, dstRoot); err != nil {
		return err
	}
	return copyVolumeTree(ctx, copyRoot, dstRoot)
}

func volumeCopyMessage(err error) string {
	switch {
	case errors.Is(err, errCopySourceMissing):
		return "The volume to copy from isn't available. Delete this volume and create an empty one."
	case errors.Is(err, unix.EDQUOT), errors.Is(err, unix.ENOSPC):
		return "The files didn't fit in this volume's size. Delete this volume and create a larger one."
	}
	return "The data couldn't be copied. If this keeps happening, contact your administrator."
}

// clearDir removes everything in a directory.
func clearDir(ctx context.Context, d *os.File) error {
	names, err := d.Readdirnames(-1)
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := removeAt(ctx, d, name); err != nil {
			return err
		}
	}
	_, err = d.Seek(0, io.SeekStart)
	return err
}

// copyVolumeTree copies a directory's contents: directories, regular files and symbolic links,
// with their owners, modes and modification times. Sockets, pipes and devices aren't data, and
// the volume's own staging files are skipped. Nothing is followed through a link.
func copyVolumeTree(ctx context.Context, src, dst *os.File) error {
	for {
		names, err := src.Readdirnames(256)
		for _, name := range names {
			if reservedVolumeName(name) {
				continue
			}
			if err := copyVolumeEntry(ctx, src, dst, name); err != nil {
				return err
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func copyVolumeEntry(ctx context.Context, src, dst *os.File, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var st unix.Stat_t
	if err := unix.Fstatat(int(src.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	sfd, dfd := int(src.Fd()), int(dst.Fd())
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFDIR:
		if err := unix.Mkdirat(dfd, name, 0o700); err != nil {
			return err
		}
		from, err := openDirAt(src, name)
		if err != nil {
			return err
		}
		defer from.Close()
		to, err := openDirAt(dst, name)
		if err != nil {
			return err
		}
		defer to.Close()
		if err := copyVolumeTree(ctx, from, to); err != nil {
			return err
		}
	case unix.S_IFREG:
		in, err := unix.Openat(sfd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return err
		}
		from := os.NewFile(uintptr(in), name)
		defer from.Close()
		out, err := unix.Openat(dfd, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
		if err != nil {
			return err
		}
		to := os.NewFile(uintptr(out), name)
		defer to.Close()
		if _, err := copyFileRange(ctx, to, from); err != nil {
			return err
		}
	case unix.S_IFLNK:
		buf := make([]byte, unix.PathMax)
		n, err := unix.Readlinkat(sfd, name, buf)
		if err != nil {
			return err
		}
		if err := unix.Symlinkat(string(buf[:n]), dfd, name); err != nil {
			return err
		}
	default:
		return nil
	}
	if err := unix.Fchownat(dfd, name, int(st.Uid), int(st.Gid), unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFLNK {
		if err := unix.Fchmodat(dfd, name, uint32(st.Mode)&0o1777, 0); err != nil {
			return err
		}
	}
	times := []unix.Timespec{st.Atim, st.Mtim}
	return unix.UtimesNanoAt(dfd, name, times, unix.AT_SYMLINK_NOFOLLOW)
}

// zfsUserProp is a dataset's user property, or "" when it isn't set.
func zfsUserProp(ds, prop string) string {
	out, err := run("zfs", "get", "-H", "-o", "value", prop, ds)
	if v := strings.TrimSpace(out); err == nil && v != "-" {
		return v
	}
	return ""
}
