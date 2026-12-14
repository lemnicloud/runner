package agent

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"angelcloud/backend/api"
	storagev1 "angelcloud/backend/api/storage/v1"
	"angelcloud/backend/s3auth"
	"google.golang.org/grpc"
	grpccreds "google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
)

type storagePublicationKey struct{}

type storagePolicy struct {
	state    *storagev1.PolicyState
	deadline time.Time
}
type storageServer struct {
	storagev1.UnimplementedStorageServer
	a        *Agent
	instance string
	latest   atomic.Pointer[storagePolicy]
	slots    chan struct{}
	counters sync.Map
	prepare  func(context.Context, api.FileOffer, volumeLock) (*volumeFS, func(), error)
	execute  func(context.Context, api.FileOffer, io.Reader) (api.FileResponse, error)
}

func (a *Agent) startStorage(ctx context.Context) error {
	if a.cfg.StorageEndpoint == "" {
		return nil
	}
	endpoint := a.cfg.StorageEndpoint
	if !strings.Contains(endpoint, "://") {
		endpoint = "http://" + endpoint
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https") {
		return errors.New("invalid storage endpoint")
	}
	host, _, err := net.SplitHostPort(u.Host)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if ip == nil || (!ip.IsPrivate() && !ip.IsLoopback()) || !ip.Equal(net.ParseIP(a.cfg.PrivateAddress)) {
		return errors.New("storage endpoint must match registered private address")
	}
	opts := []grpc.ServerOption{grpc.MaxRecvMsgSize(s3auth.ControlMax + 131072), grpc.MaxSendMsgSize(s3auth.ControlMax + 131072), grpc.MaxConcurrentStreams(128)}
	if u.Scheme == "https" {
		cert, err := tls.LoadX509KeyPair(a.cfg.StorageCert, a.cfg.StorageKey)
		if err != nil {
			return err
		}
		opts = append(opts, grpc.Creds(grpccreds.NewTLS(&tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})))
	} else if a.cfg.StorageCert != "" || a.cfg.StorageKey != "" {
		return errors.New("storage TLS files require https endpoint")
	}
	listener, err := net.Listen("tcp", u.Host)
	if err != nil {
		return err
	}
	srv := &storageServer{a: a, instance: newStorageID(), slots: make(chan struct{}, 64), prepare: a.prepareVolume, execute: a.executeFile}
	a.storage = srv
	gs := grpc.NewServer(opts...)
	storagev1.RegisterStorageServer(gs, srv)
	go func() { <-ctx.Done(); gs.Stop() }()
	go func() {
		if err := gs.Serve(listener); err != nil && ctx.Err() == nil {
			a.log.Error("storage listener stopped")
		}
	}()
	return nil
}
func (s *storageServer) watch(ctx context.Context, conn *grpc.ClientConn) {
	for ctx.Err() == nil {
		err := s.policySession(ctx, storagev1.NewStorageControlClient(conn))
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			s.a.log.Warn("storage policy connection unavailable")
		}
		if !sleep(ctx, time.Second) {
			return
		}
	}
}
func (s *storageServer) policySession(ctx context.Context, client storagev1.StorageControlClient) error {
	stream, err := client.Watch(ctx, grpc.MaxCallRecvMsgSize(32<<20))
	if err != nil {
		return err
	}
	ack := &storagev1.PolicyAck{Endpoint: s.a.cfg.StorageEndpoint, InstanceId: s.instance, ProtocolVersion: 1}
	if err = stream.Send(ack); err != nil {
		return err
	}
	session := ""
	last := ""
	for {
		p, err := stream.Recv()
		if err != nil {
			return err
		}
		if p.ProtocolVersion != 1 || p.RunnerId != s.a.runnerID || p.InstanceId != s.instance || len(p.Revision) != 64 || p.SessionId == "" {
			return errors.New("invalid storage policy")
		}
		if session != "" && p.SessionId != session {
			return errors.New("storage session changed")
		}
		session = p.SessionId
		// Hash excludes the lease and revision; a lease cannot bless different policy bytes.
		copy := proto.Clone(p).(*storagev1.PolicyState)
		copy.ExpiresUnixMs = 0
		copy.Revision = ""
		if storageRevision(copy) != p.Revision {
			return errors.New("storage policy digest mismatch")
		}
		deadline := time.Time{}
		if p.ExpiresUnixMs != 0 {
			remaining := time.Until(time.UnixMilli(p.ExpiresUnixMs))
			if remaining <= 0 || remaining > 65*time.Second {
				return errors.New("invalid storage policy expiry")
			}
			deadline = time.Now().Add(remaining)
		}
		current := s.latest.Load()
		if current != nil && current.state.SessionId == session && current.state.Revision == p.Revision && p.ExpiresUnixMs < current.state.ExpiresUnixMs {
			return errors.New("storage lease moved backwards")
		}
		s.latest.Store(&storagePolicy{state: p, deadline: deadline})
		s.counters.Range(func(key, _ any) bool {
			present := false
			for _, bucket := range p.Buckets {
				if bucket.Id == key {
					present = true
					break
				}
			}
			if !present {
				s.counters.Delete(key)
			}
			return true
		})
		if last != p.Revision && s.a.applied.Load() > 0 {
			last = p.Revision
			ack.AppliedRevision = last
			if err = stream.Send(ack); err != nil {
				return err
			}
		}
	}
}
func (s *storageServer) Execute(stream grpc.BidiStreamingServer[storagev1.StorageRequest, storagev1.StorageResponse]) error {
	ctx, cancel := withIdleDeadline(stream.Context(), time.Now().Add(api.FileIdle), api.FileIdle)
	defer cancel()
	stream = &storageIdleStream{BidiStreamingServer: stream, ctx: ctx}
	fail := func(status int, code string) error {
		return stream.Send(&storagev1.StorageResponse{Body: &storagev1.StorageResponse_Result{Result: &storagev1.Result{Status: int32(status), Code: code, Message: code}}})
	}
	// Authenticate before accepting potentially large control XML or waiting for a body.
	if _, status, code := s.edgePolicy(ctx); status != 0 {
		return fail(status, code)
	}
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	default:
		return fail(503, "SlowDown")
	}
	receive := storageReceiver(ctx, stream)
	first, err := receive()
	if err != nil {
		return err
	}
	b := first.GetBegin()
	if b == nil || b.ProtocolVersion != 1 || b.RunnerId != s.a.runnerID || b.InstanceId != s.instance {
		return fail(503, "ServiceUnavailable")
	}
	// The peer may have waited before sending Begin; never admit from an expired lease.
	policy, status, code := s.edgePolicy(ctx)
	if status != 0 {
		return fail(status, code)
	}
	req, err := s3auth.Request(b.Request)
	if err != nil {
		return fail(400, "InvalidRequest")
	}
	plan, err := s3auth.Parse(req, policy.state.StorageDomain, b.ControlXml)
	if err != nil {
		return fail(400, "InvalidRequest")
	}
	copySource := b.Operation == storagev1.Operation_OP_COPY_SOURCE
	if plan.Operation != b.Operation && !(copySource && (plan.Operation == storagev1.Operation_OP_COPY || plan.Operation == storagev1.Operation_OP_PART_COPY)) {
		return fail(400, "InvalidRequest")
	}
	bucket := findStorageBucket(policy.state, plan.Namespace, plan.Bucket)
	if bucket == nil {
		return fail(404, "NoSuchBucket")
	}
	admittedAt := time.Now().UTC()
	actor, code := authorizeStorage(policy.state, req, plan, bucket, admittedAt)
	if code != "" {
		return fail(403, code)
	}
	target := bucket
	if copySource {
		target = findStorageBucket(policy.state, plan.Namespace, plan.SourceBucket)
		if target == nil {
			return fail(404, "NoSuchBucket")
		}
		plan.File.Op = "download"
		plan.File.Path = plan.SourceKey
		plan.Action = ""
	}
	if target.RunnerId != s.a.runnerID || target.InstanceId != s.instance {
		return fail(503, "ServiceUnavailable")
	}
	if (!bucket.Writable || (copySource && !target.Writable)) && !s3auth.AllowedWhileRestricted(plan.File.Op) {
		return fail(403, "AccessDenied")
	}
	offer := api.FileOffer{ID: newStorageID(), Namespace: target.NamespaceId, Volume: target.Id, Request: plan.File}
	// Copy operations resolve IDs from policy, never from client addresses or IDs.
	if plan.SourceBucket != "" && !copySource {
		source := findStorageBucket(policy.state, plan.Namespace, plan.SourceBucket)
		if source == nil {
			return fail(404, "NoSuchBucket")
		}
		if !source.Writable {
			return fail(403, "AccessDenied")
		}
		if source.RunnerId == s.a.runnerID {
			if source.Id != target.Id {
				offer.Request.DestinationVolume = source.Id
			}
		} else {
			if plan.Operation == storagev1.Operation_OP_COPY {
				offer.Request = api.FileRequest{Op: "upload", Path: plan.Key, Replace: true, Parents: true}
			} else {
				offer.Request = api.FileRequest{Op: "part", Path: plan.Key, UploadID: plan.File.UploadID, PartNumber: plan.File.PartNumber}
			}
		}
	}
	if plan.Operation == storagev1.Operation_OP_PUT && plan.Key == "" {
		if req.URL.RawQuery != "" {
			return fail(501, "NotImplemented")
		}
		return fail(409, "BucketAlreadyOwnedByYou")
	}
	if strings.HasPrefix(req.Header.Get("X-Amz-Content-Sha256"), "STREAMING-AWS4-HMAC-SHA256-PAYLOAD") {
		return fail(400, "InvalidRequest")
	}
	for _, path := range append([]string{offer.Request.Path, offer.Request.Destination}, offer.Request.Paths...) {
		if _, err := cleanFilePath(path); err != nil {
			return fail(400, "InvalidRequest")
		}
	}
	ready := &storagev1.Admission{RequestId: offer.ID, NamespaceId: target.NamespaceId, VolumeId: target.Id, VolumeName: target.Name, AccessKeyId: actor, Action: plan.Action, Key: plan.Key, LogsAccountId: target.LogsAccountId}
	if err = stream.Send(&storagev1.StorageResponse{Body: &storagev1.StorageResponse_Ready{Ready: ready}}); err != nil {
		return err
	}
	if !s3auth.ReadOnly(plan.Operation) && !copySource {
		confirm, err := receive()
		if err != nil {
			return err
		}
		if !confirm.GetExecute() {
			return fail(400, "InvalidRequest")
		}
		// Recheck applied revocation, retaining the original admission time for signature expiry.
		if current := s.latest.Load(); current == nil {
			return fail(503, "ServiceUnavailable")
		} else if _, code := authorizeStorage(current.state, req, plan, findStorageBucket(current.state, plan.Namespace, plan.Bucket), admittedAt); code != "" {
			return fail(403, code)
		}
	}
	if plan.Operation == storagev1.Operation_OP_HEAD && plan.Key == "" {
		return sendStorageResult(stream, api.FileResponse{Status: 200})
	}
	if plan.Operation == storagev1.Operation_OP_GET || copySource {
		return s.download(ctx, stream, offer, plan, !copySource, req.Header)
	}
	var body io.Reader
	if offer.Request.Op == "upload" || offer.Request.Op == "part" {
		raw := &storageBody{recv: receive}
		if plan.SourceBucket != "" {
			body = raw
		} else {
			body = &storageDecoded{decoded: s3auth.DecodeBody(raw, req.Header), raw: raw}
		}
	}
	if body != nil && plan.SourceBucket == "" {
		body = &storageCountingReader{Reader: body, counter: &s.counter(target).receive}
	}
	ctx = context.WithValue(ctx, storagePublicationKey{}, func() error {
		current := s.latest.Load()
		if current == nil {
			return failFile(503, "Storage policy unavailable.")
		}
		destination := findStorageBucket(current.state, plan.Namespace, plan.Bucket)
		if destination == nil || destination.RunnerId != s.a.runnerID || destination.InstanceId != s.instance || (!destination.Writable && !s3auth.AllowedWhileRestricted(offer.Request.Op)) {
			return failFile(403, "Storage authority changed.")
		}
		if _, code := authorizeStorage(current.state, req, plan, destination, admittedAt); code != "" {
			return failFile(403, "Storage authority changed.")
		}
		return nil
	})
	resp, err := s.execute(ctx, offer, body)
	if err != nil {
		if errors.Is(err, s3auth.ErrContentHash) {
			return fail(400, "XAmzContentSHA256Mismatch")
		}
		if errors.Is(err, s3auth.ErrChecksum) {
			return fail(400, "BadDigest")
		}
		var multipart *multipartError
		if errors.As(err, &multipart) {
			return fail(fileResult(err).Status, multipart.code)
		}
		resp = fileResult(err)
	}
	if plan.Operation == storagev1.Operation_OP_HEAD && resp.Content != "file" && resp.Status < 400 {
		resp.Status = 404
	}
	if plan.Operation == storagev1.Operation_OP_HEAD && resp.Status == 200 {
		resp.Status = readCondition(req.Header, resp.ETag, resp.Modified)
	}
	if resp.Status == 0 {
		resp.Status = 200
	}
	return sendStorageResult(stream, resp)
}
func (s *storageServer) edgePolicy(ctx context.Context) (*storagePolicy, int, string) {
	policy := s.latest.Load()
	if policy == nil || !time.Now().Before(policy.deadline) {
		return nil, 503, "ServiceUnavailable"
	}
	md, _ := metadata.FromIncomingContext(ctx)
	edge := firstMetadata(md, "x-edge-id")
	token := strings.TrimPrefix(firstMetadata(md, "authorization"), "Bearer ")
	for _, allowed := range policy.state.Edges {
		if allowed.EdgeId == edge && len(token) >= 32 && subtle.ConstantTimeCompare([]byte(token), []byte(allowed.Token)) == 1 {
			return policy, 0, ""
		}
	}
	return nil, 403, "AccessDenied"
}
func authorizeStorage(p *storagev1.PolicyState, r *http.Request, plan s3auth.Plan, b *storagev1.Bucket, admittedAt time.Time) (string, string) {
	if b == nil {
		return "", "NoSuchBucket"
	}
	id, supplied, parsed := s3auth.AccessKey(r)
	if supplied {
		if !parsed {
			return "", "SignatureDoesNotMatch"
		}
		for _, key := range p.Credentials {
			if key.AccessKeyId == id && key.NamespaceId == b.NamespaceId {
				if s3auth.Verify(r, key.Secret, admittedAt) {
					return id, ""
				}
				break
			}
		}
		return "", "SignatureDoesNotMatch"
	}
	if s3auth.Anonymous(r, plan, b.Public) {
		return "", ""
	}
	return "", "AccessDenied"
}
func findStorageBucket(p *storagev1.PolicyState, ns, name string) *storagev1.Bucket {
	for _, b := range p.Buckets {
		if b.NamespaceSlug == ns && b.Name == name {
			return b
		}
	}
	return nil
}
func firstMetadata(md metadata.MD, k string) string {
	v := md.Get(k)
	if len(v) != 1 {
		return ""
	}
	return v[0]
}
func storageReceiver(ctx context.Context, stream grpc.BidiStreamingServer[storagev1.StorageRequest, storagev1.StorageResponse]) func() (*storagev1.StorageRequest, error) {
	type item struct {
		m   *storagev1.StorageRequest
		err error
	}
	ch := make(chan item)
	go func() {
		for {
			m, e := stream.Recv()
			select {
			case ch <- item{m, e}:
			case <-ctx.Done():
				return
			}
			if e != nil {
				return
			}
		}
	}()
	return func() (*storagev1.StorageRequest, error) {
		select {
		case v := <-ch:
			touchIdle(ctx)
			return v.m, v.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

type storageBody struct {
	recv    func() (*storagev1.StorageRequest, error)
	pending []byte
	ended   bool
}

func (r *storageBody) Read(p []byte) (int, error) {
	for len(r.pending) == 0 {
		if r.ended {
			return 0, io.EOF
		}
		m, e := r.recv()
		if e != nil {
			if e == io.EOF {
				e = io.ErrUnexpectedEOF
			}
			return 0, e
		}
		if m.GetEnd() {
			r.ended = true
			return 0, io.EOF
		}
		if _, ok := m.Body.(*storagev1.StorageRequest_Data); !ok || len(m.GetData()) > api.FileChunk {
			return 0, errors.New("invalid data frame")
		}
		r.pending = m.GetData()
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}

type storageDecoded struct {
	decoded io.Reader
	raw     *storageBody
}

func (r *storageDecoded) Read(p []byte) (int, error) {
	n, e := r.decoded.Read(p)
	if e == io.EOF && !r.raw.ended {
		var extra [1]byte
		count, end := r.raw.Read(extra[:])
		if count != 0 || end != io.EOF {
			return n, io.ErrUnexpectedEOF
		}
	}
	return n, e
}
func (s *storageServer) download(ctx context.Context, stream grpc.BidiStreamingServer[storagev1.StorageRequest, storagev1.StorageResponse], offer api.FileOffer, plan s3auth.Plan, count bool, headers http.Header) error {
	fs, release, err := s.prepare(ctx, offer, lockShared)
	if err != nil {
		return sendStorageResult(stream, fileResult(err))
	}
	defer release()
	if plan.Suffix > 0 {
		stat, err := fs.stat(offer.Request.Path)
		if err != nil {
			return sendStorageResult(stream, fileResult(err))
		}
		offer.Request.Offset = max(stat.Size-plan.Suffix, 0)
		offer.Request.Length = stat.Size - offer.Request.Offset
	}
	file, err := fs.openRange(offer.Request)
	if err != nil {
		return sendStorageResult(stream, fileResult(err))
	}
	defer file.Close()
	st, err := file.Stat()
	if err != nil {
		return sendStorageResult(stream, fileResult(err))
	}
	total := st.Size()
	counter := s.counter(findStorageBucket(s.latest.Load().state, plan.Namespace, plan.Bucket))
	etag, _ := fs.etagForOpen(offer.Request.Path, file)
	if plan.Operation == storagev1.Operation_OP_GET {
		if status := readCondition(headers, etag, st.ModTime()); status != 200 {
			return sendStorageResult(stream, api.FileResponse{Status: status, ETag: etag, Modified: st.ModTime()})
		}
	}
	if plan.Range && (total == 0 || offer.Request.Offset >= total) {
		return stream.Send(&storagev1.StorageResponse{Body: &storagev1.StorageResponse_Result{Result: &storagev1.Result{Status: 416, Code: "InvalidRange", TotalSize: total}}})
	}
	size := downloadSize(total, offer.Request.Offset, offer.Request.Length)
	result := &storagev1.Result{Status: 200, Size: size, TotalSize: total, Offset: offer.Request.Offset, Etag: etag, ModifiedUnixMs: st.ModTime().UnixMilli()}
	if plan.Range {
		result.Status = 206
	}
	if err = stream.Send(&storagev1.StorageResponse{Body: &storagev1.StorageResponse_Result{Result: result}}); err != nil {
		return err
	}
	release()
	buffer := make([]byte, api.FileChunk)
	left := size
	for left > 0 {
		n, e := file.Read(buffer[:min(int64(len(buffer)), left)])
		if n > 0 {
			if err = stream.Send(&storagev1.StorageResponse{Body: &storagev1.StorageResponse_Data{Data: append([]byte(nil), buffer[:n]...)}}); err != nil {
				return err
			}
			left -= int64(n)
			if count {
				counter.transmit.Add(uint64(n))
			}
			touchIdle(ctx)
		}
		if e != nil {
			return io.ErrUnexpectedEOF
		}
		if n == 0 {
			return io.ErrNoProgress
		}
	}
	return stream.Send(&storagev1.StorageResponse{Body: &storagev1.StorageResponse_End{End: true}})
}
func sendStorageResult(stream grpc.BidiStreamingServer[storagev1.StorageRequest, storagev1.StorageResponse], r api.FileResponse) error {
	out := &storagev1.Result{Status: int32(r.Status), Etag: r.ETag, Size: r.Size, ModifiedUnixMs: r.Modified.UnixMilli(), UploadId: r.UploadID, Next: r.Next}
	if out.Status == 0 {
		out.Status = 200
	}
	if out.Status >= 400 {
		out.Code = storageErrorCode(r.Status)
		out.Message = out.Code
	}
	for _, e := range r.Entries {
		out.Entries = append(out.Entries, &storagev1.Entry{Name: e.Name, Type: e.Type, Size: e.Size, ModifiedUnixMs: e.Modified.UnixMilli()})
	}
	for _, p := range r.Parts {
		out.Parts = append(out.Parts, &storagev1.Part{Number: int32(p.Number), Etag: p.ETag, Size: p.Size, ModifiedUnixMs: p.ModifiedUnixMs})
	}
	return stream.Send(&storagev1.StorageResponse{Body: &storagev1.StorageResponse_Result{Result: out}})
}
func storageErrorCode(status int) string {
	switch status {
	case 400:
		return "InvalidRequest"
	case 403:
		return "AccessDenied"
	case 404:
		return "NoSuchKey"
	case 409:
		return "Conflict"
	case 412:
		return "PreconditionFailed"
	case 416:
		return "InvalidRange"
	case 429:
		return "SlowDown"
	case 503:
		return "ServiceUnavailable"
	case 507:
		return "InsufficientStorage"
	}
	return "InternalError"
}

func newStorageID() string { var b [16]byte; _, _ = rand.Read(b[:]); return hex.EncodeToString(b[:]) }

// Returning the handler after an idle send cancels the underlying gRPC stream,
// releasing flow-control blocked sends as well as the receive goroutine.
type storageIdleStream struct {
	grpc.BidiStreamingServer[storagev1.StorageRequest, storagev1.StorageResponse]
	ctx context.Context
}

func (s *storageIdleStream) Send(m *storagev1.StorageResponse) error {
	done := make(chan error, 1)
	go func() { done <- s.BidiStreamingServer.Send(m) }()
	select {
	case err := <-done:
		if err == nil {
			touchIdle(s.ctx)
		}
		return err
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}

type storageCounters struct {
	namespace, volume, name string
	receive, transmit       atomic.Uint64
}

func (s *storageServer) counter(b *storagev1.Bucket) *storageCounters {
	if b == nil {
		return &storageCounters{}
	}
	c, _ := s.counters.LoadOrStore(b.Id, &storageCounters{namespace: b.NamespaceId, volume: b.Id, name: b.Name})
	return c.(*storageCounters)
}

type storageCountingReader struct {
	io.Reader
	counter *atomic.Uint64
}

func (r *storageCountingReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.counter.Add(uint64(n))
	return n, err
}

// ETag conditions take precedence over their corresponding date conditions.
// HTTP dates have second precision, even when the volume stores nanoseconds.
func readCondition(h http.Header, etag string, modified time.Time) int {
	matches := func(value string, weak bool) bool {
		for _, tag := range strings.Split(value, ",") {
			tag = strings.TrimSpace(tag)
			if weak {
				tag = strings.TrimPrefix(tag, "W/")
			}
			if tag == "*" || tag == `"`+etag+`"` {
				return true
			}
		}
		return false
	}
	modified = modified.Truncate(time.Second)
	if value := h.Get("If-Match"); value != "" {
		if !matches(value, false) {
			return 412
		}
	} else if t, err := http.ParseTime(h.Get("If-Unmodified-Since")); err == nil && modified.After(t) {
		return 412
	}
	if value := h.Get("If-None-Match"); value != "" {
		if matches(value, true) {
			return 304
		}
	} else if t, err := http.ParseTime(h.Get("If-Modified-Since")); err == nil && !modified.After(t) {
		return 304
	}
	return 200
}
