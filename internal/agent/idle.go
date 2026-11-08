package agent

import (
	"context"
	"sync"
	"time"
)

// An idle deadline: a context that ends when nothing has happened for a while, rather than at a
// fixed time. A file transfer gets the backend's operation deadline to attach and start, then
// each chunk moved pushes the end idle further out, so a long transfer keeps going while bytes
// flow and stops once they don't (see FileIdle in the backend's api package).

type idleWatch struct {
	mu    sync.Mutex
	timer *time.Timer
	idle  time.Duration
	done  bool
}

type idleKey struct{}

// withIdleDeadline returns a context that ends at first, unless touched before then; each touch
// moves the end to idle from now. Its cause, once ended, is context.DeadlineExceeded.
func withIdleDeadline(parent context.Context, first time.Time, idle time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(parent)
	w := &idleWatch{idle: idle}
	w.timer = time.AfterFunc(time.Until(first), func() {
		w.mu.Lock()
		w.done = true
		w.mu.Unlock()
		cancel(context.DeadlineExceeded)
	})
	ctx = context.WithValue(ctx, idleKey{}, w)
	return ctx, func() {
		w.timer.Stop()
		cancel(context.Canceled)
	}
}

// touchIdle records progress on ctx's idle deadline, if it has one.
func touchIdle(ctx context.Context) {
	w, ok := ctx.Value(idleKey{}).(*idleWatch)
	if !ok {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.done {
		w.timer.Reset(w.idle)
	}
}
