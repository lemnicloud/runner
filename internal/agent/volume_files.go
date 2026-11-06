package agent

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"angelcloud/backend/api"
	"github.com/coder/websocket"
)

func (a *Agent) volumeFileLock(id string) *sync.Mutex {
	v, _ := a.fileLocks.LoadOrStore(id, &sync.Mutex{})
	return v.(*sync.Mutex)
}
func (a *Agent) fileLoop(ctx context.Context) {
	slots := make(chan struct{}, 16)
	for ctx.Err() == nil {
		var offer api.FileOffer
		status, err := a.client.call(ctx, http.MethodGet, "/internal/file-operations", nil, &offer)
		if err != nil {
			if ctx.Err() == nil {
				a.log.Warn("file poll failed", "error", err)
				sleep(ctx, 3*time.Second)
			}
			continue
		}
		if status == 204 || offer.ID == "" {
			continue
		}
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			return
		}
		go func() { defer func() { <-slots }(); a.attachFile(ctx, offer) }()
	}
}

type fileBodyReader struct {
	wire    *api.FileWire
	pending []byte
	ended   bool
	onEnd   func()
}

func (r *fileBodyReader) Read(b []byte) (int, error) {
	for len(r.pending) == 0 {
		if r.ended {
			return 0, io.EOF
		}
		kind, data, e := r.wire.Read()
		if e != nil {
			return 0, e
		}
		switch kind {
		case api.FileData:
			r.pending = data
		case api.FileEnd:
			r.ended = true
			if r.onEnd != nil {
				r.onEnd()
			}
		case api.FileHeartbeat:
		default:
			return 0, failFile(400, "Invalid upload stream.")
		}
	}
	n := copy(b, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}
func (a *Agent) attachFile(parent context.Context, offer api.FileOffer) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	dialCtx, stop := context.WithTimeout(ctx, 20*time.Second)
	conn, _, err := websocket.Dial(dialCtx, strings.Replace(a.client.base, "http", "ws", 1)+"/internal/file-operations/"+offer.ID, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": []string{a.client.tokenValue()}}})
	stop()
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(128 << 10)
	wire := &api.FileWire{Conn: websocket.NetConn(ctx, conn, websocket.MessageBinary)}
	// Heartbeats keep long scans/copies alive; cancellation closes the transport.
	go func() {
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if wire.Write(api.FileHeartbeat, nil) != nil {
					cancel()
					return
				}
			}
		}
	}()
	req := offer.Request
	monitor := func() {
		for {
			kind, _, err := wire.Read()
			if err != nil || kind != api.FileHeartbeat {
				cancel()
				return
			}
		}
	}
	var upload *fileBodyReader
	if req.Op == "upload" {
		upload = &fileBodyReader{wire: wire, onEnd: func() { go monitor() }}
	} else {
		go monitor()
	}
	result, err := a.executeFile(ctx, offer, upload, wire)
	if err != nil {
		result = fileResult(err)
	}
	_ = wire.JSON(result)
}
func (a *Agent) executeFile(ctx context.Context, offer api.FileOffer, upload io.Reader, wire *api.FileWire) (api.FileResponse, error) {
	fs, release, err := a.prepareVolume(ctx, offer)
	if err != nil {
		return api.FileResponse{}, err
	}
	defer release()
	req := offer.Request
	switch req.Op {
	case "list":
		return fs.list(ctx, req)
	case "read":
		file, e := fs.read(req.Path)
		if e != nil {
			return api.FileResponse{}, e
		}
		defer file.Close()
		b, e := textContents(file)
		if e != nil {
			return api.FileResponse{}, e
		}
		return api.FileResponse{Status: 200, Content: string(b), Revision: revision(b)}, nil
	case "download":
		file, e := fs.read(req.Path)
		if e != nil {
			return api.FileResponse{}, e
		}
		defer file.Close()
		stat, e := file.Stat()
		if e != nil {
			return api.FileResponse{}, e
		}
		if e = wire.JSON(api.FileResponse{Status: 200, Size: stat.Size()}); e != nil {
			return api.FileResponse{}, e
		}
		e = wire.Send(io.LimitReader(file, stat.Size()))
		return api.FileResponse{Status: 200}, e
	case "upload":
		if upload == nil {
			return api.FileResponse{}, failFile(400, "Missing upload.")
		}
		err = fs.write(ctx, req.Path, upload, req.Replace, "")
		return fileResult(err), nil
	case "create":
		err = fs.write(ctx, req.Path, bytes.NewReader(nil), false, "")
	default:
		err = fs.mutate(ctx, req)
	}
	response := fileResult(err)
	if err == nil && req.Op == "write" {
		response.Revision = revision([]byte(req.Content))
	}
	return response, nil
}

// prepareVolume checks the snapshot, then locks and opens the volume filesystem.
// The returned function closes the filesystem and releases the lock.
func (a *Agent) prepareVolume(ctx context.Context, offer api.FileOffer) (*volumeFS, func(), error) {
	a.mu.Lock()
	valid := false
	if a.snap != nil {
		for _, v := range a.snap.Volumes {
			if v.ID == offer.Volume && v.NamespaceID == offer.Namespace && v.DesiredState != "deleted" {
				valid = true
				break
			}
		}
	}
	a.mu.Unlock()
	if !valid {
		return nil, nil, failFile(404, "This volume is not available on this runner.")
	}
	lock := a.volumeFileLock(offer.Volume)
	for !lock.TryLock() {
		if !sleep(ctx, 50*time.Millisecond) {
			return nil, nil, ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		lock.Unlock()
		return nil, nil, err
	}
	dir, err := zfsMountpoint(a.volumeDataset(offer.Namespace, offer.Volume))
	if err != nil {
		lock.Unlock()
		return nil, nil, failFile(503, "The volume filesystem is unavailable.")
	}
	fs, err := openVolumeFS(dir, svcUID)
	if err != nil {
		lock.Unlock()
		return nil, nil, err
	}
	return fs, func() { fs.root.Close(); lock.Unlock() }, nil
}
