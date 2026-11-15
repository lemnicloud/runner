package agent

import (
	"context"
	"io"
	"time"

	"angelcloud/backend/api"
	runnerv1 "angelcloud/backend/api/runner/v1"
)

func (a *Agent) runGRPCFile(parent context.Context, op *runnerv1.FileOperation) {
	if op == nil || op.GetRequestId() == "" {
		return
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	if _, loaded := a.fileStops.LoadOrStore(op.GetRequestId(), cancel); loaded {
		cancel()
		return
	}
	defer a.fileStops.Delete(op.GetRequestId())
	if op.GetDeadlineUnixMs() > 0 {
		deadline := time.UnixMilli(op.GetDeadlineUnixMs())
		var stop context.CancelFunc
		if streamsBody(op) || op.GetOp() == runnerv1.FileOp_FILE_OP_DOWNLOAD {
			// A transfer has until the deadline to start, then ends only after FileIdle with no
			// bytes moving: a large upload or download may take far longer than that in all.
			ctx, stop = withIdleDeadline(ctx, deadline, api.FileIdle)
		} else {
			ctx, stop = context.WithDeadline(ctx, deadline)
		}
		defer stop()
	}
	offer, err := offerFromProto(op)
	if err != nil {
		a.sendFileResult(ctx, op, fileResult(err))
		return
	}
	var resp api.FileResponse
	if mutatingFile(op.GetOp()) {
		cached, run := a.journal.begin(op.GetRequestId(), fileFingerprint(op))
		if !run {
			a.sendFileResult(ctx, op, cached)
			return
		}
		resp = a.execGRPCFile(ctx, offer, op)
		a.journal.finish(op.GetRequestId(), resp)
	} else {
		resp = a.execGRPCFile(ctx, offer, op)
	}
	// A transfer reports its result on its Transfer stream.
	if op.GetOp() != runnerv1.FileOp_FILE_OP_DOWNLOAD && !streamsBody(op) {
		a.sendFileResult(ctx, op, resp)
	}
}

// streamsBody reports whether an operation's bytes arrive over Transfer: a whole-file upload, or
// one part of a multipart upload. A part copied from another file (with a destination) doesn't.
func streamsBody(op *runnerv1.FileOperation) bool {
	return op.GetOp() == runnerv1.FileOp_FILE_OP_UPLOAD || (op.GetOp() == runnerv1.FileOp_FILE_OP_PART && op.GetDestination() == "")
}

func (a *Agent) execGRPCFile(ctx context.Context, offer api.FileOffer, op *runnerv1.FileOperation) api.FileResponse {
	if streamsBody(op) {
		// executeFile writes the streamed body as a whole file or as one part, by its op.
		return a.grpcUpload(ctx, offer, op)
	}
	switch op.GetOp() {
	case runnerv1.FileOp_FILE_OP_DOWNLOAD:
		a.grpcDownload(ctx, offer, op)
		return api.FileResponse{Status: 200}
	default:
		resp, err := a.executeFile(ctx, offer, nil)
		if err != nil {
			return fileResult(err)
		}
		return resp
	}
}

func (a *Agent) grpcUpload(ctx context.Context, offer api.FileOffer, op *runnerv1.FileOperation) api.FileResponse {
	client := a.dataClient()
	if client == nil {
		return api.FileResponse{Status: 503, Error: "The volume's runner is unavailable."}
	}
	stream, err := client.Transfer(ctx)
	if err != nil {
		return fileResult(err)
	}
	if err := stream.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Attach{Attach: a.transferAttach(op, runnerv1.TransferDirection_TRANSFER_DIRECTION_UPLOAD)}}); err != nil {
		return fileResult(err)
	}
	if _, err := stream.Recv(); err != nil {
		return fileResult(err)
	}
	pr, pw := io.Pipe()
	copyErr := make(chan error, 1)
	go func() {
		copyErr <- readUpload(ctx, stream, pw)
	}()
	resp, err := a.executeFile(ctx, offer, pr)
	_ = pr.Close()
	if err != nil {
		resp = fileResult(err)
	}
	if copyErr := <-copyErr; copyErr != nil && resp.Status < 400 {
		resp = fileResult(copyErr)
	}
	ok := resp.Status >= 200 && resp.Status < 300
	reason := runnerv1.ErrorReason_ERROR_REASON_UNSPECIFIED
	if !ok {
		reason = runnerv1.ErrorReason_ERROR_REASON_FAILED_PRECONDITION
	}
	_ = stream.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Result{Result: &runnerv1.TransferResult{
		RequestId: op.GetRequestId(), Ok: ok, Reason: reason, Message: resp.Error, Etag: resp.ETag, Size: resp.Size,
	}}})
	return resp
}

func readUpload(ctx context.Context, stream runnerv1.Runner_TransferClient, pw *io.PipeWriter) error {
	defer pw.Close()
	var off uint64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		msg, err := stream.Recv()
		if err != nil {
			return err
		}
		if chunk := msg.GetChunk(); chunk != nil {
			if len(chunk.GetData()) > api.FileChunk || chunk.GetOffset() != off {
				return failFile(400, "Invalid upload stream.")
			}
			if _, err := pw.Write(chunk.GetData()); err != nil {
				return err
			}
			touchIdle(ctx)
			off += uint64(len(chunk.GetData()))
			continue
		}
		if end := msg.GetEnd(); end != nil {
			if end.GetTotalBytes() != off {
				return failFile(400, "Invalid upload stream.")
			}
			return nil
		}
		if res := msg.GetResult(); res != nil && !res.GetOk() {
			return failFile(400, res.GetMessage())
		}
	}
}

// downloadSize is how many bytes a download sends: what is left after offset, capped by length
// when length is set.
func downloadSize(total, offset, length int64) int64 {
	size := max(total-max(offset, 0), 0)
	if length > 0 && length < size {
		size = length
	}
	return size
}

func (a *Agent) grpcDownload(ctx context.Context, offer api.FileOffer, op *runnerv1.FileOperation) {
	fail := func(err error) {
		client := a.dataClient()
		if client == nil {
			return
		}
		stream, dialErr := client.Transfer(ctx)
		if dialErr != nil {
			return
		}
		_ = stream.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Attach{Attach: a.transferAttach(op, runnerv1.TransferDirection_TRANSFER_DIRECTION_DOWNLOAD)}})
		_, _ = stream.Recv()
		resp := fileResult(err)
		_ = stream.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Result{Result: &runnerv1.TransferResult{
			RequestId: op.GetRequestId(), Ok: false, Reason: runnerv1.ErrorReason_ERROR_REASON_FAILED_PRECONDITION, Message: resp.Error,
		}}})
	}
	// The volume lock is held only to open the file. The open file keeps its contents while it
	// streams, even if it is replaced or deleted meanwhile, so a long download doesn't hold up
	// writes to the volume.
	fs, release, err := a.prepareVolume(ctx, offer, lockShared)
	if err != nil {
		fail(err)
		return
	}
	file, err := fs.openRange(offer.Request)
	if err != nil {
		release()
		fail(err)
		return
	}
	defer file.Close()
	stat, err := file.Stat()
	if err != nil {
		release()
		fail(err)
		return
	}
	etag, _ := fs.etagForOpen(offer.Request.Path, file)
	release()
	client := a.dataClient()
	if client == nil {
		return
	}
	stream, err := client.Transfer(ctx)
	if err != nil {
		return
	}
	if err := stream.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Attach{Attach: a.transferAttach(op, runnerv1.TransferDirection_TRANSFER_DIRECTION_DOWNLOAD)}}); err != nil {
		return
	}
	if _, err := stream.Recv(); err != nil {
		return
	}
	total := stat.Size()
	size := downloadSize(total, offer.Request.Offset, offer.Request.Length)
	if err := stream.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Header{Header: &runnerv1.TransferHeader{Size: size, Etag: etag, Total: &total}}}); err != nil {
		return
	}
	buf := make([]byte, api.FileChunk)
	var off uint64
	left := size
	for left > 0 {
		if int64(len(buf)) > left {
			buf = buf[:left]
		}
		n, err := file.Read(buf)
		if n > 0 {
			chunk := append([]byte(nil), buf[:n]...)
			if sendErr := stream.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Chunk{Chunk: &runnerv1.TransferChunk{Offset: off, Data: chunk}}}); sendErr != nil {
				return
			}
			touchIdle(ctx)
			off += uint64(n)
			left -= int64(n)
		}
		if err == io.EOF || left == 0 {
			break
		}
		if err != nil {
			_ = stream.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Result{Result: &runnerv1.TransferResult{
				RequestId: op.GetRequestId(), Ok: false, Reason: runnerv1.ErrorReason_ERROR_REASON_INTERNAL, Message: "The file operation failed.",
			}}})
			waitTransfer(stream)
			return
		}
	}
	// The caller cancels this RPC as soon as grpcDownload returns. Wait until the
	// backend has read the body first, or that cancel resets the stream and the
	// object comes back short.
	if err := stream.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_End{End: &runnerv1.TransferEnd{TotalBytes: off}}}); err != nil {
		return
	}
	waitTransfer(stream)
}

func waitTransfer(stream runnerv1.Runner_TransferClient) {
	for {
		if _, err := stream.Recv(); err != nil {
			return
		}
	}
}

func (a *Agent) transferAttach(op *runnerv1.FileOperation, dir runnerv1.TransferDirection) *runnerv1.TransferAttach {
	return &runnerv1.TransferAttach{
		RequestId: op.GetRequestId(), SessionGeneration: a.generation.Load(), Direction: dir, Nonce: op.GetNonce(),
	}
}

func (a *Agent) sendFileResult(ctx context.Context, op *runnerv1.FileOperation, resp api.FileResponse) {
	result := &runnerv1.FileResult{
		RequestId: op.GetRequestId(), SessionGeneration: a.generation.Load(),
		Accepted: true, Completed: true, HttpStatus: int32(resp.Status), Error: resp.Error,
		Total: int32(resp.Total), Content: resp.Content, Revision: resp.Revision, Size: resp.Size, Next: resp.Next,
		Etag: resp.ETag, UploadId: resp.UploadID, ModifiedUnixMs: resp.Modified.UnixMilli(),
	}
	for _, part := range resp.Parts {
		result.Parts = append(result.Parts, &runnerv1.FilePart{Number: int32(part.Number), Etag: part.ETag})
	}
	if resp.Status >= 400 {
		result.Completed = false
		result.Message = resp.Error
		result.Reason = runnerv1.ErrorReason_ERROR_REASON_FAILED_PRECONDITION
	}
	for _, entry := range resp.Entries {
		result.Entries = append(result.Entries, &runnerv1.FileEntryResult{
			Name: entry.Name, Type: entry.Type, Size: entry.Size, ModifiedUnixMs: entry.Modified.UnixMilli(),
		})
	}
	_ = a.sendControl(ctx, &runnerv1.RunnerToBackend{Body: &runnerv1.RunnerToBackend_FileResult{FileResult: result}})
}

func (a *Agent) cancelFile(id string) {
	if id == "" {
		return
	}
	if stop, ok := a.fileStops.Load(id); ok {
		stop.(context.CancelFunc)()
	}
}

func (a *Agent) cancelFiles() {
	a.fileStops.Range(func(_, stop any) bool {
		stop.(context.CancelFunc)()
		return true
	})
}

func offerFromProto(op *runnerv1.FileOperation) (api.FileOffer, error) {
	name, ok := fileOpName(op.GetOp())
	if !ok {
		return api.FileOffer{}, failFile(400, "Invalid file operation.")
	}
	if name == "part" && op.GetDestination() != "" {
		name = "part-copy"
	}
	return api.FileOffer{
		ID: op.GetRequestId(), Volume: op.GetVolumeId(), Namespace: op.GetNamespaceId(),
		Request: api.FileRequest{
			Op: name, Path: op.GetPath(), Destination: op.GetDestination(), Replace: op.GetReplace(),
			Revision: op.GetRevision(), Content: op.GetContent(), Sort: op.GetSort(), Desc: op.GetDesc(),
			Page: int(op.GetPage()), Cursor: op.GetCursor(), Parents: op.GetParents(),
			Offset: op.GetOffset(), Length: op.GetLength(), Recursive: op.GetRecursive(),
			Prefix: op.GetPrefix(), Delimiter: op.GetDelimiter(), MaxKeys: int(op.GetMaxKeys()),
			UploadID: op.GetUploadId(), PartNumber: int(op.GetPartNumber()), Paths: op.GetPaths(),
			DestinationVolume: op.GetDestinationVolumeId(), Parts: partsFromProto(op.GetParts()),
		},
	}, nil
}

func fileOpName(op runnerv1.FileOp) (string, bool) {
	switch op {
	case runnerv1.FileOp_FILE_OP_LIST:
		return "list", true
	case runnerv1.FileOp_FILE_OP_READ:
		return "read", true
	case runnerv1.FileOp_FILE_OP_WRITE:
		return "write", true
	case runnerv1.FileOp_FILE_OP_MKDIR:
		return "mkdir", true
	case runnerv1.FileOp_FILE_OP_CREATE:
		return "create", true
	case runnerv1.FileOp_FILE_OP_RENAME:
		return "rename", true
	case runnerv1.FileOp_FILE_OP_MOVE:
		return "move", true
	case runnerv1.FileOp_FILE_OP_COPY:
		return "copy", true
	case runnerv1.FileOp_FILE_OP_DELETE:
		return "delete", true
	case runnerv1.FileOp_FILE_OP_UPLOAD:
		return "upload", true
	case runnerv1.FileOp_FILE_OP_DOWNLOAD:
		return "download", true
	case runnerv1.FileOp_FILE_OP_STAT:
		return "stat", true
	case runnerv1.FileOp_FILE_OP_DELETE_MANY:
		return "delete-many", true
	case runnerv1.FileOp_FILE_OP_MULTIPART_CREATE:
		return "multipart-create", true
	case runnerv1.FileOp_FILE_OP_PART:
		return "part", true
	case runnerv1.FileOp_FILE_OP_COMPLETE:
		return "complete", true
	case runnerv1.FileOp_FILE_OP_ABORT:
		return "abort", true
	case runnerv1.FileOp_FILE_OP_LIST_PARTS:
		return "list-parts", true
	case runnerv1.FileOp_FILE_OP_LIST_UPLOADS:
		return "list-uploads", true
	default:
		return "", false
	}
}

func partsFromProto(parts []*runnerv1.FilePart) []api.FilePart {
	out := make([]api.FilePart, 0, len(parts))
	for _, part := range parts {
		out = append(out, api.FilePart{Number: int(part.GetNumber()), ETag: part.GetEtag()})
	}
	return out
}
