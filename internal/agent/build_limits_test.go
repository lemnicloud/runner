package agent

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"

	"angelcloud/backend/api"
	runnerv1 "angelcloud/backend/api/runner/v1"
)

func ptr(n int64) *int64 { return &n }

func TestBuildLimitsFor(t *testing.T) {
	quotas := []api.NamespaceQuota{
		{NamespaceID: "a", BuildSeconds: ptr(300), BuildBytes: ptr(1 << 30)},
		{NamespaceID: "b", BuildSeconds: ptr(0)},
		{NamespaceID: "c"},
	}
	a := buildLimitsFor(quotas, "a")
	if a.none() || a.timeLimit() != 5*time.Minute || *a.Bytes != 1<<30 {
		t.Errorf("a = %+v", a)
	}
	if !buildLimitsFor(quotas, "b").none() {
		t.Error("b should allow no builds")
	}
	c := buildLimitsFor(quotas, "c")
	if c.none() || c.timeLimit() != 0 || c.Bytes != nil {
		t.Errorf("c = %+v", c)
	}
	if l := buildLimitsFor(quotas, "missing"); l.none() || l.timeLimit() != 0 {
		t.Errorf("missing = %+v", l)
	}
	if !(buildLimits{Bytes: ptr(0)}).none() {
		t.Error("a zero disk quota should allow no builds")
	}
}

func TestBuildLimitMessages(t *testing.T) {
	for _, c := range []struct {
		err  error
		want string
	}{
		{&buildTimeoutError{Limit: 5 * time.Minute}, "The build took longer than 5 minutes."},
		{&buildTimeoutError{Limit: time.Minute}, "The build took longer than 1 minute."},
		{&buildTimeoutError{Limit: 90 * time.Second}, "The build took longer than 90 seconds."},
		{&buildTimeoutError{Limit: time.Second}, "The build took longer than 1 second."},
		{&buildDiskError{Bytes: 1 << 30}, "The build used more than 1 GB of disk outside /srv and the build cache."},
		{&buildDiskError{Bytes: 1536 << 20}, "The build used more than 1536 MB of disk outside /srv and the build cache."},
	} {
		if got := buildMessage(c.err); got != c.want {
			t.Errorf("buildMessage(%v) = %q, want %q", c.err, got, c.want)
		}
	}
}

func TestBuildCmdReturnsWhenBackgroundProcessHoldsOutput(t *testing.T) {
	old := buildWaitDelay
	buildWaitDelay = 200 * time.Millisecond
	t.Cleanup(func() { buildWaitDelay = old })
	var killed bool
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	cmd := newBuildCmd(ctx, func() { killed = true }, "/bin/sh", "-c", "sleep 5 & sleep 5")
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	start := time.Now()
	err := cmd.Run()
	if time.Since(start) > 3*time.Second {
		t.Fatalf("Run took %s", time.Since(start))
	}
	if err == nil || ctx.Err() == nil || !killed {
		t.Errorf("err = %v, ctx = %v, killed = %v", err, ctx.Err(), killed)
	}
}

func TestBuildCmdScriptLeavingBackgroundProcessIsNotAnError(t *testing.T) {
	old := buildWaitDelay
	buildWaitDelay = 200 * time.Millisecond
	t.Cleanup(func() { buildWaitDelay = old })
	cmd := newBuildCmd(context.Background(), nil, "/bin/sh", "-c", "sleep 5 &")
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	start := time.Now()
	err := cmd.Run()
	if time.Since(start) > 3*time.Second {
		t.Fatalf("Run took %s", time.Since(start))
	}
	if err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		t.Errorf("err = %v", err)
	}
}

func TestSnapshotCarriesBuildLimits(t *testing.T) {
	snap, err := snapshotFromProto(&runnerv1.Snapshot{Revision: 1, Runner: &runnerv1.RunnerIdentity{Id: "r1"}, Quotas: []*runnerv1.NamespaceQuota{
		{NamespaceId: "a", BuildSeconds: ptr(300), BuildBytes: ptr(1 << 30)},
		{NamespaceId: "b"},
	}}, "r1")
	if err != nil {
		t.Fatal(err)
	}
	a, b := buildLimitsFor(snap.Quotas, "a"), buildLimitsFor(snap.Quotas, "b")
	if a.Seconds == nil || *a.Seconds != 300 || a.Bytes == nil || *a.Bytes != 1<<30 || b.Seconds != nil || b.Bytes != nil {
		t.Errorf("a = %+v, b = %+v", a, b)
	}
}
