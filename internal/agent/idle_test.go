package agent

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestIdleDeadlineEndsAtFirstWithoutProgress(t *testing.T) {
	ctx, stop := withIdleDeadline(context.Background(), time.Now().Add(40*time.Millisecond), time.Hour)
	defer stop()
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("never ended")
	}
	if !errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
		t.Fatalf("cause %v", context.Cause(ctx))
	}
}

func TestIdleDeadlineOutlivesFirstWhileTouched(t *testing.T) {
	start := time.Now()
	ctx, stop := withIdleDeadline(context.Background(), start.Add(60*time.Millisecond), 60*time.Millisecond)
	defer stop()
	// Progress every 20ms for well past the first deadline: still alive.
	for time.Since(start) < 300*time.Millisecond {
		touchIdle(ctx)
		time.Sleep(20 * time.Millisecond)
		if ctx.Err() != nil {
			t.Fatalf("ended after %v while touched", time.Since(start))
		}
	}
	// Then nothing moves: it ends about idle later.
	stopped := time.Now()
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("never ended once idle")
	}
	if waited := time.Since(stopped); waited < 40*time.Millisecond {
		t.Fatalf("ended %v after the last touch, before the idle time", waited)
	}
	if !errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
		t.Fatalf("cause %v", context.Cause(ctx))
	}
}

func TestIdleDeadlineStopAndParent(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	ctx, stop := withIdleDeadline(parent, time.Now().Add(time.Hour), time.Hour)
	defer stop()
	cancel()
	<-ctx.Done()
	if errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
		t.Fatal("a cancelled parent looked like an idle timeout")
	}
	// A context without a watch ignores touches.
	touchIdle(context.Background())
}
