// Package agent is the runner: it registers with the backend, follows its desired state
// through the watch feed, and converges the host toward it (level-triggered).
package agent

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"angelcloud/backend/api"
	runnerv1 "angelcloud/backend/api/runner/v1"
)

const (
	heartbeatEvery = 10 * time.Second
	resyncEvery    = 15 * time.Second
)

type Agent struct {
	backupOnce  sync.Once
	backupSlots chan struct{}
	backupWork  sync.Map // backup id -> *volumeBackupWork
	// exportCounters are each volume's export totals since start: volume id + destination -> *exportCounters.
	exportCounters sync.Map
	storage        *storageServer
	cfg            *Config
	log            *slog.Logger
	// The credentials registration returned.
	creds credentials

	mu       sync.Mutex // serializes reconciles
	snap     *api.WatchResponse
	applied  atomic.Int64 // read by heartbeats without waiting for a reconcile
	state    *state
	reported map[string]api.CellStatus
	done     map[string]bool // releases already checked out, so a stale snapshot doesn't redo them
	// Last status sent per volume, so unchanged volumes aren't reported every pass.
	fileLocks       sync.Map // volume id → *volumeRWLock
	mountpoints     sync.Map // volume dataset → last known mountpoint, checked on each open
	uploadLocksMu   sync.Mutex
	uploadLocks     map[string]*multipartLock
	reportedVolumes map[string]api.VolumeStatus
	// Checkouts and builds running in this process: release → service.
	building map[string]string
	// cacheOwners is the Git store a running checkout or build is using, by release id.
	// It stays after the release leaves the snapshot, so a sibling does not share the cache.
	cacheOwners map[string]string
	// Releases already told they are waiting on a shared build cache.
	cacheWaited map[string]bool
	// Limits checkouts running at once.
	checkoutSlots chan struct{}
	// One lock per Git object store (a service id): a checkout updates its refs, HEAD and
	// index, so a family's checkouts into a shared store take turns.
	gitStores sync.Map
	// Git stores currently being emptied and fetched again, by service id.
	gitResets sync.Map
	// gitResetNext is the next time a failed reset of one generation may try, by service id.
	gitResetNext sync.Map
	// gitResetTold is the generation this process has reported as fetched, by service id.
	gitResetTold sync.Map
	// cloneSnapsSwept is set once a reconcile finds no leftover @next snapshots.
	cloneSnapsSwept bool
	// runtimeBuildFailed is a runtime version this process already failed, and the
	// dataset to remove. A snapshot that still says building must not start it again.
	runtimeBuildFailed map[string]string
	// runtimeBuilding is the runtime version whose template build is running.
	// Reconcile starts at most one. The build itself does not hold a.mu.
	runtimeBuilding string
	// Volumes being filled with another volume's files, by id.
	volumeCopies sync.Map
	// What /metrics reports on, as of the last reconcile.
	metricsTargets atomic.Pointer[metricsTargets]
	// Object set IDs of the datasets /metrics reads IO from, by dataset. Reconcile only.
	objsetIDs map[string]uint64
	// repoUsage is repository disk per namespace, copied into heartbeats. Reconcile stores a
	// fresh map each pass; heartbeats load it without a.mu.
	repoUsage atomic.Pointer[map[string]api.RepoDisk]
	// Volume datasets already logged as unknown to the backend. Reconcile only.
	unknownVolumes map[string]bool
	logs           *logCapture
	// The namespaces' ZFS keys from the last snapshot. Only ever held in memory.
	namespaceKeys atomic.Pointer[map[string]string]
	// Serializes creating encryption roots: reconciles and checkouts both do.
	rootsMu sync.Mutex

	runnerID    string
	token       string
	tokenExp    time.Time
	tokenMu     sync.Mutex
	generation  atomic.Uint64
	pendingMu   sync.Mutex
	pending     map[string]*runnerv1.StatusReport
	pendingKick chan struct{}
	controlOut  chan *runnerv1.RunnerToBackend
	dataMu      sync.Mutex
	data        runnerv1.RunnerClient
	fileStops   sync.Map
	journal     *mutationJournal
	bootID      string

	// Cells whose jail is being removed in the background, by id. Guarded by a.mu.
	stopping map[string]bool
	// Limits jail removals running at once.
	stopSlots chan struct{}
	// Background stops started and not yet finished, so Run can wait for them.
	stops sync.WaitGroup
	// Asks resyncLoop for a reconcile with the latest snapshot now.
	reconcileKick chan struct{}
	// Places resource-view jails on host CPUs.
	cpus cpuPlacer
	// removeJailFunc replaces removeJail in tests.
	removeJailFunc func(id string, gen, index int) error
}

func New(cfg *Config, log *slog.Logger) *Agent {
	return &Agent{cfg: cfg, log: log, reported: map[string]api.CellStatus{}, done: map[string]bool{}, reportedVolumes: map[string]api.VolumeStatus{}, building: map[string]string{}, cacheOwners: map[string]string{}, cacheWaited: map[string]bool{}, checkoutSlots: make(chan struct{}, checkoutSlots), stopping: map[string]bool{}, stopSlots: make(chan struct{}, stopSlots), reconcileKick: make(chan struct{}, 1)}
}

func (a *Agent) Run(ctx context.Context) error {
	view, err := requireResourceHiding(a.cfg.ResourceView)
	if err != nil {
		return err
	}
	if a.cfg.ResourceView && !view {
		a.log.Warn("KKERNEL is not running: jails get neither the resource view nor resource hiding")
	}
	if a.cfg.IPv6 {
		if err := requireIPv6Forwarding(); err != nil {
			return err
		}
	}
	if a.cfg.GRPCTarget == "" {
		return errors.New("grpc_target is required")
	}
	st, err := loadState(a.cfg.StateFile)
	if err != nil {
		return err
	}
	a.state = st
	a.logs = newLogCapture(ctx, a.log)

	if err := a.serveMetrics(ctx); err != nil {
		return err
	}
	err = a.runGRPC(ctx)
	// A jail removal already under way finishes, so no half-removed jail is left behind.
	// Stops still waiting for a slot stay marked in the state and run after a restart.
	a.stops.Wait()
	return err
}

// resyncLoop re-applies the last snapshot periodically, so drift (a crashed jail, an
// cell that became healthy) is noticed without waiting for a new revision. A finished
// background stop asks for a pass at once through reconcileKick.
func (a *Agent) resyncLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(resyncEvery):
		case <-a.reconcileKick:
		}
		a.mu.Lock()
		snap := a.snap
		a.mu.Unlock()
		if snap != nil {
			a.reconcile(ctx, snap)
		}
	}
}

func (a *Agent) reconcile(ctx context.Context, snap *api.WatchResponse) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.snap = snap
	a.logs.configure(victoriaLogsURL(snap.Config))

	a.reconcileNamespaceKeys(snap) // before anything that touches a namespace's data
	a.reconcileRuntimes(ctx, snap)
	a.reconcileQuotas(snap)
	a.reconcileGitResets(ctx, snap) // before checkouts, which fetch the same store
	a.reconcileBuildCaches(snap)    // before checkouts, so a full quota can still be freed
	a.reconcileReleases(ctx, snap)
	a.reconcileDrops(ctx, snap)
	a.reconcileServiceDrops(snap)
	a.reconcileNamespaceDrops(snap)
	a.reconcileVolumes(ctx, snap) // before cells, which mount them
	a.reconcileCells(ctx, snap)
	a.measureRepoUsage(snap)
	a.noteUnknownVolumes(snap)
	a.saveMetricsTargets(snap)

	a.applied.Store(snap.Revision)
	if err := a.state.save(a.cfg.StateFile); err != nil {
		a.log.Error("saving state", "error", err)
	}
}

// requestReconcile asks for another pass with the latest snapshot. It never blocks.
func (a *Agent) requestReconcile() {
	select {
	case a.reconcileKick <- struct{}{}:
	default:
	}
}

func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

func atoi(s string) int {
	n, _ := strconv.Atoi(strings.TrimSpace(s))
	return n
}
