package agent

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"angelcloud/backend/api"
	runnerv1 "angelcloud/backend/api/runner/v1"
	"google.golang.org/protobuf/proto"
)

func TestGRPCConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "runner.json")
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"backend_url":"http://127.0.0.1:3000","name":"vm1"}`)
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("a runner without grpc_target was accepted")
	}
	write(`{"backend_url":"http://127.0.0.1:3000","name":"vm1","grpc_target":"10.67.67.1:7443"}`)
	if cfg, err := LoadConfig(path); err != nil || !cfg.GRPCPlaintext {
		t.Fatal("omitted transport must default to plaintext", err)
	}
	write(`{"backend_url":"http://127.0.0.1:3000","name":"vm1","grpc_target":"10.67.67.1:7443","grpc_plaintext":false}`)
	if cfg, err := LoadConfig(path); err != nil || cfg.GRPCPlaintext {
		t.Fatal("explicit TLS selection was lost", err)
	} else {
		body, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		write(string(body))
		if reloaded, err := LoadConfig(path); err != nil || reloaded.GRPCPlaintext {
			t.Fatal("TLS selection was lost on configuration round trip", err)
		}
	}
	write(`{"backend_url":"http://127.0.0.1:3000","name":"vm1","grpc_target":"10.0.0.8:443","grpc_plaintext":true}`)
	if cfg, err := LoadConfig(path); err != nil || !cfg.GRPCPlaintext {
		t.Fatal("explicit plaintext to a private host was rejected", err)
	}
	write(`{"backend_url":"http://127.0.0.1:3000","name":"vm1","grpc_target":"backend.example"}`)
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("target without a port was accepted")
	}
	write(`{"backend_url":"http://127.0.0.1:3000","name":"vm1","grpc_target":"127.0.0.1:7443","grpc_plaintext":true}`)
	cfg, err := LoadConfig(path)
	if err != nil || cfg.GRPCTarget != "127.0.0.1:7443" || !cfg.GRPCPlaintext {
		t.Fatal(err, cfg)
	}
}

func TestSnapshotFromProto(t *testing.T) {
	ok, err := snapshotFromProto(&runnerv1.Snapshot{
		Revision: 3,
		Runner:   &runnerv1.RunnerIdentity{Id: "r", Name: "vm1"},
		Cells: []*runnerv1.Cell{{
			Id: "c", DesiredState: runnerv1.CellState_CELL_STATE_RUNNING, Env: map[string]string{"PORT": "3000"},
		}},
	}, "r")
	if err != nil || ok.Cells[0].DesiredState != "running" || ok.Cells[0].Env["PORT"] != "3000" {
		t.Fatal(err, ok)
	}
	_, err = snapshotFromProto(&runnerv1.Snapshot{
		Revision: 3,
		Runner:   &runnerv1.RunnerIdentity{Id: "r"},
		Cells:    []*runnerv1.Cell{{Id: "c", DesiredState: 99}},
	}, "r")
	if err == nil {
		t.Fatal("unknown cell state was accepted")
	}
	_, err = snapshotFromProto(&runnerv1.Snapshot{Revision: 3, Runner: &runnerv1.RunnerIdentity{Id: "other"}}, "r")
	if err == nil {
		t.Fatal("foreign snapshot was accepted")
	}
}

func TestSnapshotAssembly(t *testing.T) {
	snap := &runnerv1.Snapshot{Revision: 4, Runner: &runnerv1.RunnerIdentity{Id: "r", Name: "vm1"}}
	body, err := proto.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	var asm snapAssembly
	if len(body) < 2 {
		t.Fatal("snapshot is too small to split")
	}
	got, err := asm.add(&runnerv1.SnapshotPart{SnapshotId: "a", Revision: 4, Index: 0, Count: 2, Payload: body[:1]})
	if err != nil || got != nil {
		t.Fatal(err, got)
	}
	got, err = asm.add(&runnerv1.SnapshotPart{SnapshotId: "b", Revision: 9, Index: 0, Count: 1, Payload: body})
	if err != nil || got == nil || got.GetRevision() != 4 {
		t.Fatal("replacement part set was not assembled", err, got)
	}
	var again snapAssembly
	if _, err := again.add(&runnerv1.SnapshotPart{SnapshotId: "a", Revision: 4, Index: 0, Count: 2, Payload: body[:1]}); err != nil {
		t.Fatal(err)
	}
	again.reset()
	got, err = again.add(&runnerv1.SnapshotPart{SnapshotId: "a", Revision: 4, Index: 1, Count: 2, Payload: body[1:]})
	if err != nil || got != nil {
		t.Fatal("a discarded partial snapshot was applied", err, got)
	}
}

func TestStatusReport(t *testing.T) {
	rep, key, err := statusReport("/internal/cells/cell1/status", api.CellStatus{ActualState: "running", Ready: true})
	if err != nil || key != "cell:cell1" || rep.GetCell().GetActualState() != runnerv1.CellState_CELL_STATE_RUNNING {
		t.Fatal(err, key, rep)
	}
	_, _, err = statusReport("/internal/cells/cell1/status", api.CellStatus{ActualState: "asleep"})
	if err == nil {
		t.Fatal("unknown cell report was accepted")
	}
	rep, key, err = statusReport("/internal/git-stores/svc1/status", api.GitStatus{Generation: 3})
	if err != nil || key != "git:svc1" || rep.GetGit().GetGeneration() != 3 {
		t.Fatal(err, key, rep)
	}
	rep, _, err = statusReport("/internal/runtime-versions/rt1/status", map[string]any{"destroyed": true})
	if err != nil || !rep.GetRuntime().GetDestroyed() || rep.GetRuntime().GetStatus() != runnerv1.RuntimeState_RUNTIME_STATE_UNSPECIFIED {
		t.Fatal(err, rep)
	}
}

func TestMutationJournal(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "journal")
	j := loadJournal(path)
	secret := "super-secret-bytes"
	fp := fileFingerprint(&runnerv1.FileOperation{Op: runnerv1.FileOp_FILE_OP_WRITE, Path: "a", Content: secret})
	if _, run := j.begin("req", fp); !run {
		t.Fatal("first attempt should run")
	}
	j.finish("req", api.FileResponse{Status: 200, Revision: "rev"})
	resp, run := j.begin("req", fp)
	if run || resp.Status != 200 || resp.Revision != "rev" {
		t.Fatalf("replay = %+v run=%v", resp, run)
	}
	resp, run = j.begin("req", "other")
	if run || resp.Status != 409 {
		t.Fatalf("fingerprint mismatch = %+v", resp)
	}
	again := loadJournal(path)
	resp, run = again.begin("req", fp)
	if run || resp.Revision != "rev" {
		t.Fatal("journal did not persist", resp, run)
	}
	stored, err := os.ReadFile(path)
	if err != nil || bytes.Contains(stored, []byte(secret)) {
		t.Fatal("journal stored file bytes", err)
	}
	open := loadJournal(filepath.Join(dir, "open"))
	if _, run := open.begin("half", fp); !run {
		t.Fatal()
	}
	reloaded := loadJournal(filepath.Join(dir, "open"))
	resp, run = reloaded.begin("half", fp)
	if run || resp.Status != 409 || !strings.Contains(resp.Error, "unknown") {
		t.Fatalf("incomplete journal = %+v run=%v", resp, run)
	}
}
