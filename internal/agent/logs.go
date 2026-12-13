package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	mathrand "math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"angelcloud/backend/api"
)

const (
	maxLogMessageBytes = 16 << 10
	maxLogQueueBytes   = 16 << 20
	maxLogQueueEntries = 10_000
	maxLogBatchBytes   = 512 << 10
	maxLogBatchEntries = 500
)

type cellLogMetadata struct {
	NamespaceID string
	ServiceID   string
	ServiceName string
	ReleaseID   string
	CellID      string
	Slot        int
	RunnerID    string
	// VictoriaLogs AccountID. ProjectID is always 0. 0 means the namespace has none.
	AccountID int
}

type logRecord struct {
	Message     string `json:"_msg"`
	Time        string `json:"_time"`
	NamespaceID string `json:"namespace_id"`
	ServiceID   string `json:"service_id"`
	ServiceName string `json:"service_name"`
	ReleaseID   string `json:"release_id"`
	CellID      string `json:"cell_id"`
	Slot        int    `json:"slot"`
	RunnerID    string `json:"runner_id"`
	Stream      string `json:"stream"`
	Source      string `json:"source"`
	Level       string `json:"level"`
	LogID       string `json:"log_id"`
	Truncated   bool   `json:"truncated,omitempty"`
}

type queuedLog struct {
	line    []byte
	size    int
	account int
}

type cellLogSocket struct {
	conn *net.UnixConn
	done chan struct{}
}

// accountLogs is one tenant's lines waiting to be sent.
type accountLogs struct {
	lines []queuedLog
	bytes int
}

// logCapture owns every per-cell syslog socket and the bounded VictoriaLogs queue. The queue
// is shared but fair: when it's full the tenant holding the most loses its oldest line, and
// batches take turns between tenants, so a noisy cell can't crowd out anyone else's logs.
// Socket readers only copy into memory; a slow or unavailable log server cannot block a jail.
type logCapture struct {
	ctx    context.Context
	log    *slog.Logger
	client *http.Client
	boot   string
	seq    atomic.Uint64

	configMu sync.RWMutex
	baseURL  string

	queueMu     sync.Mutex
	accounts    map[int]*accountLogs
	turns       []int // accounts with lines waiting, the next to send first
	queueLines  int
	queueBytes  int
	wake        chan struct{}
	reconfigure chan struct{}

	socketsMu sync.Mutex
	sockets   map[string]*cellLogSocket

	queueEntries  atomic.Int64
	queueSize     atomic.Int64
	dropped       atomic.Uint64
	disabledDrops atomic.Uint64
	rejectedDrops atomic.Uint64
	truncated     atomic.Uint64
	deliveryErrs  atomic.Uint64

	warnMu   sync.Mutex
	lastWarn time.Time
}

func newLogCapture(ctx context.Context, log *slog.Logger) *logCapture {
	nonce := make([]byte, 8)
	if _, err := rand.Read(nonce); err != nil {
		binary := strconv.FormatInt(time.Now().UnixNano(), 16)
		copy(nonce, binary)
	}
	l := &logCapture{
		ctx: ctx,
		log: log,
		client: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
		boot:        hex.EncodeToString(nonce),
		wake:        make(chan struct{}, 1),
		reconfigure: make(chan struct{}, 1),
		sockets:     map[string]*cellLogSocket{},
		accounts:    map[int]*accountLogs{},
	}
	go l.uploadLoop()
	go func() {
		<-ctx.Done()
		l.closeAll()
	}()
	return l
}

func victoriaLogsURL(config map[string]json.RawMessage) string {
	var base string
	_ = json.Unmarshal(config["logs.victorialogs_url"], &base)
	return strings.TrimRight(strings.TrimSpace(base), "/")
}

func (l *logCapture) configure(base string) {
	l.configMu.Lock()
	changed := l.baseURL != base
	l.baseURL = base
	l.configMu.Unlock()
	if changed && base == "" {
		l.queueMu.Lock()
		n := l.queueLines
		l.accounts, l.turns, l.queueLines, l.queueBytes = map[int]*accountLogs{}, nil, 0, 0
		l.queueEntries.Store(0)
		l.queueSize.Store(0)
		l.queueMu.Unlock()
		l.disabledDrops.Add(uint64(n))
	}
	if changed {
		select {
		case l.reconfigure <- struct{}{}:
		default:
		}
	}
}

func (l *logCapture) configuredURL() string {
	l.configMu.RLock()
	defer l.configMu.RUnlock()
	return l.baseURL
}

func metadataFor(cell api.Cell, runnerID string) cellLogMetadata {
	return cellLogMetadata{
		NamespaceID: cell.NamespaceID,
		ServiceID:   cell.ServiceID,
		ServiceName: cell.ServiceName,
		ReleaseID:   cell.ReleaseID,
		CellID:      cell.ID,
		Slot:        cell.Slot,
		RunnerID:    runnerID,
		AccountID:   cell.LogAccountID,
	}
}

func (l *logCapture) ensureSocket(cell api.Cell, runnerID string) error {
	l.socketsMu.Lock()
	defer l.socketsMu.Unlock()
	if _, ok := l.sockets[cell.ID]; ok {
		return nil
	}
	path := filepathLogSocket(cell.ID)
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("removing stale log socket: %w", err)
	}
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		return fmt.Errorf("binding log socket: %w", err)
	}
	if err := os.Chmod(path, 0o666); err != nil {
		_ = conn.Close()
		_ = os.Remove(path)
		return fmt.Errorf("setting log socket permissions: %w", err)
	}
	s := &cellLogSocket{conn: conn, done: make(chan struct{})}
	l.sockets[cell.ID] = s
	go l.readSocket(s, metadataFor(cell, runnerID))
	return nil
}

func filepathLogSocket(id string) string { return privateDir(id) + "/log" }

func (l *logCapture) readSocket(s *cellLogSocket, meta cellLogMetadata) {
	defer close(s.done)
	buf := make([]byte, 64<<10)
	for {
		n, _, err := s.conn.ReadFromUnix(buf)
		if err != nil {
			if l.ctx.Err() == nil && !errors.Is(err, net.ErrClosed) {
				l.warn("reading cell log socket", err)
			}
			return
		}
		l.accept(buf[:n], meta, time.Now())
	}
}

func (l *logCapture) removeSocket(id string) {
	l.socketsMu.Lock()
	s := l.sockets[id]
	delete(l.sockets, id)
	l.socketsMu.Unlock()
	if s == nil {
		_ = os.Remove(filepathLogSocket(id))
		return
	}
	_ = s.conn.Close()
	<-s.done
	_ = os.Remove(filepathLogSocket(id))
}

func (l *logCapture) closeAll() {
	l.socketsMu.Lock()
	sockets := l.sockets
	l.sockets = map[string]*cellLogSocket{}
	l.socketsMu.Unlock()
	for id, s := range sockets {
		_ = s.conn.Close()
		<-s.done
		_ = os.Remove(filepathLogSocket(id))
	}
}

func (l *logCapture) accept(datagram []byte, meta cellLogMetadata, received time.Time) {
	message, level := parseSyslog(datagram)
	message, truncated := limitLogMessage(message)
	if truncated {
		l.truncated.Add(1)
	}
	record := logRecord{
		Message: message, Time: received.UTC().Format(time.RFC3339Nano),
		NamespaceID: meta.NamespaceID, ServiceID: meta.ServiceID, ServiceName: meta.ServiceName,
		ReleaseID: meta.ReleaseID, CellID: meta.CellID, Slot: meta.Slot, RunnerID: meta.RunnerID,
		Stream: "combined", Source: "app", Level: level,
		LogID:     meta.RunnerID + ":" + l.boot + ":" + strconv.FormatUint(l.seq.Add(1), 10),
		Truncated: truncated,
	}
	line, err := json.Marshal(record)
	if err == nil {
		l.enqueue(line, meta.AccountID)
	}
}

func (l *logCapture) enqueue(line []byte, account int) {
	// Cell logs never use tenant 0. That account holds edge lines with no service,
	// and runtime template build logs, which opt in through writeText.
	l.enqueueLine(line, account, false)
}

func (l *logCapture) enqueueLine(line []byte, account int, allowZero bool) {
	if l.configuredURL() == "" || account < 0 || (account < 1 && !allowZero) {
		l.disabledDrops.Add(1)
		return
	}
	q := queuedLog{line: line, size: len(line) + 1, account: account}
	l.queueMu.Lock()
	// Configuration can be disabled between the fast check above and this lock. Recheck
	// before appending so a disabled runner never leaves entries waiting in memory.
	if l.configuredURL() == "" || account < 0 || (account < 1 && !allowZero) {
		l.disabledDrops.Add(1)
		l.queueMu.Unlock()
		return
	}
	if q.size > maxLogQueueBytes {
		l.dropped.Add(1)
		l.queueMu.Unlock()
		return
	}
	for l.queueLines > 0 && (l.queueLines >= maxLogQueueEntries || l.queueBytes+q.size > maxLogQueueBytes) {
		l.dropFromLargest()
		l.dropped.Add(1)
	}
	logs := l.accounts[account]
	if logs == nil {
		logs = &accountLogs{}
		l.accounts[account] = logs
		l.turns = append(l.turns, account)
	}
	logs.lines = append(logs.lines, q)
	logs.bytes += q.size
	l.queueLines++
	l.queueBytes += q.size
	l.queueEntries.Store(int64(l.queueLines))
	l.queueSize.Store(int64(l.queueBytes))
	fullBatch := l.queueLines >= maxLogBatchEntries || l.queueBytes >= maxLogBatchBytes
	l.queueMu.Unlock()
	if fullBatch {
		select {
		case l.wake <- struct{}{}:
		default:
		}
	}
}

// dropFromLargest removes the oldest line of the tenant holding the most bytes.
func (l *logCapture) dropFromLargest() {
	largest := -1
	for _, account := range l.turns {
		if largest < 0 || l.accounts[account].bytes > l.accounts[largest].bytes {
			largest = account
		}
	}
	logs := l.accounts[largest]
	l.queueLines--
	l.queueBytes -= logs.lines[0].size
	logs.bytes -= logs.lines[0].size
	logs.lines[0] = queuedLog{}
	logs.lines = logs.lines[1:]
	if len(logs.lines) == 0 {
		l.removeAccount(largest)
	}
}

func (l *logCapture) removeAccount(account int) {
	delete(l.accounts, account)
	l.turns = slices.DeleteFunc(l.turns, func(a int) bool { return a == account })
}

// takeBatch returns the lines of the tenant whose turn it is, which then goes to the back.
// VictoriaLogs takes a single AccountID per request, so a batch never mixes namespaces.
func (l *logCapture) takeBatch() (int, []queuedLog) {
	l.queueMu.Lock()
	defer l.queueMu.Unlock()
	if len(l.turns) == 0 {
		return 0, nil
	}
	account := l.turns[0]
	logs := l.accounts[account]
	n, size := 0, 0
	for n < len(logs.lines) && n < maxLogBatchEntries {
		if n > 0 && size+logs.lines[n].size > maxLogBatchBytes {
			break
		}
		size += logs.lines[n].size
		n++
	}
	batch := slices.Clone(logs.lines[:n])
	clear(logs.lines[:n])
	logs.lines = logs.lines[n:]
	logs.bytes -= size
	l.turns = l.turns[1:]
	if len(logs.lines) == 0 {
		delete(l.accounts, account)
	} else {
		l.turns = append(l.turns, account)
	}
	l.queueLines -= n
	l.queueBytes -= size
	// Enqueue notifications coalesce. Keep draining a backlog after a burst.
	if l.queueLines >= maxLogBatchEntries || l.queueBytes >= maxLogBatchBytes {
		select {
		case l.wake <- struct{}{}:
		default:
		}
	}
	l.queueEntries.Store(int64(l.queueLines))
	l.queueSize.Store(int64(l.queueBytes))
	return account, batch
}

func (l *logCapture) uploadLoop() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var failed []byte
	var failedCount int
	var failedAccount int
	backoff := time.Second
	for {
		if failed == nil {
			select {
			case <-l.ctx.Done():
				return
			case <-ticker.C:
			case <-l.wake:
			case <-l.reconfigure:
			}
			account, batch := l.takeBatch()
			if len(batch) == 0 {
				continue
			}
			failedAccount, failedCount = account, len(batch)
			failed = encodeLogBatch(batch)
		}
		base := l.configuredURL()
		if base == "" {
			l.disabledDrops.Add(uint64(failedCount))
			failed = nil
			backoff = time.Second
			continue
		}
		if err := l.uploadPayload(base, failedAccount, failed); err == nil {
			failed = nil
			backoff = time.Second
			continue
		} else if errors.Is(err, errLogsRejected) {
			// Retrying a batch VictoriaLogs refuses would hold back every log behind it.
			l.rejectedDrops.Add(uint64(failedCount))
			l.warn("dropping service logs", err)
			failed = nil
			continue
		} else {
			l.deliveryErrs.Add(1)
			l.warn("delivering service logs", err)
		}
		jitter := time.Duration(mathrand.Int63n(int64(backoff/2) + 1))
		wait := backoff + jitter
		if wait > 30*time.Second {
			wait = 30 * time.Second
		}
		if backoff < 30*time.Second {
			backoff *= 2
			if backoff > 30*time.Second {
				backoff = 30 * time.Second
			}
		}
		select {
		case <-l.ctx.Done():
			return
		case <-l.reconfigure:
		case <-time.After(wait):
		}
	}
}

func encodeLogBatch(batch []queuedLog) []byte {
	var body bytes.Buffer
	size := 0
	for _, q := range batch {
		size += len(q.line) + 1
	}
	body.Grow(size)
	for _, q := range batch {
		body.Write(q.line)
		body.WriteByte('\n')
	}
	return body.Bytes()
}

func (l *logCapture) uploadPayload(base string, account int, payload []byte) error {
	endpoint, err := url.Parse(base + "/insert/jsonline")
	if err != nil {
		return err
	}
	query := endpoint.Query()
	query.Set("_msg_field", "_msg")
	query.Set("_time_field", "_time")
	// namespace_id stays a plain field. The tenant, not the stream, separates namespaces.
	// source is app for cell logs, build for build output, and http for edge access logs.
	query.Set("_stream_fields", "service_id,stream,source")
	endpoint.RawQuery = query.Encode()
	ctx, cancel := context.WithTimeout(l.ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/stream+json")
	req.Header.Set("AccountID", strconv.Itoa(account))
	req.Header.Set("ProjectID", "0")
	res, err := l.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	if res.StatusCode >= 400 && res.StatusCode < 500 && res.StatusCode != http.StatusRequestTimeout && res.StatusCode != http.StatusTooManyRequests {
		return fmt.Errorf("%w: %s", errLogsRejected, res.Status)
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return fmt.Errorf("VictoriaLogs returned %s", res.Status)
	}
	return nil
}

var errLogsRejected = errors.New("VictoriaLogs rejected the batch")

// buildLogMeta is who a build line belongs to. AllowZero is only for runtime
// template builds, which are operator output and go to VictoriaLogs account 0.
type buildLogMeta struct {
	CommandLabel     string
	AccountID        int
	AllowZero        bool
	NamespaceID      string
	ServiceID        string
	ServiceName      string
	ReleaseID        string
	RuntimeID        string
	RuntimeVersionID string
	RunnerID         string
}

type buildLogRecord struct {
	Message          string `json:"_msg"`
	Time             string `json:"_time"`
	NamespaceID      string `json:"namespace_id,omitempty"`
	ServiceID        string `json:"service_id,omitempty"`
	ServiceName      string `json:"service_name,omitempty"`
	ReleaseID        string `json:"release_id,omitempty"`
	RuntimeID        string `json:"runtime_id,omitempty"`
	RuntimeVersionID string `json:"runtime_version_id,omitempty"`
	RunnerID         string `json:"runner_id,omitempty"`
	Stream           string `json:"stream"`
	Source           string `json:"source"`
	Level            string `json:"level"`
	LogID            string `json:"log_id"`
	Truncated        bool   `json:"truncated,omitempty"`
}

// writeText queues build output. Lines in one call keep their order even when
// they share a timestamp, by spacing _time one nanosecond apart.
func (l *logCapture) writeText(meta buildLogMeta, text string) {
	if l == nil || text == "" {
		return
	}
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	lines := strings.Split(text, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	now := time.Now()
	for i, line := range lines {
		message, truncated := limitLogMessage(line)
		if truncated {
			l.truncated.Add(1)
		}
		record := buildLogRecord{
			Message: message, Time: now.Add(time.Duration(i)).UTC().Format(time.RFC3339Nano),
			NamespaceID: meta.NamespaceID, ServiceID: meta.ServiceID, ServiceName: meta.ServiceName,
			ReleaseID: meta.ReleaseID, RuntimeID: meta.RuntimeID, RuntimeVersionID: meta.RuntimeVersionID,
			RunnerID: meta.RunnerID, Stream: "combined", Source: "build", Level: "info",
			LogID:     meta.RunnerID + ":" + l.boot + ":" + strconv.FormatUint(l.seq.Add(1), 10),
			Truncated: truncated,
		}
		encoded, err := json.Marshal(record)
		if err != nil {
			continue
		}
		l.enqueueLine(encoded, meta.AccountID, meta.AllowZero)
	}
}

// lineLog forwards complete lines of a build's combined stdout and stderr.
type lineLog struct {
	mu   sync.Mutex
	rest []byte
	emit func(string)
}

func (w *lineLog) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.rest = append(w.rest, p...)
	if i := bytes.LastIndexByte(w.rest, '\n'); i >= 0 {
		chunk := string(w.rest[:i+1])
		w.rest = append([]byte(nil), w.rest[i+1:]...)
		w.emit(chunk)
	}
	if len(w.rest) > maxLogMessageBytes {
		w.emit(string(w.rest[:maxLogMessageBytes]))
		w.rest = nil
	}
	return len(p), nil
}

func (w *lineLog) flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.rest) == 0 {
		return
	}
	w.emit(string(w.rest))
	w.rest = nil
}

// runStream runs a host command and queues its output as it is written.
// Internal runtime-build errors include a bounded tail of that output.
func (a *Agent) runStream(meta buildLogMeta, name string, args ...string) error {
	return a.execLogged(meta, nil, name, args...)
}

// runCapture is runStream plus a copy of the output for the caller. The copy is
// not what gets sent: lines are queued while the command is still running.
func (a *Agent) runCapture(meta buildLogMeta, name string, args ...string) (string, error) {
	var buf bytes.Buffer
	err := a.execLogged(meta, &buf, name, args...)
	return buf.String(), err
}

func (a *Agent) execLogged(meta buildLogMeta, keep *bytes.Buffer, name string, args ...string) error {
	runtimeCommand := meta.AllowZero && meta.RuntimeVersionID != ""
	display, script := runtimeCommandDetails(name, args)
	if meta.CommandLabel != "" {
		display = meta.CommandLabel + ": " + display
	}
	started := time.Now()
	if runtimeCommand && a != nil {
		a.logs.writeText(meta, "command START: "+display)
		if script != "" {
			label := meta.CommandLabel
			if label == "" {
				label = "shell script"
			}
			for i, line := range strings.Split(script, "\n") {
				a.logs.writeText(meta, fmt.Sprintf("script [%s] %04d | %s", label, i+1, line))
			}
		}
	}
	cmd := exec.Command(name, args...)
	var outputTail string
	out := &lineLog{emit: func(chunk string) {
		if runtimeCommand {
			outputTail = runtimeOutputTail(outputTail, chunk)
		}
		if keep != nil {
			keep.WriteString(chunk)
		}
		if a != nil && a.logs != nil {
			a.logs.writeText(meta, chunk)
		}
	}}
	cmd.Stdout, cmd.Stderr = out, out
	err := cmd.Run()
	out.flush()
	result := commandError(name, err)
	if result != nil && runtimeCommand && strings.TrimSpace(outputTail) != "" {
		result = fmt.Errorf("%w; last command output (up to %d bytes):\n%s", result, runtimeFailureOutputBytes, strings.TrimSpace(outputTail))
	}
	if runtimeCommand && a != nil {
		if result != nil {
			a.logs.writeText(meta, fmt.Sprintf("command FAILED after %s: %s: %s", time.Since(started).Round(time.Millisecond), display, result))
		} else {
			a.logs.writeText(meta, fmt.Sprintf("command DONE in %s: %s", time.Since(started).Round(time.Millisecond), display))
		}
	}
	return result
}

// exitStatusError keeps a command's exit status available without changing the
// message operators already see in the build log.
type exitStatusError struct {
	name string
	code int
	err  error
}

func (e *exitStatusError) Error() string {
	return fmt.Sprintf("%s failed (exit status %d)", e.name, e.code)
}

func (e *exitStatusError) Unwrap() error { return e.err }

func commandError(name string, err error) error {
	if err == nil {
		return nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return &exitStatusError{name: name, code: exit.ExitCode(), err: err}
	}
	return fmt.Errorf("%s failed: %s", name, err.Error())
}

// commandExitCode is the process exit status of a commandError result.
func commandExitCode(err error) (int, bool) {
	if err == nil {
		return 0, true
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), true
	}
	return 0, false
}

func limitLogMessage(message string) (string, bool) {
	if len(message) <= maxLogMessageBytes {
		return message, false
	}
	// Cut before a character split by the limit, never further: invalid bytes elsewhere stay.
	cut := maxLogMessageBytes
	for i := 1; i < utf8.UTFMax && cut > 0 && !utf8.RuneStart(message[cut]); i++ {
		cut--
	}
	return message[:cut], true
}

func (l *logCapture) warn(message string, err error) {
	l.warnMu.Lock()
	defer l.warnMu.Unlock()
	if time.Since(l.lastWarn) < time.Minute {
		return
	}
	l.lastWarn = time.Now()
	l.log.Warn(message, "error", err)
}

var syslogLevels = [...]string{"emerg", "alert", "crit", "error", "warning", "notice", "info", "debug"}

// parseSyslog accepts the RFC5424 format emitted by modern FreeBSD syslogd and the
// traditional RFC3164 format. Unknown input is retained verbatim rather than discarded.
func parseSyslog(datagram []byte) (string, string) {
	raw := strings.TrimRight(string(datagram), "\x00\r\n")
	pri, rest, ok := parsePriority(raw)
	if !ok {
		return raw, "info"
	}
	level := syslogLevels[pri&7]
	if version, tail, ok := nextSyslogField(rest); ok && version == "1" {
		for range 5 { // timestamp, hostname, app-name, procid, msgid
			_, tail, ok = nextSyslogField(tail)
			if !ok {
				return raw, level
			}
		}
		if tail == "-" {
			return "", level
		}
		if strings.HasPrefix(tail, "- ") {
			return tail[2:], level
		}
		if strings.HasPrefix(tail, "[") {
			if message, ok := afterStructuredData(tail); ok {
				return message, level
			}
		}
		return raw, level
	}
	// RFC3164 begins with a fixed-width "Mmm dd hh:mm:ss" timestamp.
	if len(rest) >= 16 && validRFC3164Timestamp(rest[:15]) && rest[15] == ' ' {
		_, tail, ok := nextSyslogField(rest[16:]) // hostname
		if !ok {
			return raw, level
		}
		if colon := strings.Index(tail, ": "); colon >= 0 {
			return tail[colon+2:], level
		}
		return tail, level
	}
	return raw, level
}

func parsePriority(s string) (int, string, bool) {
	if len(s) < 3 || s[0] != '<' {
		return 0, s, false
	}
	end := strings.IndexByte(s, '>')
	if end < 2 || end > 4 {
		return 0, s, false
	}
	pri, err := strconv.Atoi(s[1:end])
	if err != nil || pri < 0 || pri > 191 {
		return 0, s, false
	}
	return pri, s[end+1:], true
}

func nextSyslogField(s string) (string, string, bool) {
	i := strings.IndexByte(s, ' ')
	if i <= 0 {
		return "", s, false
	}
	return s[:i], s[i+1:], true
}

func afterStructuredData(s string) (string, bool) {
	depth, escaped := 0, false
	for i, r := range s {
		if escaped {
			escaped = false
			continue
		}
		if r == '\\' {
			escaped = true
			continue
		}
		switch r {
		case '[':
			depth++
		case ']':
			depth--
			if depth == 0 {
				if len(s) == i+1 {
					return "", true
				}
				if s[i+1] == '[' {
					continue
				}
				if s[i+1] == ' ' {
					return s[i+2:], true
				}
				return "", false
			}
		}
	}
	return "", false
}

func validRFC3164Timestamp(s string) bool {
	if len(s) != 15 || s[3] != ' ' || s[6] != ' ' || s[9] != ':' || s[12] != ':' {
		return false
	}
	return strings.Contains("JanFebMarAprMayJunJulAugSepOctNovDec", s[:3])
}
