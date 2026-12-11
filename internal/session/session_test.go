package session

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestZeroValueUsable(t *testing.T) {
	var s Session
	unlock := s.LockFile("/a")
	unlock()
}

func TestLockFileSerializesSamePath(t *testing.T) {
	s := New()
	const goroutines = 32
	n := 0 // guarded by the per-path lock; -race catches unsynchronized access
	var wg sync.WaitGroup
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			unlock := s.LockFile("/data/a.txt")
			n++
			unlock()
		}()
	}
	wg.Wait()
	if n != goroutines {
		t.Fatalf("critical section ran %d times, want %d", n, goroutines)
	}
}

func TestLockFileSamePathBlocks(t *testing.T) {
	s := New()
	unlock := s.LockFile("/a")

	acquired := make(chan struct{})
	go func() {
		u := s.LockFile("/a")
		close(acquired)
		u()
	}()

	select {
	case <-acquired:
		t.Fatal("same-path LockFile acquired while already held")
	case <-time.After(50 * time.Millisecond):
		// Still blocked, as expected.
	}

	unlock()
	select {
	case <-acquired:
	case <-time.After(2 * time.Second):
		t.Fatal("same-path LockFile never acquired after unlock")
	}
}

func TestLockFileDifferentPathsIndependent(t *testing.T) {
	s := New()
	unlockA := s.LockFile("/a")

	done := make(chan struct{})
	go func() {
		unlockB := s.LockFile("/b")
		unlockB()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("LockFile(/b) blocked while only /a was held")
	}
	unlockA()
}

// TestConcurrentMixedAccess hammers LockFile from many goroutines over a
// small path set; run with -race it verifies the lock table's own locking.
func TestConcurrentMixedAccess(t *testing.T) {
	s := New()
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			path := fmt.Sprintf("/data/f%d.txt", i%4)
			unlock := s.LockFile(path)
			unlock()
		}(i)
	}
	wg.Wait()
}
