package agent

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testLogCapture() *logCapture {
	return &logCapture{
		ctx:      context.Background(),
		log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		client:   http.DefaultClient,
		boot:     "boot",
		accounts: map[int]*accountLogs{},
		wake:     make(chan struct{}, 1),
		sockets:  map[string]*cellLogSocket{},
	}
}

func TestParseSyslog(t *testing.T) {
	tests := []struct {
		name, input, message, level string
	}{
		{"rfc5424", `<134>1 2026-11-03T10:00:00Z cell angel-workload 12 - - hello world`, "hello world", "info"},
		{"rfc5424 structured", `<131>1 2026-11-03T10:00:00Z cell app 12 id [meta x="y"] failed`, "failed", "error"},
		{"rfc3164", `<135>Nov  3 10:00:00 cell angel-workload[12]: debug line`, "debug line", "debug"},
		{"malformed", `<134>not a syslog header`, `<134>not a syslog header`, "info"},
		{"plain", "plain output", "plain output", "info"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			message, level := parseSyslog([]byte(tt.input))
			if message != tt.message || level != tt.level {
				t.Fatalf("got (%q, %q), want (%q, %q)", message, level, tt.message, tt.level)
			}
		})
	}
}

func TestLogRecordUsesTrustedMetadataAndTruncates(t *testing.T) {
	l := testLogCapture()
	l.configure("http://logs")
	meta := cellLogMetadata{NamespaceID: "ns", ServiceID: "service", ServiceName: "web", ReleaseID: "release", CellID: "cell", Slot: 2, RunnerID: "runner", AccountID: 1}
	l.accept([]byte(`<134>1 2026-01-01T00:00:00Z fake fake fake fake - - `+strings.Repeat("x", maxLogMessageBytes+10)), meta, time.Unix(10, 20))
	if len(queuedLogs(l)) != 1 {
		t.Fatalf("queue length = %d", len(queuedLogs(l)))
	}
	var got logRecord
	if err := json.Unmarshal(queuedLogs(l)[0].line, &got); err != nil {
		t.Fatal(err)
	}
	if got.NamespaceID != "ns" || got.ServiceID != "service" || got.CellID != "cell" || got.RunnerID != "runner" || got.Source != "app" {
		t.Fatalf("untrusted metadata replacement failed: %+v", got)
	}
	if !got.Truncated || len(got.Message) != maxLogMessageBytes || l.truncated.Load() != 1 {
		t.Fatalf("truncation failed: bytes=%d truncated=%v counter=%d", len(got.Message), got.Truncated, l.truncated.Load())
	}
	if got.LogID != "runner:boot:1" {
		t.Fatalf("log id = %q", got.LogID)
	}
	l.accept([]byte("second"), meta, time.Now())
	var second logRecord
	_ = json.Unmarshal(queuedLogs(l)[1].line, &second)
	if second.LogID == got.LogID {
		t.Fatal("log ids are not unique")
	}
}

func TestTruncationCutsOnlyASplitCharacter(t *testing.T) {
	l := testLogCapture()
	l.configure("http://logs")
	// An invalid byte early on, and a three-byte character across the limit.
	message := "\xffok" + strings.Repeat("x", maxLogMessageBytes-4) + "€tail"
	l.accept([]byte(message), cellLogMetadata{AccountID: 1}, time.Now())
	var got logRecord
	if err := json.Unmarshal(queuedLogs(l)[0].line, &got); err != nil {
		t.Fatal(err)
	}
	if !got.Truncated || !strings.HasPrefix(got.Message, "\ufffdok") || strings.Count(got.Message, "x") != maxLogMessageBytes-4 || strings.Contains(got.Message, "€") {
		t.Fatalf("truncation cut the wrong place: %d bytes, prefix %q", len(got.Message), got.Message[:6])
	}
}

func TestLogQueueDropsOldestAndBatches(t *testing.T) {
	l := testLogCapture()
	l.configure("http://logs")
	l.enqueue([]byte(`{"n":"oldest"}`), 1)
	for i := 0; i < maxLogQueueEntries; i++ {
		l.enqueue([]byte(`{"n":1}`), 1)
	}
	if len(queuedLogs(l)) != maxLogQueueEntries || l.dropped.Load() != 1 {
		t.Fatalf("queue=%d dropped=%d", len(queuedLogs(l)), l.dropped.Load())
	}
	if strings.Contains(string(queuedLogs(l)[0].line), "oldest") {
		t.Fatal("queue did not drop its oldest entry")
	}
	_, batch := l.takeBatch()
	if len(batch) != maxLogBatchEntries {
		t.Fatalf("batch entries = %d", len(batch))
	}
	if l.queueEntries.Load() != maxLogQueueEntries-maxLogBatchEntries {
		t.Fatalf("queue metric = %d", l.queueEntries.Load())
	}
	l.accounts, l.turns, l.queueLines, l.queueBytes = map[int]*accountLogs{}, nil, 0, 0
	l.enqueue([]byte(strings.Repeat("a", 300<<10)), 1)
	l.enqueue([]byte(strings.Repeat("b", 300<<10)), 1)
	if _, batch = l.takeBatch(); len(batch) != 1 {
		t.Fatalf("byte-limited batch entries = %d", len(batch))
	}
}

func TestTakeBatchKeepsOneTenant(t *testing.T) {
	l := testLogCapture()
	l.configure("http://logs")
	l.enqueue([]byte("a1"), 7)
	l.enqueue([]byte("b1"), 8)
	l.enqueue([]byte("a2"), 7)
	account, batch := l.takeBatch()
	if account != 7 || len(batch) != 2 || string(batch[0].line) != "a1" || string(batch[1].line) != "a2" {
		t.Fatalf("first batch = %d %+v", account, batch)
	}
	account, batch = l.takeBatch()
	if account != 8 || len(batch) != 1 || string(batch[0].line) != "b1" {
		t.Fatalf("second batch = %d %+v", account, batch)
	}
	if account, batch = l.takeBatch(); len(batch) != 0 {
		t.Fatalf("third batch = %d %+v", account, batch)
	}
}

func TestBuildLogUsesTenantZeroOnlyWhenAsked(t *testing.T) {
	l := testLogCapture()
	l.configure("http://logs")
	l.writeText(buildLogMeta{AllowZero: true, RuntimeID: "rt", RuntimeVersionID: "rv", RunnerID: "runner"}, "pkg install\n")
	if len(queuedLogs(l)) != 1 || queuedLogs(l)[0].account != 0 {
		t.Fatalf("runtime build log account = %+v", queuedLogs(l))
	}
	var got buildLogRecord
	if err := json.Unmarshal(queuedLogs(l)[0].line, &got); err != nil {
		t.Fatal(err)
	}
	if got.Source != "build" || got.Message != "pkg install" || got.RuntimeVersionID != "rv" || got.ServiceID != "" {
		t.Fatalf("record = %+v", got)
	}
	l.writeText(buildLogMeta{AccountID: 4, ServiceID: "svc", ReleaseID: "rel", RunnerID: "runner"}, "npm ci")
	if len(queuedLogs(l)) != 2 || queuedLogs(l)[1].account != 4 {
		t.Fatalf("release build log = %+v", queuedLogs(l))
	}
	l.enqueue([]byte("x"), 0)
	if len(queuedLogs(l)) != 2 || l.disabledDrops.Load() != 1 {
		t.Fatalf("cell log entered tenant 0: queue=%d drops=%d", len(queuedLogs(l)), l.disabledDrops.Load())
	}
}

func TestRunStreamQueuesBeforeExit(t *testing.T) {
	l := testLogCapture()
	l.configure("http://logs")
	a := &Agent{logs: l}
	meta := buildLogMeta{AllowZero: true, RuntimeID: "rt", RuntimeVersionID: "rv", RunnerID: "runner"}
	done := filepath.Join(t.TempDir(), "done")
	errc := make(chan error, 1)
	go func() {
		errc <- a.runStream(meta, "/bin/sh", "-c", `echo ready; while [ ! -f "$1" ]; do sleep 0.05; done`, "sh", done)
	}()
	t.Cleanup(func() {
		_ = os.WriteFile(done, []byte("x"), 0o644)
		select {
		case <-errc:
		case <-time.After(5 * time.Second):
		}
	})

	deadline := time.Now().Add(5 * time.Second)
	var rec buildLogRecord
	for time.Now().Before(deadline) {
		l.queueMu.Lock()
		for _, q := range queuedLogs(l) {
			var row buildLogRecord
			if json.Unmarshal(q.line, &row) == nil && row.Message == "ready" {
				rec = row
				rec.Source = row.Source
				if q.account != 0 {
					l.queueMu.Unlock()
					t.Fatalf("account = %d", q.account)
				}
			}
		}
		l.queueMu.Unlock()
		if rec.Message == "ready" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if rec.Message != "ready" || rec.Source != "build" || rec.RuntimeVersionID != "rv" {
		t.Fatalf("queued line = %+v", rec)
	}
	select {
	case err := <-errc:
		t.Fatalf("command exited before the line was queued: %v", err)
	default:
	}
}

func TestRunCaptureReturnsTextAndQueuesIt(t *testing.T) {
	l := testLogCapture()
	l.configure("http://logs")
	a := &Agent{logs: l}
	meta := buildLogMeta{AllowZero: true, RuntimeVersionID: "rv", RunnerID: "runner"}
	out, err := a.runCapture(meta, "/bin/echo", "hello")
	if err != nil || strings.TrimSpace(out) != "hello" {
		t.Fatalf("out=%q err=%v", out, err)
	}
	if len(queuedLogs(l)) != 3 {
		t.Fatalf("expected command start/output/completion, got %d records", len(queuedLogs(l)))
	}
	var messages []string
	for _, queued := range queuedLogs(l) {
		var rec buildLogRecord
		if err := json.Unmarshal(queued.line, &rec); err != nil {
			t.Fatal(err)
		}
		if queued.account != 0 || rec.Source != "build" || rec.RuntimeVersionID != "rv" {
			t.Fatal("runtime output routed incorrectly")
		}
		messages = append(messages, rec.Message)
	}
	if !strings.Contains(messages[0], "command START") || messages[1] != "hello" || !strings.Contains(messages[2], "command DONE") {
		t.Fatalf("messages=%q", messages)
	}

}

func TestEnqueueWithoutTenantDrops(t *testing.T) {
	l := testLogCapture()
	l.configure("http://logs")
	l.enqueue([]byte(`{"_msg":"x"}`), 0)
	if len(queuedLogs(l)) != 0 || l.disabledDrops.Load() != 1 {
		t.Fatalf("queue=%d drops=%d", len(queuedLogs(l)), l.disabledDrops.Load())
	}
}

func TestLoggingDisabledDropsImmediately(t *testing.T) {
	l := testLogCapture()
	l.enqueue([]byte(`{"message":"one"}`), 1)
	if len(queuedLogs(l)) != 0 || l.disabledDrops.Load() != 1 {
		t.Fatalf("queue=%d disabled drops=%d", len(queuedLogs(l)), l.disabledDrops.Load())
	}
	l.configure("http://logs")
	l.enqueue([]byte(`{"message":"two"}`), 1)
	l.configure("")
	if len(queuedLogs(l)) != 0 || l.disabledDrops.Load() != 2 {
		t.Fatalf("disable did not drain queue: queue=%d drops=%d", len(queuedLogs(l)), l.disabledDrops.Load())
	}
}

func TestUploadUsesVictoriaLogsJSONLineParameters(t *testing.T) {
	var body string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/insert/jsonline" || r.URL.Query().Get("_msg_field") != "_msg" || r.URL.Query().Get("_time_field") != "_time" || r.URL.Query().Get("_stream_fields") != "service_id,stream,source" {
			t.Errorf("unexpected request: %s", r.URL.String())
		}
		if r.Header.Get("AccountID") != "7" || r.Header.Get("ProjectID") != "0" {
			t.Errorf("tenant headers AccountID=%q ProjectID=%q", r.Header.Get("AccountID"), r.Header.Get("ProjectID"))
		}
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	l := testLogCapture()
	if err := l.uploadPayload(server.URL, 7, encodeLogBatch([]queuedLog{{line: []byte(`{"_msg":"one"}`)}, {line: []byte(`{"_msg":"two"}`)}})); err != nil {
		t.Fatal(err)
	}
	if body != "{\"_msg\":\"one\"}\n{\"_msg\":\"two\"}\n" {
		t.Fatalf("body = %q", body)
	}
}

func TestUploadCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
	}))
	defer func() {
		close(release)
		server.Close()
	}()
	l := testLogCapture()
	l.ctx = ctx
	done := make(chan error, 1)
	go func() { done <- l.uploadPayload(server.URL, 1, []byte("{}\n")) }()
	<-started
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("upload unexpectedly succeeded")
		}
	case <-time.After(time.Second):
		t.Fatal("upload was not canceled")
	}
}

func TestUploaderRetriesOneFailedBatch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	requests := make(chan int, 4)
	count := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count++
		requests <- count
		if count == 1 {
			http.Error(w, "try again", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	l := newLogCapture(ctx, slog.New(slog.NewTextHandler(io.Discard, nil)))
	l.configure(server.URL)
	l.enqueue([]byte(`{"_msg":"retry me"}`), 1)
	deadline := time.After(4 * time.Second)
	for {
		select {
		case n := <-requests:
			if n == 2 {
				if l.deliveryErrs.Load() != 1 {
					t.Fatalf("delivery errors = %d", l.deliveryErrs.Load())
				}
				return
			}
		case <-deadline:
			t.Fatal("failed batch was not retried")
		}
	}
}

func TestUploaderDropsRejectedBatch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bodies := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies <- string(b)
		if strings.Contains(string(b), "bad") {
			http.Error(w, "cannot parse", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	l := newLogCapture(ctx, slog.New(slog.NewTextHandler(io.Discard, nil)))
	l.configure(server.URL)
	l.enqueue([]byte(`{"_msg":"bad"}`), 1)
	if body := <-bodies; !strings.Contains(body, "bad") {
		t.Fatalf("first upload = %q", body)
	}
	l.enqueue([]byte(`{"_msg":"good"}`), 1)
	select {
	case body := <-bodies:
		if !strings.Contains(body, "good") || strings.Contains(body, "bad") {
			t.Fatalf("second upload = %q", body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("logs after a rejected batch were not delivered")
	}
	if l.rejectedDrops.Load() != 1 || l.deliveryErrs.Load() != 0 {
		t.Fatalf("rejected drops = %d, delivery errors = %d", l.rejectedDrops.Load(), l.deliveryErrs.Load())
	}
}

func TestDisablingDropsFailedBatchImmediately(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	failed := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		failed <- struct{}{}
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	l := newLogCapture(ctx, slog.New(slog.NewTextHandler(io.Discard, nil)))
	l.configure(server.URL)
	l.enqueue([]byte(`{"_msg":"discard me"}`), 1)
	select {
	case <-failed:
	case <-time.After(2 * time.Second):
		t.Fatal("uploader did not take the batch")
	}
	l.configure("")
	deadline := time.Now().Add(time.Second)
	for l.disabledDrops.Load() != 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if l.disabledDrops.Load() != 1 {
		t.Fatal("failed in-flight batch was not discarded when logging was disabled")
	}
}

// queuedLogs is the queue's lines, tenant by tenant.
func queuedLogs(l *logCapture) []queuedLog {
	var out []queuedLog
	for _, account := range l.turns {
		out = append(out, l.accounts[account].lines...)
	}
	return out
}

// A flood from one tenant costs that tenant its lines, not anyone else's, and tenants take turns.
func TestLogQueueIsFairBetweenTenants(t *testing.T) {
	l := testLogCapture()
	l.configure("http://logs")
	l.enqueue([]byte("quiet"), 2)
	for i := 0; i < maxLogQueueEntries+100; i++ {
		l.enqueue([]byte("noisy"), 1)
	}
	if l.dropped.Load() == 0 || l.queueLines != maxLogQueueEntries {
		t.Fatalf("dropped=%d lines=%d", l.dropped.Load(), l.queueLines)
	}
	if got := len(l.accounts[2].lines); got != 1 {
		t.Fatalf("the quiet tenant holds %d lines", got)
	}
	first, _ := l.takeBatch()
	second, _ := l.takeBatch()
	if first == second {
		t.Fatalf("tenants didn't take turns: %d then %d", first, second)
	}
}

func TestLogBurstKeepsFullBatchesAwake(t *testing.T) {
	l := testLogCapture()
	l.configure("http://logs")
	for range 2 * maxLogBatchEntries {
		l.enqueue([]byte("{}"), 1)
	}
	for range 2 {
		select {
		case <-l.wake:
		default:
			t.Fatal("full batch left waiting for the timer")
		}
		if _, batch := l.takeBatch(); len(batch) != maxLogBatchEntries {
			t.Fatalf("batch size %d", len(batch))
		}
	}
}

func TestUploadDeclinesRedirect(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/insert/jsonline" {
			t.Error("followed log redirect")
			return
		}
		http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	l := newLogCapture(t.Context(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := l.uploadPayload(server.URL, 1, []byte("{}\n")); err == nil {
		t.Fatal("redirect acknowledged as delivery")
	}
}
