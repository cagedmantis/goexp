// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package sync

import (
	"runtime"
	stdsync "sync"
	"testing"
	"time"
)

// The shared suite in rwmutex_test.go covers BravoRWMutex's externally visible
// contract. These tests cover the machinery that contract does not reach: the
// bias flag, the revocation and inhibit heuristic, and the process-wide slot
// table.

// TestBravoBiasRevokeAndReenable walks the state machine directly. A fresh
// lock is biased; a writer revokes bias and inhibits it; readers subsequently
// re-enable it once the inhibit window expires.
func TestBravoBiasRevokeAndReenable(t *testing.T) {
	var m BravoRWMutex
	m.init()
	if !m.biasable {
		t.Skip("goToken unavailable on this architecture")
	}
	if !m.rbias.Load() {
		t.Fatal("a fresh lock should start biased")
	}

	// A fast-path reader must claim a slot rather than touch the underlying
	// lock, which we can confirm by observing the window.
	m.RLock()
	if m.windowEmpty() {
		t.Fatal("a biased reader did not claim a slot")
	}
	m.RUnlock()
	if !m.windowEmpty() {
		t.Fatal("RUnlock did not release the slot")
	}

	m.Lock()
	if m.rbias.Load() {
		t.Fatal("a writer should have revoked bias")
	}
	m.Unlock()
	if m.inhibitUntil.Load() == 0 {
		t.Fatal("revocation should have set an inhibit deadline")
	}

	// While inhibited, readers must use the underlying lock.
	m.inhibitUntil.Store(runtime_nanotime() + int64(time.Hour))
	m.RLock()
	if !m.windowEmpty() {
		t.Fatal("a reader took the fast path while bias was inhibited")
	}
	m.RUnlock()

	// Past the deadline, a slow-path reader re-enables bias.
	m.inhibitUntil.Store(0)
	m.RLock()
	m.RUnlock()
	if !m.rbias.Load() {
		t.Fatal("bias was not re-enabled after the inhibit window expired")
	}
}

// TestBravoSlotOwnership is the regression test for the defect that sank the
// first prototype of this type: a release that retires someone else's
// registration.
//
// Two readers hold the lock concurrently. Releasing one must free exactly the
// slot that reader claimed and leave the other's untouched.
func TestBravoSlotOwnership(t *testing.T) {
	var m BravoRWMutex
	m.init()
	if !m.biasable {
		t.Skip("goToken unavailable on this architecture")
	}

	occupied := func() int {
		n := 0
		for i := uint32(0); i <= m.windowMask; i++ {
			if bravoTable[(m.base+i)&(bravoTableSize-1)].lock.Load() == &m {
				n++
			}
		}
		return n
	}

	// Hold many readers at once so that several land on distinct slots
	// regardless of how the scheduler places them; readers that collide on a
	// slot simply fall through to the underlying lock and do not affect the
	// count below.
	const readers = 32
	locked := make(chan struct{}, readers)
	release := make([]chan struct{}, readers)
	done := make([]chan struct{}, readers)
	for i := range readers {
		release[i] = make(chan struct{})
		done[i] = make(chan struct{})
		go func(i int) {
			defer close(done[i])
			m.RLock()
			locked <- struct{}{}
			<-release[i]
			m.RUnlock()
		}(i)
	}
	for range readers {
		<-locked
	}

	// Release one reader at a time. Each release must free exactly one slot,
	// or none if that reader was on the underlying lock - never someone
	// else's. A release that retired another reader's registration would show
	// up here as the count falling by more than one, or as the final count
	// failing to reach zero.
	prev := occupied()
	if prev == 0 {
		t.Fatal("no reader took the fast path")
	}
	t.Logf("%d of %d readers took the fast path", prev, readers)
	for i := range readers {
		close(release[i])
		<-done[i]
		got := occupied()
		if got != prev && got != prev-1 {
			t.Fatalf("releasing reader %d took occupancy from %d to %d; "+
				"a release retired more than its own slot", i, prev, got)
		}
		prev = got
	}
	if prev != 0 {
		t.Fatalf("after releasing every reader, %d slots still occupied", prev)
	}

	if !m.TryLock() {
		t.Fatal("lock not fully released after all readers finished")
	}
	m.Unlock()
}

// TestBravoWriterWaitsForFastReader verifies the revocation drain: a writer
// must not proceed while a fast-path reader holds a slot, even though that
// reader is invisible to the embedded RWMutex.
func TestBravoWriterWaitsForFastReader(t *testing.T) {
	var m BravoRWMutex
	m.init()
	if !m.biasable {
		t.Skip("goToken unavailable on this architecture")
	}

	held := make(chan struct{})
	release := make(chan struct{})
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		m.RLock()
		close(held)
		<-release
		m.RUnlock()
	}()
	<-held
	if m.windowEmpty() {
		t.Skip("reader did not take the fast path")
	}

	writerIn := make(chan struct{})
	go func() {
		m.Lock()
		close(writerIn)
		m.Unlock()
	}()

	for range 1000 {
		runtime.Gosched()
	}
	select {
	case <-writerIn:
		t.Fatal("writer acquired the lock while a fast-path reader held it")
	default:
	}

	close(release)
	<-readerDone
	<-writerIn
}

// TestBravoManyLocksShareTable exercises the property BRAVO exists for: many
// lock instances sharing one process-wide table, including the address-hash
// collisions that come with it. Collisions must cost throughput, never
// correctness.
func TestBravoManyLocksShareTable(t *testing.T) {
	const locks = 256
	ms := make([]*BravoRWMutex, locks)
	for i := range ms {
		ms[i] = new(BravoRWMutex)
	}

	var wg stdsync.WaitGroup
	for g := range runtime.GOMAXPROCS(0) * 2 {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := range 2000 {
				m := ms[(i*7+g)%locks]
				if (i+g)%16 == 0 {
					m.Lock()
					m.Unlock()
				} else {
					m.RLock()
					m.RUnlock()
				}
			}
		}(g)
	}
	wg.Wait()

	// Every lock must be fully released, and no lock may be holding a slot.
	for i, m := range ms {
		if !m.windowEmpty() {
			t.Fatalf("lock %d still holds a table slot after all readers finished", i)
		}
		if !m.TryLock() {
			t.Fatalf("lock %d could not be write-locked after all users finished", i)
		}
		m.Unlock()
	}
}

// TestBravoRecursiveReadInOneGoroutine covers a case the slot design has to
// handle explicitly: the same goroutine holding two read locks at once. The
// second cannot claim a slot it already owns, so it must fall through to the
// underlying lock, and the two releases must undo the two acquisitions in
// either order.
func TestBravoRecursiveReadInOneGoroutine(t *testing.T) {
	var m BravoRWMutex
	m.RLock()
	m.RLock()
	m.RUnlock()
	m.RUnlock()

	if !m.TryLock() {
		t.Fatal("lock not fully released after nested RLock/RUnlock pairs")
	}
	m.Unlock()
}
