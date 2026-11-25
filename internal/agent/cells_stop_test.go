package agent

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	runnerv1 "angelcloud/backend/api/runner/v1"

	"angelcloud/backend/api"
)

// stopTestAgent is an agent whose jail removals block until released, with zfs faked to
// succeed (so a runtime template "exists") and jls to fail (no jail is running).
func stopTestAgent(t *testing.T) (*Agent, chan error, *atomic.Int32) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"zfs": "exit 0", "jls": "exit 1", "true": "exit 0"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	a := New(&Config{
		StateFile:   filepath.Join(dir, "state.json"),
		JailConfDir: filepath.Join(dir, "jails"),
		DNSConfFile: filepath.Join(dir, "dns.conf"),
		DNSControl:  "true",
		ZFSPrefix:   "test",
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	a.state = &state{Cells: map[string]*localCell{}, Builds: map[string]int{}}
	release := make(chan error)
	var calls atomic.Int32
	a.removeJailFunc = func(id string, gen, index int) error {
		calls.Add(1)
		return <-release
	}
	return a, release, &calls
}

func stopTestSnap(desired string) *api.WatchResponse {
	return &api.WatchResponse{
		Runner:   api.Runner{ID: "r1", JailSubnet: "100.96.1.0/24"},
		Runtimes: []api.RuntimeVersion{{ID: "rv", Snapshot: "templates/x/v1@ready"}},
		Cells: []api.Cell{{
			ID: "c1", ServiceID: "s1", ServiceName: "web", DesiredState: desired,
			RuntimeVersion: "rv", CommitSHA: "abc", Port: 8080,
		}},
	}
}

func reconcileCellsLocked(t *testing.T, a *Agent, snap *api.WatchResponse) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.mu.Lock()
		defer a.mu.Unlock()
		a.snap = snap
		a.reconcileCells(context.Background(), snap)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("reconcile waited for a cell to stop")
	}
}

func waitKick(t *testing.T, a *Agent) {
	t.Helper()
	select {
	case <-a.reconcileKick:
	case <-time.After(10 * time.Second):
		t.Fatal("no reconcile was requested after the stop")
	}
}

func TestStopRunsOffTheLock(t *testing.T) {
	a, release, calls := stopTestAgent(t)
	a.setRepoUsage(map[string]api.RepoDisk{"ns": {Used: 7}})
	a.state.Cells["c1"] = &localCell{Index: 1, Generation: 3, Service: "s1"}

	reconcileCellsLocked(t, a, stopTestSnap("stopped"))

	// The removal is blocked, but the lock is free and heartbeats don't need it anyway.
	a.mu.Lock()
	hbDone := make(chan *runnerv1.RunnerToBackend, 1)
	go func() { hbDone <- a.heartbeatMsg() }()
	select {
	case hb := <-hbDone:
		if hb.GetHeartbeat().GetRepoUsage().GetByNamespace()["ns"].GetUsed() != 7 {
			t.Fatalf("heartbeat = %v", hb)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("heartbeat waited for a.mu")
	}
	lc := a.state.Cells["c1"]
	if lc == nil || !lc.Stopping {
		t.Fatalf("cell while stopping = %+v", lc)
	}
	if n, _ := a.state.freeIndex(); n == 1 {
		t.Fatal("a stopping cell's index was handed out")
	}
	if a.reported["c1"].ActualState != "stopping" {
		t.Fatalf("reported %+v", a.reported["c1"])
	}
	a.mu.Unlock()

	if msg := a.startShell(&runnerv1.OpenShell{CellId: "c1"}); msg != "This cell isn't running." {
		t.Fatalf("shell to a stopping cell: %q", msg)
	}

	// Another pass while the stop runs doesn't start a second one.
	reconcileCellsLocked(t, a, stopTestSnap("stopped"))

	release <- nil
	waitKick(t, a)
	a.mu.Lock()
	defer a.mu.Unlock()
	if calls.Load() != 1 {
		t.Fatalf("jail removed %d times", calls.Load())
	}
	if a.state.Cells["c1"] != nil || a.stopping["c1"] {
		t.Fatalf("cell left after its stop: %+v", a.state.Cells["c1"])
	}
	if a.reported["c1"].ActualState != "stopped" {
		t.Fatalf("reported %+v", a.reported["c1"])
	}
	saved, err := loadState(a.cfg.StateFile)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Cells["c1"] != nil {
		t.Fatal("the saved state still has the cell")
	}
}

func TestStoppingCellNotRestartedUntilStopped(t *testing.T) {
	a, release, calls := stopTestAgent(t)
	a.state.Cells["c1"] = &localCell{Index: 4, Generation: 2, Service: "s1"}
	reconcileCellsLocked(t, a, stopTestSnap("stopped"))

	// Wanted again before the old jail is gone: left alone.
	reconcileCellsLocked(t, a, stopTestSnap("running"))
	a.mu.Lock()
	lc := a.state.Cells["c1"]
	if lc == nil || !lc.Stopping || lc.Generation != 2 || lc.Index != 4 {
		t.Fatalf("stopping cell changed: %+v", lc)
	}
	if st := a.reported["c1"].ActualState; st != "stopping" {
		t.Fatalf("reported %q while stopping", st)
	}
	a.mu.Unlock()

	release <- nil
	waitKick(t, a)
	a.mu.Lock()
	defer a.mu.Unlock()
	if calls.Load() != 1 || a.state.Cells["c1"] != nil {
		t.Fatalf("after stop: calls %d, cell %+v", calls.Load(), a.state.Cells["c1"])
	}
	if _, ok := a.reported["c1"]; ok {
		t.Fatalf("a cell wanted again was reported %+v", a.reported["c1"])
	}
}

// A cell saved as stopping is stopped again after a restart, even if it is wanted again.
func TestStoppingCellResumedAfterRestart(t *testing.T) {
	a, release, calls := stopTestAgent(t)
	a.state.Cells["c1"] = &localCell{Index: 2, Generation: 5, Service: "s1", Stopping: true}
	reconcileCellsLocked(t, a, stopTestSnap("running"))
	release <- nil
	waitKick(t, a)
	a.mu.Lock()
	defer a.mu.Unlock()
	if calls.Load() != 1 || a.state.Cells["c1"] != nil {
		t.Fatalf("calls %d, cell %+v", calls.Load(), a.state.Cells["c1"])
	}
}

func TestFailedStopRetriedNextPass(t *testing.T) {
	a, release, calls := stopTestAgent(t)
	a.state.Cells["c1"] = &localCell{Index: 1, Generation: 1, Service: "s1"}
	reconcileCellsLocked(t, a, stopTestSnap("stopped"))
	release <- errors.New("jail -r failed")
	// The failure leaves the cell stopping; wait until the goroutine let go of it.
	deadline := time.Now().Add(10 * time.Second)
	for {
		a.mu.Lock()
		busy := a.stopping["c1"]
		lc := a.state.Cells["c1"]
		a.mu.Unlock()
		if !busy {
			if lc == nil || !lc.Stopping {
				t.Fatalf("failed stop: %+v", lc)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("stop never finished")
		}
		time.Sleep(10 * time.Millisecond)
	}
	reconcileCellsLocked(t, a, stopTestSnap("stopped"))
	release <- nil
	waitKick(t, a)
	if calls.Load() != 2 {
		t.Fatalf("jail removed %d times", calls.Load())
	}
}

// A stop still waiting for a slot gives up on shutdown and is left for the next run.
func TestQueuedStopLeftForRestartOnShutdown(t *testing.T) {
	a, _, calls := stopTestAgent(t)
	a.stopSlots = make(chan struct{}) // no free slot
	a.state.Cells["c1"] = &localCell{Index: 1, Generation: 1, Service: "s1"}
	ctx, cancel := context.WithCancel(context.Background())
	a.mu.Lock()
	snap := stopTestSnap("stopped")
	a.snap = snap
	a.reconcileCells(ctx, snap)
	a.mu.Unlock()
	cancel()
	a.stops.Wait()
	if calls.Load() != 0 {
		t.Fatal("a queued stop ran after shutdown")
	}
	if lc := a.state.Cells["c1"]; lc == nil || !lc.Stopping {
		t.Fatalf("cell %+v", lc)
	}
}
