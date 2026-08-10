// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package sync

import (
	"fmt"
	"runtime"
	stdsync "sync"
	"sync/atomic"
	"testing"
	"time"
)

// The tests in this file mirror the standard library's sync package tests
// for RWMutex (TestRWMutex, TestRLocker, TestParallelReaders and their
// helpers), and run every implementation in rwImpls against them, so that
// each lock in this package is held to sync.RWMutex's contract rather than
// to its own.
//
// Tests specific to one implementation's internals live alongside it.

// forEachImpl runs fn as a subtest against each implementation.
func forEachImpl(t *testing.T, fn func(t *testing.T, impl rwImpl)) {
	t.Helper()
	for _, impl := range rwImpls {
		t.Run("impl="+impl.name, func(t *testing.T) {
			fn(t, impl)
		})
	}
}

func TestRWMutex(t *testing.T) {
	forEachImpl(t, func(t *testing.T, impl rwImpl) {
		m := impl.new()

		m.Lock()
		if m.TryLock() {
			t.Fatalf("TryLock succeeded with mutex locked")
		}
		if m.TryRLock() {
			t.Fatalf("TryRLock succeeded with mutex locked")
		}
		m.Unlock()

		if !m.TryLock() {
			t.Fatalf("TryLock failed with mutex unlocked")
		}
		m.Unlock()

		if !m.TryRLock() {
			t.Fatalf("TryRLock failed with mutex unlocked")
		}
		if !m.TryRLock() {
			t.Fatalf("TryRLock failed with mutex rlocked")
		}
		if m.TryLock() {
			t.Fatalf("TryLock succeeded with mutex rlocked")
		}
		m.RUnlock()
		m.RUnlock()

		defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(-1))
		n := 1000
		if testing.Short() {
			n = 5
		}
		hammerRWMutex(impl, 1, 1, n)
		hammerRWMutex(impl, 1, 3, n)
		hammerRWMutex(impl, 1, 10, n)
		hammerRWMutex(impl, 4, 1, n)
		hammerRWMutex(impl, 4, 3, n)
		hammerRWMutex(impl, 4, 10, n)
		hammerRWMutex(impl, 10, 1, n)
		hammerRWMutex(impl, 10, 3, n)
		hammerRWMutex(impl, 10, 10, n)
		hammerRWMutex(impl, 10, 5, n)
	})
}

// TestRWMutexZeroValue verifies that, like sync.RWMutex, a zero-value lock
// needs no explicit constructor.
func TestRWMutexZeroValue(t *testing.T) {
	forEachImpl(t, func(t *testing.T, impl rwImpl) {
		m := impl.new()
		m.RLock()
		m.RUnlock()
		m.Lock()
		m.Unlock()
	})
}

func rwMutexReader(rwm rwMutex, numIterations int, activity *int32, cdone chan bool) {
	for range numIterations {
		rwm.RLock()
		n := atomic.AddInt32(activity, 1)
		if n < 1 || n >= 10000 {
			rwm.RUnlock()
			panic(fmt.Sprintf("rlock(%d)", n))
		}
		for range 100 {
		}
		atomic.AddInt32(activity, -1)
		rwm.RUnlock()
	}
	cdone <- true
}

func rwMutexWriter(rwm rwMutex, numIterations int, activity *int32, cdone chan bool) {
	for range numIterations {
		rwm.Lock()
		n := atomic.AddInt32(activity, 10000)
		if n != 10000 {
			rwm.Unlock()
			panic(fmt.Sprintf("wlock(%d)", n))
		}
		for range 100 {
		}
		atomic.AddInt32(activity, -10000)
		rwm.Unlock()
	}
	cdone <- true
}

// hammerRWMutex mirrors the standard library's sync.HammerRWMutex: it runs a
// mix of readers and writers against a shared lock and uses a side-channel
// activity counter (readers add 1, writers add 10000) to verify that mutual
// exclusion actually holds - a writer must always observe the counter at
// exactly 10000, and a reader must never observe it reach 10000.
func hammerRWMutex(impl rwImpl, gomaxprocs, numReaders, numIterations int) {
	runtime.GOMAXPROCS(gomaxprocs)
	var activity int32
	rwm := impl.new()
	cdone := make(chan bool)
	go rwMutexWriter(rwm, numIterations, &activity, cdone)
	var i int
	for i = 0; i < numReaders/2; i++ {
		go rwMutexReader(rwm, numIterations, &activity, cdone)
	}
	go rwMutexWriter(rwm, numIterations, &activity, cdone)
	for ; i < numReaders; i++ {
		go rwMutexReader(rwm, numIterations, &activity, cdone)
	}
	for range 2 + numReaders {
		<-cdone
	}
}

func TestRWMutexRLocker(t *testing.T) {
	forEachImpl(t, func(t *testing.T, impl rwImpl) {
		if !allowsCrossGoroutineRUnlock(impl.name) {
			// The standard library's own RLocker test read-locks in a spawned
			// goroutine and releases from the test goroutine, so it exercises
			// cross-goroutine RUnlock even though that is not what it is
			// testing.
			t.Skipf("%s requires RUnlock from the goroutine that called RLock; "+
				"see the type documentation", impl.name)
		}
		wl := impl.new()
		var rl stdsync.Locker
		wlocked := make(chan bool, 1)
		rlocked := make(chan bool, 1)
		rl = wl.RLocker()
		n := 10
		go func() {
			for range n {
				rl.Lock()
				rl.Lock()
				rlocked <- true
				wl.Lock()
				wlocked <- true
			}
		}()
		for range n {
			<-rlocked
			rl.Unlock()
			select {
			case <-wlocked:
				t.Fatal("RLocker() didn't read-lock it")
			default:
			}
			rl.Unlock()
			<-wlocked
			select {
			case <-rlocked:
				t.Fatal("RLocker() didn't respect the write lock")
			default:
			}
			wl.Unlock()
		}
	})
}

// TestRWMutexParallelReaders verifies that many readers can hold the lock at
// once, across several distinct P counts, exercising each implementation's
// dynamic growth as GOMAXPROCS changes.
func TestRWMutexParallelReaders(t *testing.T) {
	forEachImpl(t, func(t *testing.T, impl rwImpl) {
		defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(-1))
		doTestRWMutexParallelReaders(impl, 1, 4)
		doTestRWMutexParallelReaders(impl, 3, 4)
		doTestRWMutexParallelReaders(impl, 4, 2)
		doTestRWMutexParallelReaders(impl, 16, 4)
	})
}

func doTestRWMutexParallelReaders(impl rwImpl, numReaders, gomaxprocs int) {
	runtime.GOMAXPROCS(gomaxprocs)
	m := impl.new()
	clocked := make(chan bool)
	cunlock := make(chan bool)
	cdone := make(chan bool)
	for range numReaders {
		go func() {
			m.RLock()
			clocked <- true
			<-cunlock
			m.RUnlock()
			cdone <- true
		}()
	}
	for range numReaders {
		<-clocked
	}
	for range numReaders {
		cunlock <- true
	}
	for range numReaders {
		<-cdone
	}
}

// TestRWMutexWriterExcludesReaders verifies the guarantee called out in
// every one of these types' doc comments: once Lock is called, new RLock
// calls must block until the writer releases the lock, even if readers keep
// arriving. This is the property that distinguishes a writer-preference
// reader-writer lock from a naive reader-preference one, and the property
// each distributed reader-tracking scheme has to preserve across all of its
// shards, slots, or leaves.
func TestRWMutexWriterExcludesReaders(t *testing.T) {
	forEachImpl(t, func(t *testing.T, impl rwImpl) {
		m := impl.new()
		m.RLock() // hold one reader so the writer has to wait

		writerDone := make(chan struct{})
		go func() {
			m.Lock()
			close(writerDone)
			m.Unlock()
		}()

		// Give the writer goroutine a chance to announce itself.
		for range 1000 {
			runtime.Gosched()
		}

		rlockDone := make(chan struct{})
		go func() {
			m.RLock()
			close(rlockDone)
			m.RUnlock()
		}()

		for range 1000 {
			runtime.Gosched()
		}

		select {
		case <-rlockDone:
			t.Fatal("RLock succeeded while a writer was announced")
		case <-writerDone:
			t.Fatal("Lock succeeded while a reader was still active")
		default:
		}

		m.RUnlock() // release the original reader; the writer can now proceed
		<-writerDone
		<-rlockDone
	})
}

// TestRWMutexWriterNotStarved is the liveness counterpart to
// TestRWMutexWriterExcludesReaders: a continuous stream of readers must not
// be able to postpone a writer indefinitely. It is the test that a
// hierarchical reader indicator can fail if its fast path (arriving at a
// leaf that is already occupied) neglects to consult the writer-present
// state, since such an arrival need not touch the shared root at all.
func TestRWMutexWriterNotStarved(t *testing.T) {
	forEachImpl(t, func(t *testing.T, impl rwImpl) {
		m := impl.new()

		stop := make(chan struct{})
		var wg stdsync.WaitGroup
		for range max(runtime.GOMAXPROCS(0), 4) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
					}
					// Overlapping readers, so that on a hierarchical
					// indicator the leaves rarely fall back to zero.
					m.RLock()
					runtime.Gosched()
					m.RUnlock()
				}
			}()
		}

		acquired := make(chan struct{})
		go func() {
			m.Lock()
			m.Unlock()
			close(acquired)
		}()

		select {
		case <-acquired:
		case <-time.After(10 * time.Second):
			close(stop)
			wg.Wait()
			t.Fatal("writer starved by a continuous stream of readers")
		}
		close(stop)
		wg.Wait()
	})
}

// TestRWMutexRUnlockFromOtherGoroutine exercises the case every distributed
// reader-tracking scheme here has to handle explicitly: sync.RWMutex permits
// RUnlock to be called from a goroutine other than the one that called
// RLock, so the release cannot assume it will find the reader's arrival
// recorded on its own P, slot, or leaf.
func TestRWMutexRUnlockFromOtherGoroutine(t *testing.T) {
	forEachImpl(t, func(t *testing.T, impl rwImpl) {
		if !allowsCrossGoroutineRUnlock(impl.name) {
			t.Skipf("%s requires RUnlock from the goroutine that called RLock; "+
				"see the type documentation", impl.name)
		}
		defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(-1))
		runtime.GOMAXPROCS(4)

		m := impl.new()
		const rounds = 200
		for range rounds {
			m.RLock()
			done := make(chan struct{})
			go func() {
				m.RUnlock()
				close(done)
			}()
			<-done
		}

		// The lock must be fully released: a writer should get straight in.
		if !m.TryLock() {
			t.Fatal("TryLock failed after all readers released from other goroutines")
		}
		m.Unlock()
	})
}

// TestRWMutexQuiesceBalance verifies that once every reader and writer has
// finished, the lock is genuinely free.
//
// Each of these implementations tracks readers across several pieces of
// internal state - per-P shards, per-group counters, C-SNZI leaves and a root
// - and a release has to be attributed to the right one. An attribution that
// is merely correct on average is not enough: while goroutines keep flowing,
// a misattributed release is compensated by the next one and nothing looks
// wrong, but when the goroutines drain away the residual imbalance becomes
// permanent and the lock is never released. The first prototype of a
// biased-locking implementation in this package failed exactly this way, and
// nothing else in the suite noticed, because every other test either holds
// readers open across the assertion or never reaches quiescence at all.
//
// So: run a read/write mix, let every goroutine exit, and only then ask a
// single goroutine whether the lock is free. TryLock is the sharpest form of
// the question, since it reports failure instead of hanging. Several rounds,
// because such an imbalance is probabilistic rather than deterministic.
func TestRWMutexQuiesceBalance(t *testing.T) {
	rounds := 50
	if testing.Short() {
		rounds = 5
	}
	forEachImpl(t, func(t *testing.T, impl rwImpl) {
		for round := range rounds {
			m := impl.new()

			var wg stdsync.WaitGroup
			for g := range runtime.GOMAXPROCS(0) * 2 {
				wg.Add(1)
				go func(g int) {
					defer wg.Done()
					for i := range 200 {
						// Mix readers and writers so that writers keep
						// switching the lock between its fast and slow
						// reader paths, which is what makes an
						// attribution bug reachable.
						if (i+g)%8 == 0 {
							m.Lock()
							m.Unlock()
						} else {
							m.RLock()
							runtime.Gosched()
							m.RUnlock()
						}
					}
				}(g)
			}
			wg.Wait()

			// Every goroutine above has returned, so nothing holds the
			// lock and nothing can concurrently release it.
			if !m.TryLock() {
				t.Fatalf("round %d: TryLock failed after all readers and writers finished; "+
					"the lock is holding a reader that no goroutine owns", round)
			}
			m.Unlock()

			if !m.TryRLock() {
				t.Fatalf("round %d: TryRLock failed after all readers and writers finished", round)
			}
			m.RUnlock()
		}
	})
}

// TestRWMutexConcurrentGrowth stresses each implementation's lazily sized
// per-P state while GOMAXPROCS changes underneath it.
func TestRWMutexConcurrentGrowth(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping GOMAXPROCS churn test in short mode")
	}
	forEachImpl(t, func(t *testing.T, impl rwImpl) {
		defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(-1))

		m := impl.new()
		var held atomic.Int32
		stop := make(chan struct{})
		var wg stdsync.WaitGroup

		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
					}
					m.RLock()
					if n := held.Add(1); n < 1 {
						panic("reader saw a writer holding the lock")
					}
					held.Add(-1)
					m.RUnlock()

					m.Lock()
					if n := held.Add(-1000); n != -1000 {
						panic("writer saw concurrent holders")
					}
					held.Add(1000)
					m.Unlock()
				}
			}()
		}

		for p := 1; p <= 8; p++ {
			runtime.GOMAXPROCS(p)
			time.Sleep(2 * time.Millisecond)
		}
		close(stop)
		wg.Wait()
	})
}
