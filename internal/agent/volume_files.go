package agent

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"sync"

	"angelcloud/backend/api"
)

func (a *Agent) volumeFileLock(id string) *volumeRWLock {
	if v, ok := a.fileLocks.Load(id); ok {
		return v.(*volumeRWLock)
	}
	v, _ := a.fileLocks.LoadOrStore(id, newVolumeRWLock())
	return v.(*volumeRWLock)
}

// lockVolume takes a volume's lock on its own, for a step that needs it after the volume
// was opened without it. It returns the release.
func (a *Agent) lockVolume(ctx context.Context, id string) (func(), error) {
	lock := a.volumeFileLock(id)
	if err := lock.lock(ctx, true); err != nil {
		return nil, err
	}
	if check, ok := ctx.Value(storagePublicationKey{}).(func() error); ok {
		if err := check(); err != nil {
			lock.unlock(true)
			return nil, err
		}
	}
	return func() { lock.unlock(true) }, nil
}

func (a *Agent) executeFile(ctx context.Context, offer api.FileOffer, upload io.Reader) (api.FileResponse, error) {
	return a.executeWithVolume(ctx, offer, upload, a.prepareVolume)
}
func (a *Agent) executeWithVolume(ctx context.Context, offer api.FileOffer, upload io.Reader, prepare func(context.Context, api.FileOffer, volumeLock) (*volumeFS, func(), error)) (api.FileResponse, error) {
	mode := lockExclusive
	switch offer.Request.Op {
	case "list", "stat", "read", "list-parts", "list-uploads":
		mode = lockShared
	case "part", "part-copy", "upload", "complete", "abort", "copy":
		// These stream or assemble bytes into a staging file without the lock, then take it
		// only to publish.
		mode = lockNone
	}
	fs, release, err := prepare(ctx, offer, mode)
	if err != nil {
		return api.FileResponse{}, err
	}
	defer release()
	req := offer.Request
	switch req.Op {
	case "list":
		if req.EmptyPage || req.MaxKeys > 0 || req.Recursive || req.Prefix != "" || req.Delimiter != "" {
			return fs.listKeys(ctx, req)
		}
		return fs.list(ctx, req)
	case "stat":
		return fs.stat(req.Path)
	case "delete-many":
		return fs.deleteMany(ctx, req.Paths)
	case "multipart-create":
		return fs.createMultipart(req.Path)
	case "part":
		return a.withUploadLock(ctx, offer.Volume, req, func() (api.FileResponse, error) {
			return fs.writePart(ctx, req, upload)
		})
	case "part-copy":
		return a.withUploadLock(ctx, offer.Volume, req, func() (api.FileResponse, error) {
			return fs.copyPart(ctx, a, offer.Namespace, req)
		})
	case "complete":
		return a.withUploadLock(ctx, offer.Volume, req, func() (api.FileResponse, error) {
			staged, err := fs.assembleMultipart(ctx, req)
			if err != nil {
				return api.FileResponse{}, err
			}
			defer staged.discard()
			unlock, err := a.lockVolume(ctx, offer.Volume)
			if err != nil {
				return api.FileResponse{}, err
			}
			// S3 always replaces; the file browser replaces only when asked.
			err = staged.publish(req.Replace)
			unlock()
			if err != nil {
				return api.FileResponse{}, err
			}
			_ = fs.abortMultipart(req.UploadID)
			return api.FileResponse{Status: 200, ETag: staged.etag}, nil
		})
	case "abort":
		return a.withUploadLock(ctx, offer.Volume, req, func() (api.FileResponse, error) {
			err := fs.abortMultipart(req.UploadID)
			if errors.Is(err, os.ErrNotExist) {
				return api.FileResponse{}, &multipartError{"NoSuchUpload", failFile(404, "Upload not found.")}
			}
			return fileResult(err), nil
		})
	case "list-parts":
		return fs.listParts(req)
	case "list-uploads":
		return fs.listUploads(ctx, req)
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
	case "upload":
		if upload == nil {
			return api.FileResponse{}, failFile(400, "Missing upload.")
		}
		if req.Parents {
			if e := fs.mkdirParents(req.Path); e != nil {
				return api.FileResponse{}, e
			}
		}
		if !req.Replace {
			// Fail before reading the body. publish checks again.
			if info, e := fs.stat(req.Path); e == nil && info.Status == 200 {
				return fileResult(os.ErrExist), nil
			}
		}
		staged, err := fs.stage(ctx, req.Path, upload)
		if err != nil {
			return fileResult(err), nil
		}
		defer staged.discard()
		unlock, err := a.lockVolume(ctx, offer.Volume)
		if err != nil {
			return api.FileResponse{}, err
		}
		err = staged.publish(req.Replace)
		unlock()
		resp := fileResult(err)
		if err == nil {
			resp.ETag, resp.Size = staged.etag, staged.size
		}
		return resp, nil
	case "create":
		err = fs.write(ctx, req.Path, bytes.NewReader(nil), false, "")
	case "copy":
		if req.DestinationVolume != "" && req.DestinationVolume != offer.Volume {
			err = a.copyFrom(ctx, fs, offer)
		} else {
			err = a.copyWithin(ctx, fs, offer)
		}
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
type volumeLock int

const (
	lockExclusive volumeLock = iota
	lockShared
	lockNone
)

func (a *Agent) prepareVolume(ctx context.Context, offer api.FileOffer, mode volumeLock) (*volumeFS, func(), error) {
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
	releaseLock := func() {}
	if mode != lockNone {
		exclusive := mode == lockExclusive
		if err := lock.lock(ctx, exclusive); err != nil {
			return nil, nil, err
		}
		releaseLock = func() { lock.unlock(exclusive) }
	}
	root, err := a.openVolumeRoot(a.volumeDataset(offer.Namespace, offer.Volume))
	if err != nil {
		releaseLock()
		return nil, nil, failFile(503, "The volume filesystem is unavailable.")
	}
	fs := &volumeFS{root: root, uid: svcUID}
	var once sync.Once
	return fs, func() { once.Do(func() { fs.root.Close(); releaseLock() }) }, nil
}
