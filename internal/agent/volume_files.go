package agent

import (
	"bytes"
	"context"
	"io"
	"sync"
	"time"

	"angelcloud/backend/api"
)

func (a *Agent) volumeFileLock(id string) *sync.Mutex {
	v, _ := a.fileLocks.LoadOrStore(id, &sync.Mutex{})
	return v.(*sync.Mutex)
}

func (a *Agent) executeFile(ctx context.Context, offer api.FileOffer, upload io.Reader, wire *api.FileWire) (api.FileResponse, error) {
	fs, release, err := a.prepareVolume(ctx, offer)
	if err != nil {
		return api.FileResponse{}, err
	}
	defer release()
	req := offer.Request
	switch req.Op {
	case "list":
		return fs.list(ctx, req)
	case "read":
		file, e := fs.read(req.Path)
		if e != nil {
			return api.FileResponse{}, e
		}
		defer file.Close()
		b, e := textContents(file)
		if e != nil {
			return api.FileResponse{}, e
		}
		return api.FileResponse{Status: 200, Content: string(b), Revision: revision(b)}, nil
	case "download":
		file, e := fs.read(req.Path)
		if e != nil {
			return api.FileResponse{}, e
		}
		defer file.Close()
		stat, e := file.Stat()
		if e != nil {
			return api.FileResponse{}, e
		}
		if e = wire.JSON(api.FileResponse{Status: 200, Size: stat.Size()}); e != nil {
			return api.FileResponse{}, e
		}
		e = wire.Send(io.LimitReader(file, stat.Size()))
		return api.FileResponse{Status: 200}, e
	case "upload":
		if upload == nil {
			return api.FileResponse{}, failFile(400, "Missing upload.")
		}
		err = fs.write(ctx, req.Path, upload, req.Replace, "")
		return fileResult(err), nil
	case "create":
		err = fs.write(ctx, req.Path, bytes.NewReader(nil), false, "")
	default:
		err = fs.mutate(ctx, req)
	}
	response := fileResult(err)
	if err == nil && req.Op == "write" {
		response.Revision = revision([]byte(req.Content))
	}
	return response, nil
}

// prepareVolume checks the snapshot, then locks and opens the volume filesystem.
// The returned function closes the filesystem and releases the lock.
func (a *Agent) prepareVolume(ctx context.Context, offer api.FileOffer) (*volumeFS, func(), error) {
	a.mu.Lock()
	valid := false
	if a.snap != nil {
		for _, v := range a.snap.Volumes {
			if v.ID == offer.Volume && v.NamespaceID == offer.Namespace && v.DesiredState != "deleted" {
				valid = true
				break
			}
		}
	}
	a.mu.Unlock()
	if !valid {
		return nil, nil, failFile(404, "This volume is not available on this runner.")
	}
	lock := a.volumeFileLock(offer.Volume)
	for !lock.TryLock() {
		if !sleep(ctx, 50*time.Millisecond) {
			return nil, nil, ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		lock.Unlock()
		return nil, nil, err
	}
	dir, err := zfsMountpoint(a.volumeDataset(offer.Namespace, offer.Volume))
	if err != nil {
		lock.Unlock()
		return nil, nil, failFile(503, "The volume filesystem is unavailable.")
	}
	fs, err := openVolumeFS(dir, svcUID)
	if err != nil {
		lock.Unlock()
		return nil, nil, err
	}
	return fs, func() { fs.root.Close(); lock.Unlock() }, nil
}
