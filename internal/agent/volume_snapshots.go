package agent

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"angelcloud/backend/api"
)

var snapshotIDPattern = regexp.MustCompile(`^[a-z0-9]{15}$`)

type snapshotSpace struct{ used, referenced int64 }

// The caller holds the volume's exclusive lock. Unknown on-disk snapshots are left alone.
func (a *Agent) reconcileVolumeSnapshots(ctx context.Context, v api.Volume, ds string) []api.VolumeSnapshotStatus {
	if len(v.Snapshots) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := runContext(ctx, "zfs", "list", "-Hp", "-t", "snapshot", "-o", "name,used,referenced", "-r", ds)
	space, parseErr := parseSnapshotSpace(out)
	if err == nil {
		err = parseErr
	}
	states := make([]api.VolumeSnapshotStatus, 0, len(v.Snapshots))
	for _, snapshot := range v.Snapshots {
		state := api.VolumeSnapshotStatus{ID: snapshot.ID, Status: "ready"}
		name := ds + "@angelcloud-" + snapshot.ID
		info, exists := space[name]
		var opErr error
		switch {
		case !snapshotIDPattern.MatchString(snapshot.ID):
			opErr = fmt.Errorf("invalid snapshot id")
		case err != nil:
			opErr = err
		case snapshot.DesiredState == "deleted":
			lock := a.volumeFileLock("snapshot:" + snapshot.ID)
			if !lock.tryLock() {
				continue
			}
			if exists {
				_, opErr = runContext(ctx, "zfs", "destroy", name)
			}
			lock.unlock(true)
			if opErr == nil {
				state.Status = "destroyed"
			}
		case snapshot.DesiredState != "present":
			opErr = fmt.Errorf("invalid snapshot desired state")
		case !exists && snapshot.Status == "ready":
			opErr = fmt.Errorf("previously ready snapshot is missing")
		case !exists:
			_, opErr = runContext(ctx, "zfs", "snapshot", name)
			if opErr == nil {
				var result string
				result, opErr = runContext(ctx, "zfs", "list", "-Hp", "-t", "snapshot", "-o", "name,used,referenced", name)
				if opErr == nil {
					var created map[string]snapshotSpace
					created, opErr = parseSnapshotSpace(result)
					info, exists = created[name]
					if opErr == nil && !exists {
						opErr = fmt.Errorf("snapshot missing after creation")
					}
				}
			}
		}
		state.UniqueBytes = info.used
		state.ReferencedBytes = info.referenced
		if opErr != nil {
			a.log.Error("reconciling volume snapshot", "volume", v.ID, "snapshot", snapshot.ID, "error", opErr)
			state.Status = "failed"
			state.Error = "The snapshot could not be prepared. The runner will retry."
			if snapshot.DesiredState == "deleted" {
				state.Error = "The snapshot could not be deleted. The runner will retry."
			}
		}
		if err == nil && opErr != nil && !exists && snapshot.Status == "ready" && snapshot.Backup != nil {
			state.Backup = &api.VolumeBackupStatus{Status: "failed"}
		}
		if opErr == nil && exists && snapshot.DesiredState == "present" {
			state.Backup = a.volumeBackupStatus(ctx, v, snapshot, ds)
		}
		if snapshot.DesiredState == "deleted" && opErr == nil {
			a.backupWork.Delete(snapshot.ID)
		}
		states = append(states, state)
	}
	return states
}

func parseSnapshotSpace(out string) (map[string]snapshotSpace, error) {
	space := map[string]snapshotSpace{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) != 3 {
			return nil, fmt.Errorf("invalid snapshot space response")
		}
		used, e1 := strconv.ParseInt(fields[1], 10, 64)
		referenced, e2 := strconv.ParseInt(fields[2], 10, 64)
		if e1 != nil || e2 != nil || used < 0 || referenced < 0 {
			return nil, fmt.Errorf("invalid snapshot space measurement")
		}
		space[fields[0]] = snapshotSpace{used: used, referenced: referenced}
	}
	return space, nil
}
