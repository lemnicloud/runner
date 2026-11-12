package agent

import (
	"context"
	"strconv"

	"angelcloud/backend/api"
)

// References include waiters, so an entry cannot be replaced while it is in use.
type multipartLock struct {
	gate *volumeRWLock
	refs int
}

func (a *Agent) retainMultipartLock(key string) (*volumeRWLock, func()) {
	a.uploadLocksMu.Lock()
	defer a.uploadLocksMu.Unlock()
	if a.uploadLocks == nil {
		a.uploadLocks = make(map[string]*multipartLock)
	}
	entry := a.uploadLocks[key]
	if entry == nil {
		entry = &multipartLock{gate: newVolumeRWLock()}
		a.uploadLocks[key] = entry
	}
	entry.refs++
	return entry.gate, func() {
		a.uploadLocksMu.Lock()
		defer a.uploadLocksMu.Unlock()
		entry.refs--
		if entry.refs == 0 {
			delete(a.uploadLocks, key)
		}
	}
}

func (a *Agent) withUploadLock(ctx context.Context, volume string, req api.FileRequest, fn func() (api.FileResponse, error)) (api.FileResponse, error) {
	if req.UploadID == "" {
		return api.FileResponse{}, failFile(400, "Missing upload.")
	}
	key := volume + "/" + req.UploadID
	gate, release := a.retainMultipartLock(key)
	defer release()
	part := req.Op == "part" || req.Op == "part-copy"
	if err := ctx.Err(); err != nil {
		return api.FileResponse{}, err
	}
	if err := gate.lock(ctx, !part); err != nil {
		return api.FileResponse{}, err
	}
	defer gate.unlock(!part)
	if part {
		lock, release := a.retainMultipartLock(key + "/" + strconv.Itoa(req.PartNumber))
		defer release()
		if err := lock.lock(ctx, true); err != nil {
			return api.FileResponse{}, err
		}
		defer lock.unlock(true)
	}
	if err := ctx.Err(); err != nil {
		return api.FileResponse{}, err
	}
	return fn()
}
