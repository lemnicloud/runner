package agent

import (
	"context"
	"sync"
)

// volumeRWLock is a volume's file lock. Shared holders (list, stat, opening a file to read)
// run together. An exclusive holder (a console mutation, publishing an upload) runs alone.
//
// A waiting exclusive holder stops new shared holders from starting, so a steady stream of
// reads can't keep a write waiting forever. That is safe because every shared hold is short:
// downloads and copies release the lock once their source file is open, and uploads stream
// without it.
type volumeRWLock struct {
	mu      sync.Mutex
	readers int
	writer  bool
	waiting int // exclusive holders waiting
	changed chan struct{}
}

func newVolumeRWLock() *volumeRWLock {
	return &volumeRWLock{changed: make(chan struct{})}
}

// broadcast wakes every waiter to look again. l.mu must be held.
func (l *volumeRWLock) broadcast() {
	close(l.changed)
	l.changed = make(chan struct{})
}

// lock waits for the lock until ctx ends.
func (l *volumeRWLock) lock(ctx context.Context, exclusive bool) error {
	l.mu.Lock()
	if exclusive {
		l.waiting++
	}
	for {
		if exclusive && !l.writer && l.readers == 0 {
			l.waiting--
			l.writer = true
			l.mu.Unlock()
			return nil
		}
		if !exclusive && !l.writer && l.waiting == 0 {
			l.readers++
			l.mu.Unlock()
			return nil
		}
		ch := l.changed
		l.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			l.mu.Lock()
			if exclusive {
				l.waiting--
				// Shared holders held back by this waiter may go now.
				l.broadcast()
			}
			l.mu.Unlock()
			return ctx.Err()
		}
		l.mu.Lock()
	}
}

// tryLock takes the exclusive lock only if it is free now. It doesn't hold back shared
// holders while it decides, so a background pass never delays requests.
func (l *volumeRWLock) tryLock() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.writer || l.readers > 0 {
		return false
	}
	l.writer = true
	return true
}

func (l *volumeRWLock) unlock(exclusive bool) {
	l.mu.Lock()
	if exclusive {
		l.writer = false
	} else {
		l.readers--
	}
	l.broadcast()
	l.mu.Unlock()
}
