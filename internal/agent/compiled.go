package agent

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"

	"angelcloud/backend/api"
)

// publishError is a compiled publish the service's owner can act on. reason is that
// message. err is the runner log, and may be nil.
type publishError struct {
	reason string
	err    error
}

func (e *publishError) Error() string {
	if e.err != nil {
		return e.err.Error()
	}
	return e.reason
}

func (e *publishError) Unwrap() error { return e.err }

// publishFail turns a host error into a message for the service's owner.
func publishFail(err error) error {
	if err == nil {
		return nil
	}
	var pub *publishError
	if errors.As(err, &pub) {
		return err
	}
	if outOfSpace(err, err.Error()) {
		return &publishError{reason: repoStorageFull, err: err}
	}
	return &publishError{reason: "The build couldn't be published. If this keeps happening, contact your administrator.", err: err}
}

// compiledRecoverPlan says what to do with a publish that stopped midway.
// bin is <release>-bin, full is the renamed checkout, dest is the release dataset.
func compiledRecoverPlan(binExists, fullExists, destExists bool) (destroyBin, renameFullBack, destroyFull bool) {
	destroyBin = binExists
	if fullExists && !destExists {
		renameFullBack = true
	}
	if fullExists && destExists {
		destroyFull = true
	}
	return destroyBin, renameFullBack, destroyFull
}

// recoverCompiledSwap puts a release's dataset back before a checkout retries a publish
// that stopped between renames. A finished publish has already removed the sidecars.
func (a *Agent) recoverCompiledSwap(rel api.Release) error {
	dest := a.releaseDataset(rel.NamespaceID, rel.ServiceID, rel.ID)
	bin, full := dest+"-bin", dest+"-full"
	destroyBin, renameBack, destroyFull := compiledRecoverPlan(zfsExists(bin), zfsExists(full), zfsExists(dest))
	if destroyBin {
		if _, err := run("zfs", "destroy", "-r", bin); err != nil {
			return err
		}
	}
	if renameBack {
		if _, err := run("zfs", "rename", full, dest); err != nil {
			return err
		}
	}
	if destroyFull {
		if _, err := run("zfs", "destroy", "-r", full); err != nil {
			return err
		}
	}
	return nil
}

// publishCompiled copies the release's binary into an empty dataset and swaps that
// dataset into the release's name. The checkout mount is read, then removed.
// The previous release's dataset is not touched.
func (a *Agent) publishCompiled(rel api.Release, checkout string) (int64, error) {
	dest := a.releaseDataset(rel.NamespaceID, rel.ServiceID, rel.ID)
	bin := dest + "-bin"
	full := dest + "-full"
	if zfsExists(bin) {
		if _, err := run("zfs", "destroy", "-r", bin); err != nil {
			return 0, publishFail(err)
		}
	}
	if _, err := run("zfs", "create", bin); err != nil {
		return 0, publishFail(err)
	}
	mount, err := zfsMountpoint(bin)
	if err != nil {
		_, _ = run("zfs", "destroy", "-r", bin)
		return 0, publishFail(err)
	}
	n, err := stageCompiledTree(checkout, mount, rel.RootDir, rel.TargetBinary, rel.KeepPaths)
	if err != nil {
		_, _ = run("zfs", "destroy", "-r", bin)
		return 0, publishFail(err)
	}
	if _, err := run("zfs", "rename", dest, full); err != nil {
		_, _ = run("zfs", "destroy", "-r", bin)
		return 0, publishFail(err)
	}
	if _, err := run("zfs", "rename", bin, dest); err != nil {
		_, _ = run("zfs", "rename", full, dest)
		_, _ = run("zfs", "destroy", "-r", bin)
		return 0, publishFail(err)
	}
	if _, err := run("zfs", "destroy", "-r", full); err != nil {
		// The slim tree is in place. Put the checkout back and drop it so the
		// release fails with no dataset of its own.
		_, _ = run("zfs", "destroy", "-r", dest)
		_, _ = run("zfs", "rename", full, dest)
		return 0, publishFail(err)
	}
	return n, nil
}

// stageCompiledTree writes one regular file, and an empty directory for each volume
// mount, into dest. Source paths cannot escape the checkout; final symlinks are refused.
func stageCompiledTree(checkout, dest, rootDir, target string, keep []string) (int64, error) {
	rel, shown, err := compiledRelative(rootDir, target)
	if err != nil {
		return 0, err
	}
	if compiledOnVolume(rel, keep) {
		return 0, &publishError{reason: "The binary path is on a volume, so the running service wouldn't see it."}
	}
	root, err := os.OpenRoot(checkout)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	if info, err := root.Lstat(filepath.FromSlash(rel)); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return 0, &publishError{reason: fmt.Sprintf("The build didn't produce %s.", shown)}
	}
	in, err := root.OpenFile(filepath.FromSlash(rel), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if os.IsNotExist(err) || errors.Is(err, syscall.ELOOP) {
			return 0, &publishError{reason: fmt.Sprintf("The build didn't produce %s.", shown)}
		}
		return 0, err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, &publishError{reason: fmt.Sprintf("The build didn't produce %s.", shown)}
	}
	if err := mkdirOwned(dest, ""); err != nil {
		return 0, err
	}
	parent := path.Dir(rel)
	if parent != "." {
		if err := mkdirOwned(dest, parent); err != nil {
			return 0, err
		}
	}
	n, err := copyRegular(in, filepath.Join(dest, filepath.FromSlash(rel)), info.Mode().Perm())
	if err != nil {
		return 0, err
	}
	seen := map[string]bool{}
	for _, k := range keep {
		top := keepTop(k)
		if top == "" || seen[top] {
			continue
		}
		seen[top] = true
		if err := mkdirOwned(dest, top); err != nil {
			return 0, err
		}
	}
	return n, nil
}

// compiledRelative is the file's path under the checkout, and the path to show the
// owner (relative to the working directory).
func compiledRelative(rootDir, target string) (under, shown string, err error) {
	shown, msg := cleanCompiledTarget(target)
	if msg != "" {
		if msg == "Add the binary path." {
			return "", "", &publishError{reason: "The build didn't produce the binary."}
		}
		return "", "", &publishError{reason: "The binary path is outside the working directory."}
	}
	root := strings.Trim(strings.TrimSpace(filepath.ToSlash(rootDir)), "/")
	if root == "" || root == "." {
		return shown, shown, nil
	}
	for _, part := range strings.Split(root, "/") {
		if part == "" || part == ".." {
			return "", "", &publishError{reason: "The binary path is outside the working directory."}
		}
	}
	under = path.Clean(root + "/" + shown)
	if under == "." || under == ".." || strings.HasPrefix(under, "../") {
		return "", "", &publishError{reason: "The binary path is outside the working directory."}
	}
	return under, shown, nil
}

func cleanCompiledTarget(raw string) (string, string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "Add the binary path."
	}
	if len(raw) > 1024 {
		return "", "Must be at most 1024 characters."
	}
	if strings.ContainsRune(raw, 0) || strings.ContainsAny(raw, "\\\n\r") || strings.HasPrefix(raw, "/") {
		return "", "Use a relative path, like bin/server."
	}
	for _, part := range strings.Split(raw, "/") {
		if part == ".." {
			return "", "The binary path is outside the working directory."
		}
	}
	cleaned := path.Clean(raw)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", "The binary path is outside the working directory."
	}
	return cleaned, ""
}

func compiledOnVolume(rel string, keep []string) bool {
	rel = path.Clean(rel)
	for _, k := range keep {
		k = path.Clean(strings.Trim(filepath.ToSlash(k), "/"))
		if k == "." || k == "" {
			continue
		}
		if rel == k || strings.HasPrefix(rel, k+"/") || strings.HasPrefix(k, rel+"/") {
			return true
		}
	}
	return false
}

func keepTop(p string) string {
	p = strings.Trim(filepath.ToSlash(p), "/")
	if p == "" || p == "." {
		return ""
	}
	return strings.Split(p, "/")[0]
}

func mkdirOwned(root, rel string) error {
	cur := root
	if err := os.MkdirAll(cur, 0o755); err != nil {
		return err
	}
	if err := ownCompiled(cur, 0o755); err != nil {
		return err
	}
	if rel == "" || rel == "." {
		return nil
	}
	for _, part := range strings.Split(rel, "/") {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		if err := os.MkdirAll(cur, 0o755); err != nil {
			return err
		}
		if err := ownCompiled(cur, 0o755); err != nil {
			return err
		}
	}
	return nil
}

func copyRegular(in *os.File, dst string, mode os.FileMode) (int64, error) {
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return 0, err
	}
	n, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return n, copyErr
	}
	if closeErr != nil {
		return n, closeErr
	}
	if err := ownCompiled(dst, mode); err != nil {
		return n, err
	}
	return n, nil
}

// ownCompiled sets the owner to the service account. Unit tests run unprivileged, so a
// permission error there is ignored. The runner itself is root.
func ownCompiled(path string, mode os.FileMode) error {
	if err := os.Chmod(path, mode); err != nil {
		return err
	}
	if err := os.Chown(path, svcUID, svcUID); err != nil {
		if errors.Is(err, syscall.EPERM) && os.Geteuid() != 0 {
			return nil
		}
		return err
	}
	return nil
}
