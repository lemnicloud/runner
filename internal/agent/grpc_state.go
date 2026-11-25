package agent

import (
	"encoding/json"
	"errors"
	"fmt"

	"angelcloud/backend/api"
	runnerv1 "angelcloud/backend/api/runner/v1"
	"google.golang.org/protobuf/proto"
)

const snapshotPartMax = 256

// snapshotFromProto converts one complete snapshot. Unknown states and an empty
// identity are rejected so the runner keeps the last valid snapshot.
func snapshotFromProto(s *runnerv1.Snapshot, runnerID string) (*api.WatchResponse, error) {
	if s == nil || s.GetRevision() <= 0 || s.GetRunner().GetId() == "" {
		return nil, errors.New("incomplete snapshot")
	}
	if runnerID != "" && s.GetRunner().GetId() != runnerID {
		return nil, errors.New("snapshot is for a different runner")
	}
	out := &api.WatchResponse{
		Revision: s.GetRevision(),
		Runner: api.Runner{
			ID: s.GetRunner().GetId(), Name: s.GetRunner().GetName(),
			PoolID: s.GetRunner().GetPoolId(), JailSubnet: s.GetRunner().GetJailSubnet(),
		},
		Config: map[string]json.RawMessage{},
	}
	for k, v := range s.GetConfig() {
		out.Config[k] = append(json.RawMessage(nil), v...)
	}
	for _, rt := range s.GetRuntimes() {
		row, err := runtimeFromProto(rt)
		if err != nil {
			return nil, err
		}
		out.Runtimes = append(out.Runtimes, row)
	}
	for _, rel := range s.GetReleases() {
		row, err := releaseFromProto(rel)
		if err != nil {
			return nil, err
		}
		out.Releases = append(out.Releases, row)
	}
	for _, cell := range s.GetCells() {
		row, err := cellFromProto(cell)
		if err != nil {
			return nil, err
		}
		out.Cells = append(out.Cells, row)
	}
	for _, n := range s.GetNetworks() {
		row := api.NetworkDNS{ID: n.GetId(), Name: n.GetName(), Records: map[string][]string{}}
		for name, addrs := range n.GetRecords() {
			if addrs == nil {
				continue
			}
			row.Records[name] = append([]string(nil), addrs.GetAddresses()...)
		}
		out.Networks = append(out.Networks, row)
	}
	for _, v := range s.GetVolumes() {
		out.Volumes = append(out.Volumes, api.Volume{
			ID: v.GetId(), NamespaceID: v.GetNamespaceId(), SizeMB: int(v.GetSizeMb()),
			ServiceID: v.GetServiceId(), DesiredState: v.GetDesiredState(), S3: v.GetS3(), Public: v.GetPublic(),
			CopyFrom: v.GetCopyFromVolumeId(), RestoreSnapshot: v.GetRestoreSnapshotId(), Snapshots: volumeSnapshotsFromProto(v.GetSnapshots()),
		})
	}
	for _, q := range s.GetQuotas() {
		row := api.NamespaceQuota{NamespaceID: q.GetNamespaceId()}
		if q.Bytes != nil {
			b := q.GetBytes()
			row.Bytes = &b
		}
		row.BuildSeconds, row.BuildBytes = q.BuildSeconds, q.BuildBytes
		out.Quotas = append(out.Quotas, row)
	}
	for _, r := range s.GetRepos() {
		out.Repos = append(out.Repos, api.Repo{
			NamespaceID: r.GetNamespaceId(), ServiceID: r.GetServiceId(), TreeID: r.GetTreeId(), Application: r.GetApplication(),
			GitStore: r.GetGitStoreServiceId(), GitGeneration: r.GetGitGeneration(), RepoURL: r.GetRepoUrl(),
			GitUsername: r.GetGitUsername(), GitPassword: r.GetGitPassword(), GitSSHKey: r.GetGitSshKey(),
			FetchRefs: append([]string(nil), r.GetFetchRefs()...), BuildCacheGeneration: r.GetBuildCacheGeneration(),
		})
	}
	for _, d := range s.GetDrops() {
		out.Drops = append(out.Drops, api.RepoDrop{ID: d.GetId(), NamespaceID: d.GetNamespaceId(), ServiceID: d.GetServiceId()})
	}
	for _, d := range s.GetServiceDrops() {
		out.ServiceDrops = append(out.ServiceDrops, api.ServiceDrop{NamespaceID: d.GetNamespaceId(), ServiceID: d.GetServiceId()})
	}
	out.NamespaceDrops = append(out.NamespaceDrops, s.GetNamespaceDrops()...)
	for _, k := range s.GetNamespaceKeys() {
		out.NamespaceKeys = append(out.NamespaceKeys, api.NamespaceKey{NamespaceID: k.GetNamespaceId(), ZFSKey: k.GetZfsKey()})
	}
	return out, nil
}

func runtimeFromProto(rt *runnerv1.RuntimeVersion) (api.RuntimeVersion, error) {
	status, err := runtimeState(rt.GetStatus())
	if err != nil {
		return api.RuntimeVersion{}, fmt.Errorf("runtime %s: %w", rt.GetId(), err)
	}
	return api.RuntimeVersion{
		ID: rt.GetId(), Runtime: rt.GetRuntime(), Version: int(rt.GetVersion()), Status: status,
		DefinitionHash: rt.GetDefinitionHash(), Snapshot: rt.GetSnapshot(), BuiltBy: rt.GetBuiltBy(),
		FreeBSDRelease: rt.GetFreebsdRelease(), HasParent: rt.GetHasParent(), ParentVersion: rt.GetParentVersion(),
		RPC: rt.GetRpc(), ParentSnapshot: rt.GetParentSnapshot(), ServiceUser: rt.GetServiceUser(),
		BasePackages:  append(json.RawMessage(nil), rt.GetBasePackagesJson()...),
		Packages:      append(json.RawMessage(nil), rt.GetPackagesJson()...),
		Files:         append(json.RawMessage(nil), rt.GetFilesJson()...),
		SetupCommands: append(json.RawMessage(nil), rt.GetSetupCommandsJson()...),
		SmokeTests:    append(json.RawMessage(nil), rt.GetSmokeTestsJson()...),
	}, nil
}

func releaseFromProto(rel *runnerv1.Release) (api.Release, error) {
	status, err := releaseState(rel.GetStatus())
	if err != nil {
		return api.Release{}, fmt.Errorf("release %s: %w", rel.GetId(), err)
	}
	return api.Release{
		ID: rel.GetId(), ServiceID: rel.GetServiceId(), ServiceName: rel.GetServiceName(),
		NamespaceID: rel.GetNamespaceId(), LogAccountID: int(rel.GetLogAccountId()),
		RepoURL: rel.GetRepoUrl(), Ref: rel.GetRef(), Commit: rel.GetCommit(), SourceFilename: rel.GetSourceFilename(),
		SourceCode: rel.GetSourceCode(), Status: status, KeepPaths: append([]string(nil), rel.GetKeepPaths()...),
		BuildScript: rel.GetBuildScript(), RootDir: rel.GetRootDir(), RuntimeVersion: rel.GetRuntimeVersionId(),
		BuildEnv: copyStrings(rel.GetBuildEnv()), BuildResources: append(json.RawMessage(nil), rel.GetBuildResourcesJson()...),
		CloneFrom:   rel.GetCloneFrom(),
		GitUsername: rel.GetGitUsername(), GitPassword: rel.GetGitPassword(), GitSSHKey: rel.GetGitSshKey(),
		GitStore: rel.GetGitStoreServiceId(), WatchRefs: append([]string(nil), rel.GetWatchRefs()...),
		BuildCacheGeneration: rel.GetBuildCacheGeneration(),
		Compiled:             rel.GetCompiled(), TargetBinary: rel.GetTargetBinary(),
		ReuseCommit: rel.GetReuseCommit(), ReuseTree: rel.GetReuseTree(),
	}, nil
}

func cellFromProto(cell *runnerv1.Cell) (api.Cell, error) {
	desired, err := cellState(cell.GetDesiredState())
	if err != nil {
		return api.Cell{}, fmt.Errorf("cell %s: %w", cell.GetId(), err)
	}
	out := api.Cell{
		ID: cell.GetId(), ServiceID: cell.GetServiceId(), ServiceName: cell.GetServiceName(),
		NamespaceID: cell.GetNamespaceId(), LogAccountID: int(cell.GetLogAccountId()), Slot: int(cell.GetSlot()),
		DesiredState: desired, ReleaseID: cell.GetReleaseId(), TreeID: cell.GetTreeId(), CommitSHA: cell.GetCommitSha(),
		RuntimeVersion: cell.GetRuntimeVersionId(), RootDir: cell.GetRootDir(), Entrypoint: cell.GetEntrypoint(),
		Port:            int(cell.GetPort()),
		PlacedResources: append(json.RawMessage(nil), cell.GetPlacedResourcesJson()...),
		Application:     cell.GetApplication(), Env: copyStrings(cell.GetEnv()),
	}
	for _, port := range cell.GetAdditionalPorts() {
		if port < 1 || port > 65535 {
			return api.Cell{}, fmt.Errorf("cell %s additional port out of range", cell.GetId())
		}
		out.AdditionalPorts = append(out.AdditionalPorts, int(port))
	}
	for _, v := range cell.GetVolumes() {
		out.Volumes = append(out.Volumes, api.CellVolume{ID: v.GetId(), NamespaceID: v.GetNamespaceId(), Path: v.GetPath()})
	}
	if n := cell.GetNetwork(); n != nil {
		out.Network = &api.CellNetwork{
			ID: n.GetId(), Name: n.GetName(), VXLANID: int(n.GetVxlanId()), Bits: int(n.GetBits()), Address: n.GetAddress(),
		}
	}
	return out, nil
}

func cellState(s runnerv1.CellState) (string, error) {
	switch s {
	case runnerv1.CellState_CELL_STATE_PENDING:
		return "pending", nil
	case runnerv1.CellState_CELL_STATE_STARTING:
		return "starting", nil
	case runnerv1.CellState_CELL_STATE_RUNNING:
		return "running", nil
	case runnerv1.CellState_CELL_STATE_STOPPING:
		return "stopping", nil
	case runnerv1.CellState_CELL_STATE_STOPPED:
		return "stopped", nil
	case runnerv1.CellState_CELL_STATE_FAILED:
		return "failed", nil
	default:
		return "", errors.New("unknown cell state")
	}
}

func releaseState(s runnerv1.ReleaseState) (string, error) {
	switch s {
	case runnerv1.ReleaseState_RELEASE_STATE_QUEUED:
		return "queued", nil
	case runnerv1.ReleaseState_RELEASE_STATE_CHECKING_OUT:
		return "checking_out", nil
	case runnerv1.ReleaseState_RELEASE_STATE_BUILDING:
		return "building", nil
	case runnerv1.ReleaseState_RELEASE_STATE_READY:
		return "ready", nil
	case runnerv1.ReleaseState_RELEASE_STATE_FAILED:
		return "failed", nil
	default:
		return "", errors.New("unknown release state")
	}
}

func runtimeState(s runnerv1.RuntimeState) (string, error) {
	switch s {
	case runnerv1.RuntimeState_RUNTIME_STATE_QUEUED:
		return "queued", nil
	case runnerv1.RuntimeState_RUNTIME_STATE_BUILDING:
		return "building", nil
	case runnerv1.RuntimeState_RUNTIME_STATE_READY:
		return "ready", nil
	case runnerv1.RuntimeState_RUNTIME_STATE_FAILED:
		return "failed", nil
	case runnerv1.RuntimeState_RUNTIME_STATE_RETIRED:
		return "retired", nil
	default:
		return "", errors.New("unknown runtime state")
	}
}

func copyStrings(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// snapAssembly collects snapshot parts. A new id discards the previous part set.
// The caller drops the assembly when the stream ends.
type snapAssembly struct {
	id    string
	rev   int64
	count uint32
	parts [][]byte
	got   int
}

func (a *snapAssembly) add(p *runnerv1.SnapshotPart) (*runnerv1.Snapshot, error) {
	if p == nil || p.GetCount() == 0 || p.GetCount() > snapshotPartMax || p.GetIndex() >= p.GetCount() {
		a.reset()
		return nil, errors.New("invalid snapshot part")
	}
	if a.id != p.GetSnapshotId() || a.count != p.GetCount() || a.rev != p.GetRevision() {
		a.id = p.GetSnapshotId()
		a.rev = p.GetRevision()
		a.count = p.GetCount()
		a.parts = make([][]byte, p.GetCount())
		a.got = 0
	}
	if a.parts[p.GetIndex()] == nil {
		a.parts[p.GetIndex()] = append([]byte(nil), p.GetPayload()...)
		a.got++
	}
	if a.got < int(a.count) {
		return nil, nil
	}
	var buf []byte
	for _, part := range a.parts {
		buf = append(buf, part...)
	}
	snap := &runnerv1.Snapshot{}
	if err := proto.Unmarshal(buf, snap); err != nil {
		a.reset()
		return nil, err
	}
	a.reset()
	return snap, nil
}

func (a *snapAssembly) reset() {
	*a = snapAssembly{}
}

func volumeSnapshotsFromProto(snapshots []*runnerv1.VolumeSnapshot) []api.VolumeSnapshot {
	var out []api.VolumeSnapshot
	for _, s := range snapshots {
		out = append(out, api.VolumeSnapshot{ID: s.GetId(), DesiredState: s.GetDesiredState(), Status: s.GetStatus(), Backup: api.VolumeBackupFromProto(s.GetBackup())})
	}
	return out
}
