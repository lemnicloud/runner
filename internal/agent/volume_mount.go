package agent

import (
	"bytes"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// openVolumeRoot opens a volume dataset's mounted root without running zfs.
//
// The path is remembered per dataset. Whatever it says, the opened directory is used only if
// fstatfs reports it is the root of a ZFS filesystem mounted from that dataset. An unmounted
// dataset's mountpoint is an empty directory on the parent dataset, so it fails that check
// (see errNotMounted). Checking the open descriptor, rather than asking zfs first and opening
// after, also leaves no gap for an unmount in between. When the check fails, zfs is asked
// once for the current mountpoint, which also covers a dataset whose mountpoint moved.
func (a *Agent) openVolumeRoot(dataset string) (*os.File, error) {
	if dir, ok := a.mountpoints.Load(dataset); ok {
		if f, err := openMountedDataset(dir.(string), dataset); err == nil {
			return f, nil
		}
		a.mountpoints.Delete(dataset)
	}
	dir, err := zfsMountpoint(dataset)
	if err != nil {
		return nil, err
	}
	f, err := openMountedDataset(dir, dataset)
	if err != nil {
		return nil, err
	}
	a.mountpoints.Store(dataset, dir)
	return f, nil
}

func openMountedDataset(dir, dataset string) (*os.File, error) {
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), dir)
	if err := checkMountedFrom(f, "zfs", dataset); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// checkMountedFrom confirms f is on a filesystem of type fsType mounted from source.
func checkMountedFrom(f *os.File, fsType, source string) error {
	var st unix.Statfs_t
	if err := unix.Fstatfs(int(f.Fd()), &st); err != nil {
		return err
	}
	gotType := string(cString(st.Fstypename[:]))
	gotSource := string(cString(st.Mntfromname[:]))
	if gotType != fsType || gotSource != source {
		return fmt.Errorf("%s is on %s %q, not %s: %w", f.Name(), gotType, gotSource, source, errNotMounted)
	}
	return nil
}

func cString(b []byte) []byte {
	if i := bytes.IndexByte(b, 0); i >= 0 {
		return b[:i]
	}
	return b
}
