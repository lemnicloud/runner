package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"angelcloud/backend/api"
	runnerv1 "angelcloud/backend/api/runner/v1"
)

func (a *Agent) reportGRPC(ctx context.Context, path string, body any) {
	rep, key, err := statusReport(path, body)
	if err != nil {
		a.log.Warn("skipping status report", "path", path, "error", err)
		return
	}
	rep.ReportId = newID()
	a.pendingMu.Lock()
	if a.pending == nil {
		a.pending = map[string]*runnerv1.StatusReport{}
	}
	a.pending[key] = rep
	a.pendingMu.Unlock()
	if a.pendingKick == nil {
		return
	}
	select {
	case <-ctx.Done():
	case a.pendingKick <- struct{}{}:
	default:
	}
}

func (a *Agent) takeReportAck(ack *runnerv1.ReportAck) {
	if ack == nil {
		return
	}
	a.pendingMu.Lock()
	defer a.pendingMu.Unlock()
	for key, rep := range a.pending {
		if rep.GetReportId() != ack.GetReportId() {
			continue
		}
		keep := !ack.GetAccepted() && (ack.GetReason() == runnerv1.ErrorReason_ERROR_REASON_STALE_SESSION ||
			ack.GetReason() == runnerv1.ErrorReason_ERROR_REASON_UNAVAILABLE ||
			ack.GetReason() == runnerv1.ErrorReason_ERROR_REASON_CANCELLED)
		if !keep {
			delete(a.pending, key)
		}
		if !ack.GetAccepted() && !keep {
			a.log.Warn("status report rejected", "report", ack.GetReportId(), "reason", ack.GetReason().String(), "message", ack.GetMessage())
		}
	}
}

func (a *Agent) pendingReports() []*runnerv1.StatusReport {
	a.pendingMu.Lock()
	defer a.pendingMu.Unlock()
	gen := a.generation.Load()
	out := make([]*runnerv1.StatusReport, 0, len(a.pending))
	for _, rep := range a.pending {
		rep.SessionGeneration = gen
		out = append(out, rep)
	}
	return out
}

func statusReport(path string, body any) (*runnerv1.StatusReport, string, error) {
	switch {
	case len(path) > len("/internal/cells/") && path[:len("/internal/cells/")] == "/internal/cells/":
		id := pathID(path, "/internal/cells/")
		status, ok := body.(api.CellStatus)
		if !ok {
			return nil, "", fmt.Errorf("cell report has the wrong type")
		}
		state, err := cellStateProto(status.ActualState)
		if err != nil {
			return nil, "", err
		}
		restarts, ok := asInt32(status.Restarts)
		if !ok {
			return nil, "", fmt.Errorf("restart count is out of range")
		}
		return &runnerv1.StatusReport{Body: &runnerv1.StatusReport_Cell{Cell: &runnerv1.CellReport{
			CellId: id, ActualState: state, Ip: status.IP, Ready: status.Ready, Restarts: restarts, LastExitReason: status.LastExitReason,
		}}}, "cell:" + id, nil
	case hasPrefix(path, "/internal/releases/"):
		id := pathID(path, "/internal/releases/")
		status, ok := body.(api.ReleaseStatus)
		if !ok {
			return nil, "", fmt.Errorf("release report has the wrong type")
		}
		rep := &runnerv1.ReleaseReport{ReleaseId: id, CommitSha: status.CommitSHA, Error: status.Error, DatasetGone: status.DatasetGone,
			RefsChecked: status.RefsChecked, MissingRefs: append([]string(nil), status.MissingRefs...)}
		if status.Status != "" || !status.DatasetGone {
			state, err := releaseStateProto(status.Status)
			if err != nil {
				return nil, "", err
			}
			rep.Status = state
		}
		return &runnerv1.StatusReport{Body: &runnerv1.StatusReport_Release{Release: rep}}, "release:" + id, nil
	case hasPrefix(path, "/internal/runtime-versions/"):
		id := pathID(path, "/internal/runtime-versions/")
		rep, err := runtimeReport(id, body)
		if err != nil {
			return nil, "", err
		}
		return &runnerv1.StatusReport{Body: &runnerv1.StatusReport_Runtime{Runtime: rep}}, "runtime:" + id, nil
	case hasPrefix(path, "/internal/git-stores/"):
		id := pathID(path, "/internal/git-stores/")
		status, ok := body.(api.GitStatus)
		if !ok {
			return nil, "", fmt.Errorf("git report has the wrong type")
		}
		return &runnerv1.StatusReport{Body: &runnerv1.StatusReport_Git{Git: &runnerv1.GitReport{
			ServiceId: id, Generation: status.Generation, Error: status.Error,
		}}}, "git:" + id, nil
	case hasPrefix(path, "/internal/volumes/"):
		id := pathID(path, "/internal/volumes/")
		status, ok := body.(api.VolumeStatus)
		if !ok {
			return nil, "", fmt.Errorf("volume report has the wrong type")
		}
		rep := &runnerv1.VolumeReport{VolumeId: id, UsedBytes: status.UsedBytes, Error: status.Error, Destroyed: status.Destroyed, SnapshotUsedBytes: status.SnapshotUsedBytes, LiveUsedBytes: status.LiveUsedBytes, LogicalBytes: status.LogicalBytes}
		for _, s := range status.Snapshots {
			rep.Snapshots = append(rep.Snapshots, &runnerv1.VolumeSnapshotStatus{Id: s.ID, Status: s.Status, Error: s.Error, ReferencedBytes: s.ReferencedBytes, UniqueBytes: s.UniqueBytes, Backup: api.VolumeBackupStatusProto(s.Backup)})
		}
		if status.Status != "" || !status.Destroyed {
			state, err := volumeStateProto(status.Status)
			if err != nil {
				return nil, "", err
			}
			rep.Status = state
		}
		return &runnerv1.StatusReport{Body: &runnerv1.StatusReport_Volume{Volume: rep}}, "volume:" + id, nil
	default:
		return nil, "", fmt.Errorf("unknown report path")
	}
}

func runtimeReport(id string, body any) (*runnerv1.RuntimeReport, error) {
	fields, ok := body.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("runtime report has the wrong type")
	}
	rep := &runnerv1.RuntimeReport{RuntimeVersionId: id}
	destroyed, _ := fields["destroyed"].(bool)
	rep.Destroyed = destroyed
	if status, _ := fields["status"].(string); status != "" || !destroyed {
		state, err := runtimeStateProto(status)
		if err != nil {
			return nil, err
		}
		rep.Status = state
	}
	if v, _ := fields["freebsd_version"].(string); v != "" {
		rep.FreebsdVersion = v
	}
	if n, ok := asNumber(fields["osversion"]); ok {
		v, ok := asInt32(n)
		if !ok {
			return nil, fmt.Errorf("os version is out of range")
		}
		rep.OsVersion = v
	}
	if n, ok := asNumber(fields["size_bytes"]); ok {
		rep.SizeBytes = int64(n)
	}
	if n, ok := asNumber(fields["total_bytes"]); ok {
		rep.TotalBytes = int64(n)
	}
	if parent, _ := fields["parent_version"].(string); parent != "" {
		rep.ParentVersion = parent
	}
	switch pkgs := fields["packages"].(type) {
	case []string:
		rep.Packages = append([]string(nil), pkgs...)
	case []any:
		for _, item := range pkgs {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("package name is not a string")
			}
			rep.Packages = append(rep.Packages, s)
		}
	}
	if audit, ok := fields["audit"]; ok && audit != nil {
		b, err := json.Marshal(audit)
		if err != nil {
			return nil, err
		}
		rep.AuditJson = b
	}
	return rep, nil
}

func pathID(path, prefix string) string {
	const suffix = "/status"
	id := path[len(prefix):]
	if len(id) >= len(suffix) && id[len(id)-len(suffix):] == suffix {
		id = id[:len(id)-len(suffix)]
	}
	return id
}

func hasPrefix(s, prefix string) bool {
	return len(s) >= len(prefix) && s[:len(prefix)] == prefix
}

func asNumber(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int32:
		return int(n), true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	default:
		return 0, false
	}
}

func asInt32(n int) (int32, bool) {
	v := int32(n)
	return v, int(v) == n
}

func cellStateProto(s string) (runnerv1.CellState, error) {
	switch s {
	case "pending":
		return runnerv1.CellState_CELL_STATE_PENDING, nil
	case "starting":
		return runnerv1.CellState_CELL_STATE_STARTING, nil
	case "running":
		return runnerv1.CellState_CELL_STATE_RUNNING, nil
	case "stopping":
		return runnerv1.CellState_CELL_STATE_STOPPING, nil
	case "stopped":
		return runnerv1.CellState_CELL_STATE_STOPPED, nil
	case "failed":
		return runnerv1.CellState_CELL_STATE_FAILED, nil
	default:
		return 0, fmt.Errorf("unknown cell state %q", s)
	}
}

func releaseStateProto(s string) (runnerv1.ReleaseState, error) {
	switch s {
	case "queued":
		return runnerv1.ReleaseState_RELEASE_STATE_QUEUED, nil
	case "checking_out":
		return runnerv1.ReleaseState_RELEASE_STATE_CHECKING_OUT, nil
	case "building":
		return runnerv1.ReleaseState_RELEASE_STATE_BUILDING, nil
	case "ready":
		return runnerv1.ReleaseState_RELEASE_STATE_READY, nil
	case "failed":
		return runnerv1.ReleaseState_RELEASE_STATE_FAILED, nil
	default:
		return 0, fmt.Errorf("unknown release state %q", s)
	}
}

func runtimeStateProto(s string) (runnerv1.RuntimeState, error) {
	switch s {
	case "queued":
		return runnerv1.RuntimeState_RUNTIME_STATE_QUEUED, nil
	case "building":
		return runnerv1.RuntimeState_RUNTIME_STATE_BUILDING, nil
	case "ready":
		return runnerv1.RuntimeState_RUNTIME_STATE_READY, nil
	case "failed":
		return runnerv1.RuntimeState_RUNTIME_STATE_FAILED, nil
	case "retired":
		return runnerv1.RuntimeState_RUNTIME_STATE_RETIRED, nil
	default:
		return 0, fmt.Errorf("unknown runtime state %q", s)
	}
}

func volumeStateProto(s string) (runnerv1.VolumeState, error) {
	switch s {
	case "ready":
		return runnerv1.VolumeState_VOLUME_STATE_READY, nil
	case "failed":
		return runnerv1.VolumeState_VOLUME_STATE_FAILED, nil
	default:
		return 0, fmt.Errorf("unknown volume state %q", s)
	}
}

func newID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "report"
	}
	return hex.EncodeToString(b[:])
}
