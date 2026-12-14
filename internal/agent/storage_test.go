package agent

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"angelcloud/backend/api"
	storagev1 "angelcloud/backend/api/storage/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
)

func TestStorageRevocationBeforePublicationPreservesObject(t *testing.T) {
	server, client, dir := storageTestServer(t)
	if err := os.WriteFile(dir+"/object", []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	stream, first := storageBegin(t, client, storageSignature("PUT", "/files/object", "UNSIGNED-PAYLOAD"), storagev1.Operation_OP_PUT, strings.Repeat("t", 32))
	if first.GetReady() == nil {
		t.Fatal(first)
	}
	isStorageBody{execute: true}.send(t, stream)
	isStorageBody{data: []byte("replacement")}.send(t, stream)
	p := proto.Clone(server.latest.Load().state).(*storagev1.PolicyState)
	p.Credentials = nil
	server.latest.Store(&storagePolicy{state: p, deadline: time.Now().Add(time.Minute)})
	isStorageBody{end: true}.send(t, stream)
	result, err := stream.Recv()
	if err != nil || result.GetResult().GetStatus() != 403 {
		t.Fatalf("revoked upload published: %v %v", result, err)
	}
	raw, err := os.ReadFile(dir + "/object")
	if err != nil || string(raw) != "original" {
		t.Fatalf("existing object changed: %q %v", raw, err)
	}
}

func storageSignature(method, path, hash string) *storagev1.SignedRequest {
	date := time.Now().UTC().Format("20060102T150405Z")
	host := "tenant.s3.example.com"
	canonical := method + "\n" + path + "\n\nhost:" + host + "\nx-amz-content-sha256:" + hash + "\nx-amz-date:" + date + "\n\nhost;x-amz-content-sha256;x-amz-date\n" + hash
	sum := sha256.Sum256([]byte(canonical))
	scope := date[:8] + "/us-east-1/s3/aws4_request"
	stringToSign := "AWS4-HMAC-SHA256\n" + date + "\n" + scope + "\n" + hex.EncodeToString(sum[:])
	sign := func(key []byte, value string) []byte {
		h := hmac.New(sha256.New, key)
		h.Write([]byte(value))
		return h.Sum(nil)
	}
	key := sign([]byte("AWS4secret-key"), date[:8])
	key = sign(key, "us-east-1")
	key = sign(key, "s3")
	key = sign(key, "aws4_request")
	auth := "AWS4-HMAC-SHA256 Credential=access/" + scope + ", SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature=" + hex.EncodeToString(sign(key, stringToSign))
	return &storagev1.SignedRequest{Method: method, Authority: host, EscapedPath: path, Headers: []*storagev1.Header{{Name: "Authorization", Values: []string{auth}}, {Name: "X-Amz-Date", Values: []string{date}}, {Name: "X-Amz-Content-Sha256", Values: []string{hash}}}}
}
func storageTestServer(t *testing.T) (*storageServer, storagev1.StorageClient, string) {
	t.Helper()
	_, dir := fileFixture(t)
	a := New(&Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	a.runnerID = "runner"
	server := &storageServer{a: a, instance: "instance", slots: make(chan struct{}, 64)}
	server.prepare = func(ctx context.Context, offer api.FileOffer, mode volumeLock) (*volumeFS, func(), error) {
		if offer.Namespace != "ns" || offer.Volume != "vol" {
			return nil, nil, os.ErrPermission
		}
		fs, err := openVolumeFS(dir, -1)
		if err != nil {
			return nil, nil, err
		}
		var once sync.Once
		return fs, func() { once.Do(func() { fs.root.Close() }) }, nil
	}
	server.execute = func(ctx context.Context, offer api.FileOffer, body io.Reader) (api.FileResponse, error) {
		return a.executeWithVolume(ctx, offer, body, server.prepare)
	}
	server.latest.Store(&storagePolicy{state: &storagev1.PolicyState{RunnerId: "runner", InstanceId: "instance", StorageDomain: "s3.example.com", Buckets: []*storagev1.Bucket{{Id: "vol", NamespaceId: "ns", NamespaceSlug: "tenant", Name: "files", RunnerId: "runner", InstanceId: "instance", Writable: true, LogsAccountId: "7"}}, Credentials: []*storagev1.Credential{{AccessKeyId: "access", NamespaceId: "ns", Secret: "secret-key"}}, Edges: []*storagev1.EdgeTrust{{EdgeId: "edge", Token: strings.Repeat("t", 32)}}}, deadline: time.Now().Add(time.Minute)})
	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer(grpc.MaxRecvMsgSize(9 << 20))
	storagev1.RegisterStorageServer(gs, server)
	go gs.Serve(lis)
	t.Cleanup(gs.Stop)
	conn, err := grpc.NewClient("passthrough:///storage", grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return server, storagev1.NewStorageClient(conn), dir
}
func storageBegin(t *testing.T, client storagev1.StorageClient, request *storagev1.SignedRequest, op storagev1.Operation, token string) (grpc.BidiStreamingClient[storagev1.StorageRequest, storagev1.StorageResponse], *storagev1.StorageResponse) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	ctx = metadata.NewOutgoingContext(ctx, metadata.Pairs("x-edge-id", "edge", "authorization", "Bearer "+token))
	stream, err := client.Execute(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = stream.Send(&storagev1.StorageRequest{Body: &storagev1.StorageRequest_Begin{Begin: &storagev1.Begin{ProtocolVersion: 1, RunnerId: "runner", InstanceId: "instance", Request: request, Operation: op}}}); err != nil {
		t.Fatal(err)
	}
	first, err := stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	return stream, first
}
func TestStorageDirectLocalAuthorizationAndStreaming(t *testing.T) {
	server, client, dir := storageTestServer(t)
	token := strings.Repeat("t", 32)
	stream, first := storageBegin(t, client, storageSignature("PUT", "/files/a.txt", "UNSIGNED-PAYLOAD"), storagev1.Operation_OP_PUT, token)
	if first.GetReady().GetVolumeId() != "vol" || first.GetReady().GetAccessKeyId() != "access" {
		t.Fatalf("admission: %v", first)
	}
	// A validated mutation does not execute before durable activity admission.
	if _, err := os.Stat(dir + "/a.txt"); !os.IsNotExist(err) {
		t.Fatal("mutation before execution confirmation")
	}
	for _, body := range []isStorageBody{{execute: true}, {data: []byte("hello direct storage")}, {end: true}} {
		body.send(t, stream)
	}
	result, err := stream.Recv()
	if err != nil || result.GetResult().GetStatus() != 200 {
		t.Fatal("upload", result, err)
	}
	data, err := os.ReadFile(dir + "/a.txt")
	if err != nil || string(data) != "hello direct storage" {
		t.Fatal("published data", err)
	}
	stream, first = storageBegin(t, client, storageSignature("GET", "/files/a.txt", "UNSIGNED-PAYLOAD"), storagev1.Operation_OP_GET, token)
	if first.GetReady() == nil {
		t.Fatal(first)
	}
	header, err := stream.Recv()
	if err != nil || header.GetResult().GetSize() != int64(len(data)) {
		t.Fatal(header, err)
	}
	var received []byte
	for {
		frame, err := stream.Recv()
		if err != nil {
			t.Fatal(err)
		}
		if frame.GetEnd() {
			break
		}
		received = append(received, frame.GetData()...)
	}
	if !bytes.Equal(data, received) {
		t.Fatal("stream corrupted")
	}
	// Lease expiry denies even otherwise valid signed traffic without backend fallback.
	p := server.latest.Load()
	server.latest.Store(&storagePolicy{state: p.state, deadline: time.Now().Add(-time.Second)})
	_, first = storageBegin(t, client, storageSignature("GET", "/files/a.txt", "UNSIGNED-PAYLOAD"), storagev1.Operation_OP_GET, token)
	if first.GetResult().GetStatus() != 503 {
		t.Fatal("expired policy accepted", first)
	}
}

func TestStoragePublicReadAllowsQueryString(t *testing.T) {
	server, client, dir := storageTestServer(t)
	if err := os.WriteFile(dir+"/public.txt", []byte("public"), 0600); err != nil {
		t.Fatal(err)
	}
	policy := proto.Clone(server.latest.Load().state).(*storagev1.PolicyState)
	policy.Buckets[0].Public = true
	server.latest.Store(&storagePolicy{state: policy, deadline: time.Now().Add(time.Minute)})
	token := strings.Repeat("t", 32)
	for _, test := range []struct{ name, authority, path string }{
		{"path style", "tenant.s3.example.com", "/files/public.txt"},
		{"virtual style", "files.tenant.s3.example.com", "/public.txt"},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := &storagev1.SignedRequest{Method: http.MethodGet, Authority: test.authority, EscapedPath: test.path, RawQuery: "v=1"}
			stream, first := storageBegin(t, client, request, storagev1.Operation_OP_GET, token)
			if first.GetReady() == nil {
				t.Fatalf("public query read refused: %v", first)
			}
			header, err := stream.Recv()
			if err != nil || header.GetResult().GetStatus() != 200 {
				t.Fatalf("public query header: %v %v", header, err)
			}
			var data []byte
			for {
				frame, err := stream.Recv()
				if err != nil {
					t.Fatal(err)
				}
				if frame.GetEnd() {
					break
				}
				data = append(data, frame.GetData()...)
			}
			if string(data) != "public" {
				t.Fatalf("public query body = %q", data)
			}
		})
	}
	policy.Buckets[0].Public = false
	server.latest.Store(&storagePolicy{state: policy, deadline: time.Now().Add(time.Minute)})
	request := &storagev1.SignedRequest{Method: http.MethodGet, Authority: "tenant.s3.example.com", EscapedPath: "/files/public.txt", RawQuery: "v=1"}
	if _, first := storageBegin(t, client, request, storagev1.Operation_OP_GET, token); first.GetResult().GetStatus() != 403 {
		t.Fatalf("private query read accepted: %v", first)
	}
}

type isStorageBody struct {
	execute, end bool
	data         []byte
}

func (b isStorageBody) send(t *testing.T, s grpc.BidiStreamingClient[storagev1.StorageRequest, storagev1.StorageResponse]) {
	t.Helper()
	m := &storagev1.StorageRequest{}
	switch {
	case b.execute:
		m.Body = &storagev1.StorageRequest_Execute{Execute: true}
	case b.end:
		m.Body = &storagev1.StorageRequest_End{End: true}
	default:
		m.Body = &storagev1.StorageRequest_Data{Data: b.data}
	}
	if err := s.Send(m); err != nil {
		t.Fatal(err)
	}
}
func TestStorageRejectsWrongIdentityAndChecksum(t *testing.T) {
	server, client, dir := storageTestServer(t)
	token := strings.Repeat("t", 32)
	_, first := storageBegin(t, client, storageSignature("GET", "/files/a", "UNSIGNED-PAYLOAD"), storagev1.Operation_OP_GET, strings.Repeat("x", 32))
	if first.GetResult().GetStatus() != 403 {
		t.Fatal("untrusted edge accepted")
	}
	request := storageSignature("GET", "/files/a", "UNSIGNED-PAYLOAD")
	request.Authority = "other.s3.example.com"
	_, first = storageBegin(t, client, request, storagev1.Operation_OP_GET, token)
	if first.GetResult().GetStatus() < 400 {
		t.Fatal("cross-namespace request accepted")
	}
	_, first = storageBegin(t, client, storageSignature("GET", "/files/a", "UNSIGNED-PAYLOAD"), storagev1.Operation_OP_DELETE, token)
	if first.GetResult().GetStatus() != 400 {
		t.Fatal("operation substitution accepted")
	}
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte("wanted")))
	stream, first := storageBegin(t, client, storageSignature("PUT", "/files/bad", hash), storagev1.Operation_OP_PUT, token)
	if first.GetReady() == nil {
		t.Fatal(first)
	}
	for _, b := range []isStorageBody{{execute: true}, {data: []byte("wrong")}, {end: true}} {
		b.send(t, stream)
	}
	result, err := stream.Recv()
	if err != nil || result.GetResult().GetStatus() < 400 {
		t.Fatal("bad checksum accepted", result, err)
	}
	if _, err = os.Stat(dir + "/bad"); !os.IsNotExist(err) {
		t.Fatal("checksum failure published")
	}
	// Public reads still reject malformed supplied authentication.
	public := proto.Clone(server.latest.Load().state).(*storagev1.PolicyState)
	public.Buckets[0].Public = true
	server.latest.Store(&storagePolicy{state: public, deadline: time.Now().Add(time.Minute)})
	request = &storagev1.SignedRequest{Method: http.MethodGet, Authority: "tenant.s3.example.com", EscapedPath: "/files/bad", Headers: []*storagev1.Header{{Name: "Authorization", Values: []string{"broken"}}}}
	_, first = storageBegin(t, client, request, storagev1.Operation_OP_GET, token)
	if first.GetResult().GetStatus() != 403 {
		t.Fatal("malformed auth treated as anonymous")
	}
}

func TestStorageAuthenticatesBeforeReadingRequest(t *testing.T) {
	_, client, _ := storageTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	stream, err := client.Execute(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// No Begin or body: an unauthenticated peer must be rejected immediately.
	result, err := stream.Recv()
	if err != nil || result.GetResult().GetStatus() != 403 {
		t.Fatalf("unauthenticated peer was allowed to wait for a body: %v %v", result, err)
	}
}

func TestStorageRestrictedPolicyAllowsCleanupAndMetadata(t *testing.T) {
	server, client, dir := storageTestServer(t)
	if err := os.WriteFile(dir+"/existing", []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	policy := proto.Clone(server.latest.Load().state).(*storagev1.PolicyState)
	policy.Buckets[0].Writable = false
	server.latest.Store(&storagePolicy{state: policy, deadline: time.Now().Add(time.Minute)})
	token := strings.Repeat("t", 32)
	for _, method := range []string{"GET", "PUT"} {
		op := storagev1.Operation_OP_GET
		if method == "PUT" {
			op = storagev1.Operation_OP_PUT
		}
		_, first := storageBegin(t, client, storageSignature(method, "/files/existing", "UNSIGNED-PAYLOAD"), op, token)
		if first.GetResult().GetStatus() != 403 {
			t.Fatalf("restricted policy accepted %s", method)
		}
	}
	for _, call := range []struct {
		method, path string
		op           storagev1.Operation
	}{{"HEAD", "/files/existing", storagev1.Operation_OP_HEAD}, {"GET", "/files/", storagev1.Operation_OP_LIST}, {"DELETE", "/files/existing", storagev1.Operation_OP_DELETE}} {
		stream, first := storageBegin(t, client, storageSignature(call.method, call.path, "UNSIGNED-PAYLOAD"), call.op, token)
		if first.GetReady() == nil {
			t.Fatalf("restricted policy denied %s metadata/cleanup", call.method)
		}
		if call.method == "DELETE" {
			isStorageBody{execute: true}.send(t, stream)
		}
		result, err := stream.Recv()
		if err != nil || result.GetResult().GetStatus() != 200 {
			t.Fatalf("restricted metadata/cleanup failed: %s %v %v", call.method, result, err)
		}
	}
	if _, err := os.Stat(dir + "/existing"); !os.IsNotExist(err) {
		t.Fatal("restricted policy could not delete object", err)
	}
}

func TestStorageReadConditions(t *testing.T) {
	modified := time.Date(2026, 1, 1, 0, 0, 0, 500, time.UTC)
	old := modified.Add(-time.Hour).Format(http.TimeFormat)
	same := modified.Format(http.TimeFormat)
	for _, tc := range []struct {
		h    http.Header
		want int
	}{
		{http.Header{"If-Match": {`"other", "current"`}, "If-Unmodified-Since": {old}}, 200},
		{http.Header{"If-None-Match": {`"other"`}, "If-Modified-Since": {same}}, 200},
		{http.Header{"If-None-Match": {`W/"current"`}}, 304},
		{http.Header{"If-Match": {`W/"current"`}}, 412},
		{http.Header{"If-None-Match": {"*"}}, 304},
		{http.Header{"If-Unmodified-Since": {old}}, 412},
		{http.Header{"If-Modified-Since": {same}}, 304},
		{http.Header{"If-Modified-Since": {"bad date"}}, 200},
	} {
		if got := readCondition(tc.h, "current", modified); got != tc.want {
			t.Errorf("%v: got %d, want %d", tc.h, got, tc.want)
		}
	}
}
