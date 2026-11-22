package agent

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"angelcloud/backend/api"
	"angelcloud/backend/backup"
	"angelcloud/backend/backup/googledrive"
)

type volumeBackupWork struct {
	sync.Mutex
	result api.VolumeBackupStatus
}

// Only this small adapter knows which provider is enabled on this runner.
func backupDestination(ctx context.Context, d api.BackupDestination) (backup.Destination, error) {
	if d.GoogleDrive != nil {
		return &googledrive.Folder{Client: googledrive.New(ctx, *d.GoogleDrive), ID: d.GoogleDrive.FolderID}, nil
	}
	return nil, errors.New("backup destination is unavailable")
}

func (a *Agent) volumeBackupStatus(parent context.Context, v api.Volume, s api.VolumeSnapshot, ds string) *api.VolumeBackupStatus {
	if s.Backup == nil {
		return nil
	}
	request := *s.Backup
	a.backupOnce.Do(func() { a.backupSlots = make(chan struct{}, 2) })
	// IDs originate in the control plane, never in archive filenames or local paths.
	if !recordIDRe.MatchString(request.ID) || !recordIDRe.MatchString(request.ScheduleID) || !strings.HasSuffix(request.Filename, ".tar.zst") {
		return &api.VolumeBackupStatus{Status: "failed"}
	}
	work := &volumeBackupWork{result: api.VolumeBackupStatus{Status: "running"}}
	existing, loaded := a.backupWork.LoadOrStore(s.ID, work)
	if loaded {
		work = existing.(*volumeBackupWork)
	} else {
		go func() {
			// A control-plane reconnect must not discard an otherwise healthy upload.
			// shortcut: upload sessions are not persisted; add durable sessions when restart costs justify them.
			ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 24*time.Hour)
			defer cancel()
			select {
			case a.backupSlots <- struct{}{}:
				defer func() { <-a.backupSlots }()
			case <-ctx.Done():
				work.Lock()
				work.result = api.VolumeBackupStatus{Status: "failed"}
				work.Unlock()
				return
			}
			snapshotLock := a.volumeFileLock("snapshot:" + s.ID)
			if err := snapshotLock.lock(ctx, false); err != nil {
				work.Lock()
				work.result = api.VolumeBackupStatus{Status: "failed"}
				work.Unlock()
				return
			}
			defer snapshotLock.unlock(false)
			result := api.VolumeBackupStatus{Status: "failed"}
			destination, err := backupDestination(ctx, request.Destination)
			if err == nil {
				var root string
				root, err = zfsMountpoint(ds)
				if err == nil {
					var uploaded backup.Result
					uploaded, err = backup.Run(ctx, filepath.Join(root, ".zfs", "snapshot", "angelcloud-"+s.ID), destination, backup.Export{ID: request.ID, Namespace: v.NamespaceID, ScheduleID: request.ScheduleID, Filename: request.Filename}, request.KeepLast)
					var retention backup.RetentionError
					if err == nil || errors.As(err, &retention) {
						result.Status = "succeeded"
						result.FileID = uploaded.FileID
						result.Bytes = uploaded.Bytes
						if err != nil {
							result.Error = "retention_failed"
						}
					}
				}
			}
			work.Lock()
			work.result = result
			work.Unlock()
			// Reconciliation reports the result using the current volume usage and session.
		}()
	}
	work.Lock()
	defer work.Unlock()
	result := work.result
	return &result
}
