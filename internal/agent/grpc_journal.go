package agent

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"sync"

	"angelcloud/backend/api"
	runnerv1 "angelcloud/backend/api/runner/v1"
)

const journalCap = 200

type journalRecord struct {
	ID          string `json:"id"`
	Fingerprint string `json:"fingerprint"`
	Done        bool   `json:"done"`
	Status      int    `json:"status,omitempty"`
	Error       string `json:"error,omitempty"`
	Revision    string `json:"revision,omitempty"`
}

// mutationJournal records a change before it runs and its terminal result after.
// It stores no file bytes and no secrets. An intent without a result is not run again.
type mutationJournal struct {
	mu      sync.Mutex
	path    string
	entries []journalRecord
}

func loadJournal(path string) *mutationJournal {
	j := &mutationJournal{path: path}
	b, err := os.ReadFile(path)
	if err != nil {
		return j
	}
	_ = json.Unmarshal(b, &j.entries)
	return j
}

func (j *mutationJournal) begin(id, fingerprint string) (api.FileResponse, bool) {
	if j == nil || id == "" {
		return api.FileResponse{}, true
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	for i := range j.entries {
		if j.entries[i].ID != id {
			continue
		}
		if j.entries[i].Fingerprint != fingerprint {
			return api.FileResponse{Status: 409, Error: "This request does not match the recorded operation."}, false
		}
		if !j.entries[i].Done {
			return api.FileResponse{Status: 409, Error: "The outcome of this change is unknown. Refresh before trying again."}, false
		}
		return api.FileResponse{Status: j.entries[i].Status, Error: j.entries[i].Error, Revision: j.entries[i].Revision}, false
	}
	j.entries = append(j.entries, journalRecord{ID: id, Fingerprint: fingerprint})
	j.trim()
	_ = j.save()
	return api.FileResponse{}, true
}

func (j *mutationJournal) finish(id string, resp api.FileResponse) {
	if j == nil || id == "" {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	for i := range j.entries {
		if j.entries[i].ID != id || j.entries[i].Done {
			continue
		}
		j.entries[i].Done = true
		j.entries[i].Status = resp.Status
		j.entries[i].Error = resp.Error
		j.entries[i].Revision = resp.Revision
		_ = j.save()
		return
	}
}

func (j *mutationJournal) trim() {
	if len(j.entries) <= journalCap {
		return
	}
	drop := len(j.entries) - journalCap
	kept := j.entries[:0]
	for _, entry := range j.entries {
		if drop > 0 && entry.Done {
			drop--
			continue
		}
		kept = append(kept, entry)
	}
	j.entries = kept
}

func (j *mutationJournal) save() error {
	if j.path == "" {
		return nil
	}
	b, err := json.Marshal(j.entries)
	if err != nil {
		return err
	}
	return os.WriteFile(j.path, b, 0o600)
}

func fileFingerprint(op *runnerv1.FileOperation) string {
	sum := sha256.Sum256([]byte(op.GetContent()))
	return fmt.Sprintf("%s\n%s\n%s\n%t\n%s\n%x", op.GetOp().String(), op.GetPath(), op.GetDestination(), op.GetReplace(), op.GetRevision(), sum[:])
}

func mutatingFile(op runnerv1.FileOp) bool {
	switch op {
	case runnerv1.FileOp_FILE_OP_WRITE, runnerv1.FileOp_FILE_OP_MKDIR, runnerv1.FileOp_FILE_OP_CREATE,
		runnerv1.FileOp_FILE_OP_RENAME, runnerv1.FileOp_FILE_OP_MOVE, runnerv1.FileOp_FILE_OP_COPY,
		runnerv1.FileOp_FILE_OP_DELETE, runnerv1.FileOp_FILE_OP_UPLOAD,
		runnerv1.FileOp_FILE_OP_DELETE_MANY, runnerv1.FileOp_FILE_OP_MULTIPART_CREATE,
		runnerv1.FileOp_FILE_OP_PART, runnerv1.FileOp_FILE_OP_COMPLETE, runnerv1.FileOp_FILE_OP_ABORT:
		return true
	default:
		return false
	}
}
