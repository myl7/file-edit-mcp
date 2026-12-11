// Package session serializes operations on a per-path basis (ARCHITECTURE
// §7).
//
// A "session" is one connection identity (the process over stdio, the token
// over HTTP). It tracks no read state: modifying tools never require a prior
// read. MCP handlers may be invoked concurrently; every exported method is
// safe for concurrent use (verified with -race).
package session

import (
	"context"
	"sync"
)

// Session holds one mutex per resolved path. The zero value is ready to
// use; New is provided for readers who prefer explicit construction.
type Session struct {
	// locks serializes same-path operations (§7). A PathLocks table is
	// safe on its own; Session wraps it only so LockFile keeps working on
	// a Session value.
	locks PathLocks
}

// New returns an empty Session.
func New() *Session {
	return &Session{}
}

// PathLocks is a per-path mutual-exclusion table with a cancellable
// acquire (§7). Each path gets a cap-1 channel used as a binary semaphore:
// EMPTY means free — acquiring SENDS one token, releasing RECEIVES it
// back. LockContext races the send against ctx.Done(), so a waiter stuck
// behind a long holder (an upload's compare/publish section, say) gives up
// when its budget expires instead of blocking past the deadline.
//
// Entries are never deleted (a deleted entry would let two concurrent
// users of the same path hold two different locks); the set of distinct
// paths per process is small, so retention is cheap.
//
// A PathLocks zero value is ready to use; safe for concurrent use by any
// number of goroutines. The lock is NOT reentrant: never acquire the same
// path twice from one goroutine.
type PathLocks struct {
	mu    sync.Mutex
	locks map[string]chan struct{}
}

// Lock acquires the lock for path and returns the release func. It waits
// as long as the holder keeps the path; use LockContext when the wait must
// stay inside a deadline. The returned func must be called exactly once.
func (t *PathLocks) Lock(path string) func() {
	release, err := t.LockContext(context.Background(), path)
	if err != nil {
		// context.Background is never canceled; unreachable.
		panic("session: Lock on Background context failed: " + err.Error())
	}
	return release
}

// LockContext acquires the lock for path unless ctx finishes first, in
// which case it returns ctx.Err() and holds nothing.
func (t *PathLocks) LockContext(ctx context.Context, path string) (func(), error) {
	ch := t.channel(path)
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// channel returns (creating on first use) the path's semaphore channel.
// A fresh channel is EMPTY, which is the "free" state.
func (t *PathLocks) channel(path string) chan struct{} {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.locks == nil {
		t.locks = make(map[string]chan struct{})
	}
	ch, ok := t.locks[path]
	if !ok {
		ch = make(chan struct{}, 1)
		t.locks[path] = ch
	}
	return ch
}

// LockFile acquires the per-path mutex and returns the matching unlock
// function, so callers get a critical section scoped to one resolved path
// (same-path write serialization, §7) while different paths proceed in
// parallel.
//
// The returned func must be called exactly once. The mutex is not
// reentrant: do not call LockFile for the same path again before unlocking.
// LockFile waits without a deadline; new callers that need a bounded wait
// (upload's post-download section) use PathLocks.LockContext directly.
func (s *Session) LockFile(path string) func() {
	return s.locks.Lock(path)
}
