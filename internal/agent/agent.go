// Package agent is the runner: it registers with the backend, follows its desired state
// through the watch feed, and converges the host toward it (level-triggered).
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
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
	cfg    *Config
	log    *slog.Logger
	client *client

	mu       sync.Mutex // serializes reconciles
	snap     *api.WatchResponse
	applied  atomic.Int64 // read by heartbeats without waiting for a reconcile
	state    *state
	reported map[string]api.CellStatus
	done     map[string]bool // releases already checked out, so a stale snapshot doesn't redo them
	// Last status sent per volume, so unchanged volumes aren't reported every pass.
	fileLocks       sync.Map
	reportedVolumes map[string]api.VolumeStatus
	// Builds running in this process: release → service.
	building map[string]string
	// What /metrics reports on, as of the last reconcile.
	metricsTargets atomic.Pointer[metricsTargets]
	// Object set IDs of the datasets /metrics reads IO from, by dataset. Reconcile only.
	objsetIDs map[string]uint64
	// repoUsage is repository disk per namespace, copied into heartbeats. Reconcile writes it.
	repoUsage map[string]api.RepoDisk
	logs      *logCapture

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
}

func New(cfg *Config, log *slog.Logger) *Agent {
	return &Agent{cfg: cfg, log: log, client: newClient(cfg.BackendURL), reported: map[string]api.CellStatus{}, done: map[string]bool{}, reportedVolumes: map[string]api.VolumeStatus{}, building: map[string]string{}}
}

func (a *Agent) Run(ctx context.Context) error {
	if err := requireResourceHiding(); err != nil {
		return err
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
	if a.cfg.GRPCTarget != "" {
		return a.runGRPC(ctx)
	}
	if err := a.ensureRegistered(ctx); err != nil {
		return err
	}
	for {
		if err := a.client.login(ctx); err == nil {
			break
		} else {
			a.log.Warn("login failed, retrying", "error", err)
		}
		if !sleep(ctx, 3*time.Second) {
			return ctx.Err()
		}
	}
	a.log.Info("logged in", "runner", a.client.creds.Name)

	go a.heartbeatLoop(ctx)
	go a.resyncLoop(ctx)
	go a.shellLoop(ctx)
	go a.fileLoop(ctx)
	return a.watchLoop(ctx)
}

// ensureRegistered turns the join token into credentials the first time the runner starts.
func (a *Agent) ensureRegistered(ctx context.Context) error {
	if b, err := os.ReadFile(a.cfg.CredentialsFile); err == nil {
		return json.Unmarshal(b, &a.client.creds)
	}
	if a.cfg.JoinToken == "" {
		return errors.New("no credentials yet and no join_token in the config")
	}
	osv, _ := run("uname", "-U")
	arch, _ := run("uname", "-p")
	mem, _ := run("sysctl", "-n", "hw.physmem")
	req := api.RegisterRequest{
		Token:          a.cfg.JoinToken,
		Name:           a.cfg.Name,
		MachineArch:    strings.TrimSpace(arch),
		OSVersion:      atoi(osv),
		CPUCount:       runtime.NumCPU(),
		MemoryBytes:    int64(atoi(mem)),
		PrivateAddress: a.cfg.PrivateAddress,
	}
	var res api.RegisterResponse
	if _, err := a.client.do(ctx, http.MethodPost, "/internal/runners/register", req, &res, false); err != nil {
		return fmt.Errorf("registering: %w", err)
	}
	a.client.creds = credentials{Name: res.Name, Secret: res.Secret}
	b, _ := json.Marshal(a.client.creds)
	if err := os.MkdirAll(filepath.Dir(a.cfg.CredentialsFile), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(a.cfg.CredentialsFile, b, 0o600); err != nil {
		return err
	}
	a.log.Info("registered", "runner", res.Name, "pool", res.PoolID)
	return nil
}

func (a *Agent) heartbeatLoop(ctx context.Context) {
	for {
		a.mu.Lock()
		usage := a.repoUsage
		a.mu.Unlock()
		if _, err := a.client.call(ctx, http.MethodPost, "/internal/heartbeat", api.Heartbeat{AppliedRevision: a.applied.Load(), RepoUsage: usage}, nil); err != nil && ctx.Err() == nil {
			a.log.Warn("heartbeat failed", "error", err)
		}
		if !sleep(ctx, heartbeatEvery) {
			return
		}
	}
}

// watchLoop long-polls the backend and reconciles every new revision.
func (a *Agent) watchLoop(ctx context.Context) error {
	var since int64
	for ctx.Err() == nil {
		var snap api.WatchResponse
		status, err := a.client.call(ctx, http.MethodGet, "/internal/watch?since="+strconv.FormatInt(since, 10), nil, &snap)
		if err != nil {
			if ctx.Err() == nil {
				a.log.Warn("watch failed", "error", err)
				sleep(ctx, 3*time.Second)
			}
			continue
		}
		if status == http.StatusNoContent {
			continue
		}
		// An empty or foreign answer must never be applied: an empty desired state
		// would mean "destroy every cell".
		if snap.Runner.ID == "" || snap.Revision <= 0 {
			a.log.Warn("ignoring an incomplete watch response", "status", status)
			sleep(ctx, 3*time.Second)
			continue
		}
		since = snap.Revision
		a.reconcile(ctx, &snap)
	}
	return ctx.Err()
}

// resyncLoop re-applies the last snapshot periodically, so drift (a crashed jail, an
// cell that became healthy) is noticed without waiting for a new revision.
func (a *Agent) resyncLoop(ctx context.Context) {
	for sleep(ctx, resyncEvery) {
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

	a.reconcileRuntimes(ctx, snap)
	a.reconcileQuotas(snap)
	a.reconcileReleases(ctx, snap)
	a.reconcileDrops(ctx, snap)
	a.reconcileVolumes(ctx, snap) // before cells, which mount them
	a.reconcileCells(ctx, snap)
	a.retireLegacyRepos(snap)
	a.measureRepoUsage(snap)
	a.saveMetricsTargets(snap)

	a.applied.Store(snap.Revision)
	if err := a.state.save(a.cfg.StateFile); err != nil {
		a.log.Error("saving state", "error", err)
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
