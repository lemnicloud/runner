package agent

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"angelcloud/backend/api"
	runnerv1 "angelcloud/backend/api/runner/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpccreds "google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"
)

func (a *Agent) runGRPC(ctx context.Context) error {
	a.pending = map[string]*runnerv1.StatusReport{}
	a.pendingKick = make(chan struct{}, 1)
	a.controlOut = make(chan *runnerv1.RunnerToBackend, 32)
	a.bootID = newID()
	a.journal = loadJournal(a.cfg.StateFile + ".journal")
	if err := a.ensureRegisteredGRPC(ctx); err != nil {
		return err
	}
	if a.cfg.StorageEndpoint != "" {
		if err := a.ensureToken(ctx); err != nil {
			return err
		}
		if err := a.startStorage(ctx); err != nil {
			return err
		}
	}
	go a.resyncLoop(ctx)
	return a.grpcLoop(ctx)
}

func (a *Agent) ensureRegisteredGRPC(ctx context.Context) error {
	if b, err := os.ReadFile(a.cfg.CredentialsFile); err == nil {
		return json.Unmarshal(b, &a.creds)
	}
	if a.cfg.JoinToken == "" {
		return errors.New("no credentials yet and no join_token in the config")
	}
	conn, err := a.dialGRPC()
	if err != nil {
		return err
	}
	defer conn.Close()
	osv, _ := run("uname", "-U")
	arch, _ := run("uname", "-p")
	mem, _ := run("sysctl", "-n", "hw.physmem")
	res, err := runnerv1.NewRunnerClient(conn).Enroll(ctx, &runnerv1.EnrollRequest{
		Token: a.cfg.JoinToken, Name: a.cfg.Name, MachineArch: strings.TrimSpace(arch),
		OsVersion: int32(atoi(osv)), CpuCount: int32(runtime.NumCPU()), MemoryBytes: int64(atoi(mem)),
		PrivateAddress: a.cfg.PrivateAddress,
	})
	if err != nil {
		return fmt.Errorf("registering: %w", err)
	}
	a.creds = credentials{Name: res.GetName(), Secret: res.GetSecret()}
	a.runnerID = res.GetRunnerId()
	if err := os.MkdirAll(filepath.Dir(a.cfg.CredentialsFile), 0o700); err != nil {
		return err
	}
	b, _ := json.Marshal(a.creds)
	if err := os.WriteFile(a.cfg.CredentialsFile, b, 0o600); err != nil {
		return err
	}
	a.log.Info("registered", "runner", res.GetName(), "pool", res.GetPoolId())
	return nil
}

func (a *Agent) grpcLoop(ctx context.Context) error {
	delay := time.Second
	for ctx.Err() == nil {
		start := time.Now()
		err := a.grpcSession(ctx)
		if ctx.Err() != nil {
			return nil
		}
		stable := time.Since(start) >= 30*time.Second
		a.logSessionEnd(err)
		if stable {
			delay = time.Second
		}
		jitter := time.Duration(rand.Int64N(int64(delay/3) + 1))
		if !sleep(ctx, delay+jitter) {
			return nil
		}
		if !stable && delay < 30*time.Second {
			delay *= 2
		}
	}
	return nil
}

func (a *Agent) logSessionEnd(err error) {
	st, ok := status.FromError(err)
	switch {
	case ok && st.Code() == codes.Unauthenticated:
		a.log.Error("runner authentication rejected", "error", err)
	case ok && st.Code() == codes.FailedPrecondition:
		a.log.Error("runner protocol rejected", "error", err)
	default:
		a.log.Warn("grpc session ended", "error", err)
	}
}

func (a *Agent) grpcSession(ctx context.Context) error {
	if err := a.ensureToken(ctx); err != nil {
		return err
	}
	deadline := a.tokenExp.Add(-time.Minute)
	if !deadline.After(time.Now()) {
		return errors.New("runner token is about to expire")
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	control, err := a.dialGRPC()
	if err != nil {
		return err
	}
	defer control.Close()
	data, err := a.dialGRPC()
	if err != nil {
		return err
	}
	defer data.Close()
	a.dataMu.Lock()
	a.data = runnerv1.NewRunnerClient(data)
	a.dataMu.Unlock()
	defer func() {
		a.dataMu.Lock()
		a.data = nil
		a.dataMu.Unlock()
		a.cancelFiles()
	}()

	stream, err := runnerv1.NewRunnerClient(control).Connect(ctx)
	if err != nil {
		return err
	}
	if err := stream.Send(&runnerv1.RunnerToBackend{Body: &runnerv1.RunnerToBackend_Hello{Hello: &runnerv1.Hello{
		ProtocolVersions: []uint32{1}, BootId: a.bootID, LastAppliedRevision: a.applied.Load(),
		Capabilities: []runnerv1.Capability{
			runnerv1.Capability_CAPABILITY_DESIRED_STATE,
			runnerv1.Capability_CAPABILITY_FILES,
			runnerv1.Capability_CAPABILITY_SHELL,
			runnerv1.Capability_CAPABILITY_GIT_PROBE,
			runnerv1.Capability_CAPABILITY_VOLUME_COPY,
			runnerv1.Capability_CAPABILITY_VOLUME_SNAPSHOTS,
			runnerv1.Capability_CAPABILITY_VOLUME_BACKUPS,
			runnerv1.Capability_CAPABILITY_VOLUME_BACKUPS_ZSTD,
			runnerv1.Capability_CAPABILITY_SERVICE_RPC,
			runnerv1.Capability_CAPABILITY_SERVICE_RPC_TABLES,
			runnerv1.Capability_CAPABILITY_SERVICE_RPC_SERVICES,
		},
	}}}); err != nil {
		return err
	}
	welcomeMsg, err := stream.Recv()
	if err != nil {
		return err
	}
	welcome := welcomeMsg.GetWelcome()
	if welcome == nil || welcome.GetProtocolVersion() != 1 {
		return status.Error(codes.FailedPrecondition, "protocol version 1 is required")
	}
	if !hasCapability(welcome.GetCapabilities(), runnerv1.Capability_CAPABILITY_DESIRED_STATE) {
		return status.Error(codes.FailedPrecondition, "backend does not offer desired state")
	}
	a.generation.Store(welcome.GetGeneration())
	if a.storage != nil {
		go a.storage.watch(ctx, control)
	}
	interval := time.Duration(welcome.GetHeartbeatIntervalSeconds()) * time.Second
	if interval <= 0 {
		interval = heartbeatEvery
	}

	errc := make(chan error, 2)
	go func() { errc <- a.controlWrite(ctx, stream, interval) }()
	go func() { errc <- a.controlRead(ctx, stream) }()
	err = <-errc
	cancel()
	<-errc
	return err
}

func (a *Agent) controlWrite(ctx context.Context, stream runnerv1.Runner_ConnectClient, interval time.Duration) error {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	// The queue may already hold a report from before this session attached.
	if err := a.flushReports(stream); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case msg := <-a.controlOut:
			if err := stream.Send(msg); err != nil {
				return err
			}
		case <-tick.C:
			if err := stream.Send(a.heartbeatMsg()); err != nil {
				return err
			}
		case <-a.pendingKick:
			if err := a.flushReports(stream); err != nil {
				return err
			}
		}
	}
}

func (a *Agent) flushReports(stream runnerv1.Runner_ConnectClient) error {
	for _, rep := range a.pendingReports() {
		if rep.GetSessionGeneration() == 0 {
			continue
		}
		if err := stream.Send(&runnerv1.RunnerToBackend{Body: &runnerv1.RunnerToBackend_StatusReport{StatusReport: rep}}); err != nil {
			return err
		}
	}
	return nil
}

func (a *Agent) heartbeatMsg() *runnerv1.RunnerToBackend {
	usage := a.loadRepoUsage() // never a.mu: a slow reconcile must not hold up heartbeats
	hb := &runnerv1.Heartbeat{AppliedRevision: a.applied.Load()}
	if usage != nil {
		hb.RepoUsage = &runnerv1.RepoUsage{ByNamespace: map[string]*runnerv1.RepoDisk{}}
		for ns, disk := range usage {
			hb.RepoUsage.ByNamespace[ns] = &runnerv1.RepoDisk{Used: disk.Used, Services: disk.Services, Datasets: disk.Datasets, VolumeRoot: disk.VolumeRoot, Caches: disk.Caches}
		}
	}
	return &runnerv1.RunnerToBackend{Body: &runnerv1.RunnerToBackend_Heartbeat{Heartbeat: hb}}
}

func (a *Agent) controlRead(ctx context.Context, stream runnerv1.Runner_ConnectClient) error {
	var parts snapAssembly
	queued := snapQueue{kick: make(chan struct{}, 1)}
	worker, stop := context.WithCancel(ctx)
	defer stop()
	go a.applySnapshots(worker, &queued)
	for {
		msg, err := stream.Recv()
		if err != nil {
			return err
		}
		switch {
		case msg.GetWelcome() != nil:
			return status.Error(codes.InvalidArgument, "welcome was already received")
		case msg.GetSnapshot() != nil:
			parts.reset()
			a.offerSnapshot(&queued, msg.GetSnapshot())
		case msg.GetSnapshotPart() != nil:
			snap, err := parts.add(msg.GetSnapshotPart())
			if err != nil {
				a.log.Warn("discarding snapshot parts", "error", err)
				continue
			}
			if snap != nil {
				a.offerSnapshot(&queued, snap)
			}
		case msg.GetReportAck() != nil:
			a.takeReportAck(msg.GetReportAck())
		case msg.GetFileOperation() != nil:
			go a.runGRPCFile(ctx, msg.GetFileOperation())
		case msg.GetOpenShell() != nil:
			go a.runGRPCShell(ctx, msg.GetOpenShell())
		case msg.GetServiceRpcRequest() != nil:
			go a.runServiceRPC(ctx, msg.GetServiceRpcRequest())
		case msg.GetGitProbe() != nil:
			go a.runGitProbe(ctx, msg.GetGitProbe())
		case msg.GetCancel() != nil:
			a.cancelFile(msg.GetCancel().GetRequestId())
		case msg.GetDrain() != nil:
			return errors.New("backend is draining")
		default:
			return status.Error(codes.InvalidArgument, "empty control message")
		}
	}
}

func (a *Agent) offerSnapshot(q *snapQueue, snap *runnerv1.Snapshot) {
	watch, err := snapshotFromProto(snap, a.runnerID)
	if err != nil {
		a.log.Warn("ignoring snapshot", "error", err)
		return
	}
	q.set(watch)
}

func (a *Agent) applySnapshots(ctx context.Context, q *snapQueue) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-q.kick:
			if snap := q.take(); snap != nil {
				a.reconcile(ctx, snap)
			}
		}
	}
}

type snapQueue struct {
	mu   sync.Mutex
	next *api.WatchResponse
	kick chan struct{}
}

func (q *snapQueue) set(snap *api.WatchResponse) {
	q.mu.Lock()
	q.next = snap
	q.mu.Unlock()
	select {
	case q.kick <- struct{}{}:
	default:
	}
}

func (q *snapQueue) take() *api.WatchResponse {
	q.mu.Lock()
	snap := q.next
	q.next = nil
	q.mu.Unlock()
	return snap
}

func (a *Agent) ensureToken(ctx context.Context) error {
	a.tokenMu.Lock()
	fresh := a.token != "" && time.Until(a.tokenExp) > time.Minute
	a.tokenMu.Unlock()
	if fresh {
		return nil
	}
	conn, err := a.dialGRPC()
	if err != nil {
		return err
	}
	defer conn.Close()
	res, err := runnerv1.NewRunnerClient(conn).Authenticate(ctx, &runnerv1.AuthenticateRequest{
		Name: a.creds.Name, Secret: a.creds.Secret,
	})
	if err != nil {
		return err
	}
	a.tokenMu.Lock()
	defer a.tokenMu.Unlock()
	a.token = res.GetAccessToken()
	a.tokenExp = time.Unix(res.GetExpiresUnix(), 0)
	if res.GetRunnerId() != "" {
		a.runnerID = res.GetRunnerId()
	}
	if a.token == "" || !a.tokenExp.After(time.Now()) {
		return errors.New("runner authentication returned no usable token")
	}
	return nil
}

func (a *Agent) dialGRPC() (*grpc.ClientConn, error) {
	if err := a.cfg.validateGRPC(); err != nil {
		return nil, err
	}
	opts, err := grpcDialOptions(a.cfg, &tokenCreds{a: a, secure: !a.cfg.GRPCPlaintext})
	if err != nil {
		return nil, err
	}
	return grpc.NewClient(a.cfg.GRPCTarget, opts...)
}

func grpcDialOptions(cfg *Config, creds grpccreds.PerRPCCredentials) ([]grpc.DialOption, error) {
	opts := []grpc.DialOption{
		grpc.WithPerRPCCredentials(creds),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: 30 * time.Second, Timeout: 10 * time.Second, PermitWithoutStream: true}),
	}
	if cfg.GRPCPlaintext {
		opts = append(opts, grpc.WithTransportCredentials(insecure.NewCredentials()))
		return opts, nil
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if cfg.GRPCCAFile != "" {
		b, err := os.ReadFile(cfg.GRPCCAFile)
		if err != nil {
			return nil, err
		}
		if !pool.AppendCertsFromPEM(b) {
			return nil, errors.New("grpc_ca_file has no certificates")
		}
	}
	tlsCfg := &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	if cfg.GRPCServerName != "" {
		tlsCfg.ServerName = cfg.GRPCServerName
	}
	opts = append(opts, grpc.WithTransportCredentials(grpccreds.NewTLS(tlsCfg)))
	return opts, nil
}

type tokenCreds struct {
	a      *Agent
	secure bool
}

func (c tokenCreds) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	c.a.tokenMu.Lock()
	token := c.a.token
	c.a.tokenMu.Unlock()
	if token == "" {
		return nil, nil
	}
	return map[string]string{"authorization": "Bearer " + token}, nil
}

func (c tokenCreds) RequireTransportSecurity() bool { return c.secure }

func hasCapability(list []runnerv1.Capability, want runnerv1.Capability) bool {
	for _, c := range list {
		if c == want {
			return true
		}
	}
	return false
}

func (a *Agent) sendControl(ctx context.Context, msg *runnerv1.RunnerToBackend) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case a.controlOut <- msg:
		return nil
	}
}

func (a *Agent) dataClient() runnerv1.RunnerClient {
	a.dataMu.Lock()
	defer a.dataMu.Unlock()
	return a.data
}
