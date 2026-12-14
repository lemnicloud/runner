package agent

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"angelcloud/backend/api"
	edgev1 "angelcloud/backend/api/edge/v1"
	storagev1 "angelcloud/backend/api/storage/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

type storageEdgeFixture struct {
	edgev1.UnimplementedEdgeServer
	snapshot      *edgev1.Snapshot
	metadataCalls atomic.Int32
}

func (e *storageEdgeFixture) Watch(_ *edgev1.WatchRequest, stream grpc.ServerStreamingServer[edgev1.Snapshot]) error {
	for {
		snap := proto.Clone(e.snapshot).(*edgev1.Snapshot)
		snap.StorageExpiresUnixMs = time.Now().Add(time.Minute).UnixMilli()
		if err := stream.Send(snap); err != nil {
			return err
		}
		select {
		case <-stream.Context().Done():
			return stream.Context().Err()
		case <-time.After(15 * time.Second):
		}
	}
}
func (e *storageEdgeFixture) Report(context.Context, *edgev1.ReportRequest) (*edgev1.ReportResponse, error) {
	return &edgev1.ReportResponse{}, nil
}
func (e *storageEdgeFixture) ListStorageBuckets(context.Context, *edgev1.StorageListRequest) (*edgev1.StorageListResponse, error) {
	e.metadataCalls.Add(1)
	return &edgev1.StorageListResponse{Status: 200, NamespaceId: "ns", LogsAccountId: "7", Buckets: e.snapshot.StorageBuckets}, nil
}
func testAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	listener.Close()
	return address
}
func TestStorageKproxyAWSCompatibility(t *testing.T) {
	proxyBinary, collectorBinary, python := os.Getenv("KPROXY_TEST_BINARY"), os.Getenv("KPROXY_COLLECTOR_BINARY"), os.Getenv("KPROXY_AWS_PYTHON")
	if proxyBinary == "" || collectorBinary == "" || python == "" {
		t.Skip("set KPROXY_TEST_BINARY, KPROXY_COLLECTOR_BINARY and KPROXY_AWS_PYTHON")
	}
	root, err := os.MkdirTemp("/tmp", "s3-e2e-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	server, _, _ := storageTestServer(t)
	execute := server.execute
	server.execute = func(ctx context.Context, offer api.FileOffer, body io.Reader) (api.FileResponse, error) {
		if offer.Request.Path == "quota-exhausted" {
			return api.FileResponse{}, failFile(507, "Volume quota exhausted.")
		}
		return execute(ctx, offer, body)
	}
	second, _, secondDir := storageTestServer(t)
	second.a.runnerID = "runner2"
	second.instance = "instance2"
	second.prepare = func(ctx context.Context, offer api.FileOffer, mode volumeLock) (*volumeFS, func(), error) {
		if offer.Namespace != "ns" || offer.Volume != "vol2" {
			return nil, nil, os.ErrPermission
		}
		fs, err := openVolumeFS(secondDir, -1)
		if err != nil {
			return nil, nil, err
		}
		var once sync.Once
		return fs, func() { once.Do(func() { fs.root.Close() }) }, nil
	}
	firstListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	secondListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	firstBucket := proto.Clone(server.latest.Load().state.Buckets[0]).(*storagev1.Bucket)
	firstBucket.Endpoint = firstListener.Addr().String()
	secondBucket := proto.Clone(firstBucket).(*storagev1.Bucket)
	secondBucket.Id = "vol2"
	secondBucket.Name = "other"
	secondBucket.Public = true
	secondBucket.RunnerId = "runner2"
	secondBucket.InstanceId = "instance2"
	secondBucket.Endpoint = secondListener.Addr().String()
	for _, s := range []*storageServer{server, second} {
		p := proto.Clone(s.latest.Load().state).(*storagev1.PolicyState)
		p.Buckets = []*storagev1.Bucket{firstBucket, secondBucket}
		s.latest.Store(&storagePolicy{state: p, deadline: time.Now().Add(time.Minute)})
	}
	firstGS, secondGS := grpc.NewServer(grpc.MaxRecvMsgSize(9<<20)), grpc.NewServer(grpc.MaxRecvMsgSize(9<<20))
	storagev1.RegisterStorageServer(firstGS, server)
	storagev1.RegisterStorageServer(secondGS, second)
	go firstGS.Serve(firstListener)
	go secondGS.Serve(secondListener)
	defer firstGS.Stop()
	defer secondGS.Stop()
	certificate, privateKey, roots := storageTestCertificate(t)
	fixture := &storageEdgeFixture{snapshot: &edgev1.Snapshot{ProtocolVersion: 1, Revision: strings.Repeat("a", 64), StorageDomain: "s3.example.com", Certificates: []*edgev1.Certificate{{Names: []string{"tenant.s3.example.com", "*.tenant.s3.example.com"}, CertificatePem: string(certificate), PrivateKeyPem: string(privateKey)}}}}
	for _, b := range []*storagev1.Bucket{firstBucket, secondBucket} {
		fixture.snapshot.StorageBuckets = append(fixture.snapshot.StorageBuckets, &edgev1.StorageBucket{NamespaceId: b.NamespaceId, NamespaceSlug: b.NamespaceSlug, VolumeId: b.Id, Name: b.Name, RunnerId: b.RunnerId, Endpoint: b.Endpoint, InstanceId: b.InstanceId, EdgeToken: strings.Repeat("t", 32), LogsAccountId: b.LogsAccountId, CreatedUnixMs: time.Now().UnixMilli()})
	}
	controlListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	control := grpc.NewServer()
	edgev1.RegisterEdgeServer(control, fixture)
	go control.Serve(controlListener)
	defer control.Stop()
	activityBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/stop-control" {
			control.Stop()
		}
		io.Copy(io.Discard, r.Body)
		w.WriteHeader(204)
	}))
	defer activityBackend.Close()
	logs, err := os.Create(filepath.Join(root, "access.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close()
	processLogs, err := os.Create(filepath.Join(root, "process.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer processLogs.Close()
	socket := filepath.Join(root, "activity.sock")
	config := fmt.Sprintf("source:\n  path: %s\n  start_at: beginning\nvictorialogs:\n  url: %s\nstorage:\n  path: %s\nactivity:\n  enabled: true\n  socket: %s\n  backend_url: %s\n  edge_id: edge\n", logs.Name(), activityBackend.URL, filepath.Join(root, "queue"), socket, activityBackend.URL)
	configPath := filepath.Join(root, "collector.yaml")
	os.WriteFile(configPath, []byte(config), 0600)
	collector := exec.Command(collectorBinary, "-config", configPath)
	collector.Env = append(os.Environ(), "KPROXY_TOKEN="+strings.Repeat("t", 32))
	collector.Stderr = processLogs
	collector.Stdout = processLogs
	if err = collector.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { collector.Process.Kill(); collector.Wait() }()
	httpAddr, tlsAddr, adminAddr, bridgeAddr := testAddress(t), testAddress(t), testAddress(t), testAddress(t)
	proxy := exec.Command(proxyBinary, "--backend", "http://"+controlListener.Addr().String(), "--edge-id", "edge", "--http", httpAddr, "--https", tlsAddr, "--quic", tlsAddr, "--admin", adminAddr, "--bridge", bridgeAddr)
	proxy.Env = append(os.Environ(), "KPROXY_TOKEN="+strings.Repeat("t", 32), "KPROXY_ACTIVITY_SOCKET="+socket)
	proxy.Stdout = logs
	proxy.Stderr = processLogs
	if err = proxy.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { proxy.Process.Kill(); proxy.Wait() }()
	deadline := time.Now().Add(15 * time.Second)
	for {
		response, err := http.Get("http://" + adminAddr + "/readyz")
		ready := err == nil && response.StatusCode == 200
		if err == nil {
			response.Body.Close()
		}
		_, socketErr := os.Stat(socket)
		if ready && socketErr == nil {
			break
		}
		if time.Now().After(deadline) {
			raw, _ := os.ReadFile(processLogs.Name())
			t.Fatalf("startup: %s", raw)
		}
		time.Sleep(30 * time.Millisecond)
	}
	script := exec.Command(python, "-c", awsCompatibilityScript)
	script.Env = append(os.Environ(), "S3_TEST_PROXY=http://"+httpAddr, "AWS_EC2_METADATA_DISABLED=true", "S3_TEST_CONTROL="+activityBackend.URL, "S3_TEST_PRESIGNED_FILE="+filepath.Join(root, "presigned"))
	stopMemory := make(chan struct{})
	var peakMemory atomic.Int64
	var memoryDone sync.WaitGroup
	memoryDone.Add(1)
	go func() {
		defer memoryDone.Done()
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stopMemory:
				return
			case <-tick.C:
				output, err := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(proxy.Process.Pid)).Output()
				if err == nil {
					rss, _ := strconv.ParseInt(strings.TrimSpace(string(output)), 10, 64)
					if rss > peakMemory.Load() {
						peakMemory.Store(rss)
					}
				}
			}
		}
	}()
	output, err := script.CombinedOutput()
	close(stopMemory)
	memoryDone.Wait()
	t.Logf("kproxy peak sampled RSS: %d KiB", peakMemory.Load())
	if err != nil {
		raw, _ := os.ReadFile(processLogs.Name())
		t.Fatalf("AWS compatibility: %v\n%s\nprocess: %s", err, output, raw)
	}
	t.Log(string(output))
	signed, err := os.ReadFile(filepath.Join(root, "presigned"))
	if err != nil {
		t.Fatal(err)
	}
	signedURL, err := url.Parse(string(signed))
	if err != nil {
		t.Fatal(err)
	}
	signedURL.Scheme = "https"
	transport := &http.Transport{ForceAttemptHTTP2: true, TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", tlsAddr)
	}}
	defer transport.CloseIdleConnections()
	response, err := (&http.Client{Transport: transport, Timeout: 15 * time.Second}).Get(signedURL.String())
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil || response.ProtoMajor != 2 || response.StatusCode != 200 || len(data) != 5*1024*1024+4 {
		t.Fatalf("HTTP/2 S3: status=%d protocol=%s bytes=%d error=%v", response.StatusCode, response.Proto, len(data), err)
	}
	if h3 := os.Getenv("KPROXY_H3_TEST_BINARY"); h3 != "" {
		caPath := filepath.Join(root, "ca.pem")
		os.WriteFile(caPath, certificate, 0600)
		var diagnostics bytes.Buffer
		command := exec.Command(h3, tlsAddr, "tenant.s3.example.com", signedURL.RequestURI(), caPath)
		command.Stderr = &diagnostics
		result, err := command.Output()
		if err != nil || string(result) != string(data) {
			t.Fatalf("HTTP/3 S3 download failed: %v %s", err, diagnostics.String())
		}
	}
	if fixture.metadataCalls.Load() != 1 {
		t.Fatalf("unexpected metadata round trips: %d", fixture.metadataCalls.Load())
	}
	var rx, tx uint64
	server.counters.Range(func(_, value any) bool {
		c := value.(*storageCounters)
		rx += c.receive.Load()
		tx += c.transmit.Load()
		return true
	})
	if rx < 5*1024*1024 || tx < 5*1024*1024 {
		t.Fatalf("missing payload metrics: %d / %d", rx, tx)
	}
	raw, _ := os.ReadFile(logs.Name())
	if strings.Contains(string(raw), "secret-key") {
		t.Fatal("secret leaked")
	}
}

const awsCompatibilityScript = `
import os, io, hashlib, urllib.request, tempfile, time
import awscli
import botocore.session
from botocore.config import Config
s=botocore.session.get_session()
c=s.create_client('s3',endpoint_url='http://tenant.s3.example.com',aws_access_key_id='access',aws_secret_access_key='secret-key',region_name='us-east-1',config=Config(signature_version='s3v4',proxies={'http':os.environ['S3_TEST_PROXY']},s3={'addressing_style':'path'},retries={'max_attempts':0},connect_timeout=5,read_timeout=15))
assert sorted(x['Name'] for x in c.list_buckets()['Buckets']) == ['files','other']
# Kill the metadata/control backend: object requests must stay independent of it.
urllib.request.urlopen(os.environ['S3_TEST_CONTROL']+'/stop-control').read()
for key in ['hello.txt','folder/a:b+c=@.txt','unicode/日本語.txt']:
 data=('storage-'+key).encode()
 put=c.put_object(Bucket='files',Key=key,Body=data)
 head=c.head_object(Bucket='files',Key=key)
 assert head['ContentLength']==len(data),(head,key)
 assert head['ETag']==put['ETag'],(head,put)
 response=c.get_object(Bucket='files',Key=key)
 assert response['Body'].read()==data
 ranged=c.get_object(Bucket='files',Key=key,Range='bytes=1-3')
 assert ranged['ResponseMetadata']['HTTPStatusCode']==206 and ranged['Body'].read()==data[1:4]
def expect_error(status,code,fn,**kwargs):
 try:
  fn(**kwargs)
  raise AssertionError('expected '+str(status))
 except c.exceptions.ClientError as error:
  assert error.response['ResponseMetadata']['HTTPStatusCode']==status,error
  if code: assert error.response['Error']['Code']==code,error
for fn in [c.get_object,c.head_object]:
 expect_error(304,None,fn,Bucket='files',Key=key,IfNoneMatch=head['ETag'])
 expect_error(412,None,fn,Bucket='files',Key=key,IfMatch='"wrong"')
 expect_error(304,None,fn,Bucket='files',Key=key,IfModifiedSince=head['LastModified'])
for fn in [c.list_objects,c.list_objects_v2]:
 page=fn(Bucket='files',MaxKeys=3)
 assert len(page['Contents'])==3 and not page['IsTruncated'] and 'NextContinuationToken' not in page and 'NextMarker' not in page,page
 empty=fn(Bucket='files',MaxKeys=0)
 assert empty['MaxKeys']==0 and not empty['IsTruncated'] and not empty.get('Contents'),empty
v=s.create_client('s3',endpoint_url='http://tenant.s3.example.com',aws_access_key_id='access',aws_secret_access_key='secret-key',region_name='us-east-1',config=Config(signature_version='s3v4',proxies={'http':os.environ['S3_TEST_PROXY']},s3={'addressing_style':'virtual'},retries={'max_attempts':0},connect_timeout=5,read_timeout=15))
v.put_object(Bucket='files',Key='.well-known/secret.txt',Body=b'actual-object')
assert v.get_object(Bucket='files',Key='.well-known/secret.txt')['Body'].read()==b'actual-object'
v.delete_object(Bucket='files',Key='.well-known/secret.txt')
page=c.list_objects_v2(Bucket='files',MaxKeys=1)
assert page['IsTruncated'] and len(page['Contents'])==1,page
page2=c.list_objects_v2(Bucket='files',MaxKeys=1,ContinuationToken=page['NextContinuationToken'])
assert page2['Contents'][0]['Key'] != page['Contents'][0]['Key']
opener=urllib.request.build_opener(urllib.request.ProxyHandler({'http':os.environ['S3_TEST_PROXY']}))
url=c.generate_presigned_url('get_object',Params={'Bucket':'files','Key':'hello.txt'},ExpiresIn=60)
assert opener.open(url).read()==b'storage-hello.txt'
short=c.generate_presigned_url('put_object',Params={'Bucket':'files','Key':'slow-presigned.txt'},ExpiresIn=2)
def slow_upload():
 yield b'first'
 time.sleep(3)
 yield b'last'
opener.open(urllib.request.Request(short,data=slow_upload(),method='PUT')).read()
assert c.get_object(Bucket='files',Key='slow-presigned.txt')['Body'].read()==b'firstlast'
for destination in ['files','other']:
 upload=c.create_multipart_upload(Bucket=destination,Key='part-copy.bin')['UploadId']
 result=c.upload_part_copy(Bucket=destination,Key='part-copy.bin',UploadId=upload,PartNumber=1,CopySource={'Bucket':'files','Key':'hello.txt'},CopySourceRange='bytes=0-6')
 etag=result['CopyPartResult']['ETag']
 c.complete_multipart_upload(Bucket=destination,Key='part-copy.bin',UploadId=upload,MultipartUpload={'Parts':[{'PartNumber':1,'ETag':etag}]})
 assert c.get_object(Bucket=destination,Key='part-copy.bin')['Body'].read()==b'storage'

c.copy_object(Bucket='files',Key='copy.txt',CopySource={'Bucket':'files','Key':'hello.txt'})
assert c.get_object(Bucket='files',Key='copy.txt')['Body'].read()==b'storage-hello.txt'
c.copy_object(Bucket='other',Key='remote.txt',CopySource={'Bucket':'files','Key':'hello.txt'})
assert c.get_object(Bucket='other',Key='remote.txt')['Body'].read()==b'storage-hello.txt'
for suffix in ['', '?v=1']:
 public=opener.open(urllib.request.Request('http://other.tenant.s3.example.com/remote.txt'+suffix,headers={'Accept-Encoding':'gzip, zstd, br'}))
 assert public.read()==b'storage-hello.txt' and not public.headers.get('Content-Encoding')
try:
 opener.open('http://files.tenant.s3.example.com/hello.txt')
 raise AssertionError('anonymous private read accepted')
except urllib.error.HTTPError as error:
 assert error.code==403

u=c.create_multipart_upload(Bucket='files',Key='large.bin')['UploadId']
parts=[]
for number,data in [(1,b'A'*(5*1024*1024)),(2,b'last')]:
 r=c.upload_part(Bucket='files',Key='large.bin',UploadId=u,PartNumber=number,Body=data)
 parts.append({'PartNumber':number,'ETag':r['ETag']})
args=dict(Bucket='files',Key='large.bin',UploadId=u)
first=c.list_parts(**args,MaxParts=1)
assert first['IsTruncated'] and first['Parts'][0]['Size']==5*1024*1024 and first['Parts'][0]['LastModified'],first
second=c.list_parts(**args,MaxParts=1,PartNumberMarker=first['NextPartNumberMarker'])
assert not second['IsTruncated'] and second['Parts'][0]['Size']==4 and second['Parts'][0]['PartNumber']==2,second
expect_error(400,'InvalidPart',c.complete_multipart_upload,**args,MultipartUpload={'Parts':[dict(PartNumber=1,ETag='"wrong"')]})
expect_error(400,'InvalidPartOrder',c.complete_multipart_upload,**args,MultipartUpload={'Parts':[parts[0],parts[0]]})
expect_error(400,'EntityTooSmall',c.complete_multipart_upload,**args,MultipartUpload={'Parts':[parts[1],dict(PartNumber=3,ETag='"wrong"')]})
c.complete_multipart_upload(Bucket='files',Key='large.bin',UploadId=u,MultipartUpload={'Parts':parts})
assert c.get_object(Bucket='files',Key='large.bin')['Body'].read()==b'A'*(5*1024*1024)+b'last'
with open(os.environ['S3_TEST_PRESIGNED_FILE'],'w') as file:
 file.write(c.generate_presigned_url('get_object',Params={'Bucket':'files','Key':'large.bin'},ExpiresIn=60))
u=c.create_multipart_upload(Bucket='files',Key='abort.bin')['UploadId']
other=c.create_multipart_upload(Bucket='files',Key='abort.bin')['UploadId']
first=c.list_multipart_uploads(Bucket='files',Prefix='abort',MaxUploads=1)
assert first['IsTruncated'] and first['Uploads'][0]['Initiated'],first
second=c.list_multipart_uploads(Bucket='files',Prefix='abort',MaxUploads=1,KeyMarker=first['NextKeyMarker'],UploadIdMarker=first['NextUploadIdMarker'])
assert not second['IsTruncated'] and {first['Uploads'][0]['UploadId'],second['Uploads'][0]['UploadId']}=={u,other},second
c.abort_multipart_upload(Bucket='files',Key='abort.bin',UploadId=other)
expect_error(404,'NoSuchUpload',c.list_parts,Bucket='files',Key='abort.bin',UploadId=other)
c.abort_multipart_upload(Bucket='files',Key='abort.bin',UploadId=u)
result=c.delete_objects(Bucket='files',Delete={'Objects':[{'Key':'hello.txt'},{'Key':'copy.txt'}]})
assert len(result['Deleted'])==2,result
c.delete_object(Bucket='other',Key='remote.txt')
try:
 c.put_object(Bucket='files',Key='quota-exhausted',Body=b'quota'*(4*1024*1024))
 raise AssertionError('quota failure accepted')
except c.exceptions.ClientError as error:
 assert error.response['ResponseMetadata']['HTTPStatusCode']==507,error.response
 assert error.response['Error']['Code']=='InsufficientStorage',error.response
large=int(os.environ.get('S3_TEST_LARGE_MB','0'))
if large:
 block=b'kproxy-streaming-'*(1024*1024//17)
 expected=hashlib.sha256()
 with tempfile.TemporaryFile() as file:
  for _ in range(large):
   file.write(block); expected.update(block)
  file.seek(0)
  started=time.monotonic()
  c.put_object(Bucket='files',Key='streaming-large.bin',Body=file)
  upload=time.monotonic()-started
 response=c.get_object(Bucket='files',Key='streaming-large.bin')
 actual=hashlib.sha256()
 while True:
  chunk=response['Body'].read(1024*1024)
  if not chunk: break
  actual.update(chunk)
 assert actual.digest()==expected.digest()
 c.delete_object(Bucket='files',Key='streaming-large.bin')
 print('Bounded streaming roundtrip passed:',large,'blocks; upload seconds',round(upload,2))
print('AWS client: list, signed streaming uploads, encoded keys, both hostname styles, public/private reads, HEAD, GET, ranges, local/remote copy, multipart/part-copy, presigned GET, pagination and deletes passed with control backend stopped')
`

func storageTestCertificate(t *testing.T) ([]byte, []byte, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "S3 disposable test"}, DNSNames: []string{"tenant.s3.example.com", "*.tenant.s3.example.com"}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), IsCA: false, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	private, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(certificate)
	return certificate, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private}), roots
}
