package agent

import (
	"context"
	"os"
	"strings"

	"angelcloud/backend/api"
	"golang.org/x/sys/unix"
)

// Regular files are pinned by an open descriptor while bytes are staged. Directory
// copies retain the existing exclusive traversal semantics.
func (a *Agent) copyWithin(ctx context.Context, f *volumeFS, offer api.FileOffer) error {
	req := offer.Request
	src, err := cleanFilePath(req.Path)
	if err != nil {
		return err
	}
	dst, err := cleanFilePath(req.Destination)
	if err != nil {
		return err
	}
	if src == dst || strings.HasPrefix(dst, src+"/") {
		return failFile(400, "Choose a destination outside the source directory.")
	}
	lock := a.volumeFileLock(offer.Volume)
	if err := lock.lock(ctx, false); err != nil {
		return err
	}
	dir, name, err := f.parent(src)
	if err != nil {
		lock.unlock(false)
		return err
	}
	stat, err := statAt(dir, name)
	if err != nil {
		dir.Close()
		lock.unlock(false)
		return err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG {
		dir.Close()
		lock.unlock(false)
		unlock, err := a.lockVolume(ctx, offer.Volume)
		if err != nil {
			return err
		}
		defer unlock()
		return f.mutate(ctx, req)
	}
	file, err := regularAt(dir, name)
	dir.Close()
	lock.unlock(false)
	if err != nil {
		return err
	}
	defer file.Close()
	if req.Parents {
		if err := f.mkdirParents(dst); err != nil {
			return err
		}
	}
	if !req.Replace {
		if _, err := f.stat(dst); err == nil {
			return os.ErrExist
		}
	}
	staged, err := f.stage(ctx, dst, file)
	if err != nil {
		return err
	}
	defer staged.discard()
	// A file copy keeps the source permissions, including when replacing a target.
	copied, err := regularAt(staged.stage, staged.tmp)
	if err != nil {
		return err
	}
	err = copied.Chmod(os.FileMode(stat.Mode & 0777))
	if err == nil {
		err = copied.Sync()
	}
	closeErr := copied.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	unlock, err := a.lockVolume(ctx, offer.Volume)
	if err != nil {
		return err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	return staged.publish(req.Replace)
}
