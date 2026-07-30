// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package sync

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
)

func TestRWMutex(t *testing.T) {
	var m RWMutex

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
	hammerRWMutex(1, 1, n)
	hammerRWMutex(1, 3, n)
	hammerRWMutex(1, 10, n)
	hammerRWMutex(4, 1, n)
	hammerRWMutex(4, 3, n)
	hammerRWMutex(4, 10, n)
	hammerRWMutex(10, 1, n)
	hammerRWMutex(10, 3, n)
	hammerRWMutex(10, 10, n)
	hammerRWMutex(10, 5, n)
}

// TestRWMutexZeroValue verifies that, like sync.RWMutex, a zero-value
// RWMutex needs no explicit constructor.
func TestRWMutexZeroValue(t *testing.T) {
	var m RWMutex
	m.RLock()
	m.RUnlock()
	m.Lock()
	m.Unlock()
}

func rwMutexReader(rwm *RWMutex, numIterations int, activity *int32, cdone chan bool) {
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

func rwMutexWriter(rwm *RWMutex, numIterations int, activity *int32, cdone chan bool) {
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

// hammerRWMutex mirrors the standard library's sync.HammerRWMutex: it
// runs a mix of readers and writers against a shared RWMutex and uses a
// side-channel activity counter (readers add 1, writers add 10000) to
// verify that RWMutex's mutual exclusion actually holds - a writer must
// always observe the counter at exactly 10000, and a reader must never
// observe it reach 10000.
func hammerRWMutex(gomaxprocs, numReaders, numIterations int) {
	runtime.GOMAXPROCS(gomaxprocs)
	var activity int32
	var rwm RWMutex
	cdone := make(chan bool)
	go rwMutexWriter(&rwm, numIterations, &activity, cdone)
	var i int
	for i = 0; i < numReaders/2; i++ {
		go rwMutexReader(&rwm, numIterations, &activity, cdone)
	}
	go rwMutexWriter(&rwm, numIterations, &activity, cdone)
	for ; i < numReaders; i++ {
		go rwMutexReader(&rwm, numIterations, &activity, cdone)
	}
	for range 2 + numReaders {
		<-cdone
	}
}

func TestRWMutexRLocker(t *testing.T) {
	var wl RWMutex
	var rl sync.Locker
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
}

// TestRWMutexParallelReaders verifies that many readers can hold the lock
// at once, across several distinct P counts, exercising the stripe's
// dynamic growth as GOMAXPROCS changes.
func TestRWMutexParallelReaders(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(-1))
	doTestRWMutexParallelReaders(1, 4)
	doTestRWMutexParallelReaders(3, 4)
	doTestRWMutexParallelReaders(4, 2)
}

func doTestRWMutexParallelReaders(numReaders, gomaxprocs int) {
	runtime.GOMAXPROCS(gomaxprocs)
	var m RWMutex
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

// TestRWMutexWriterExcludesReaders verifies the specific guarantee called
// out in the RWMutex doc comment: once Lock is called, new RLock calls
// must block until the writer releases the lock, even if readers keep
// arriving. This is the property that distinguishes RWMutex (and
// sync.RWMutex) from a naive reader-preference lock, and it is the
// property the sharded design has to preserve across every per-P shard.
func TestRWMutexWriterExcludesReaders(t *testing.T) {
	var m RWMutex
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
}

// Unlock of an unlocked RWMutex is a run-time error, same as
// sync.RWMutex, because it is caught by the embedded writer sync.Mutex:
// it is reported as an unrecoverable fatal error, not a panic, so it is
// not exercised here as an ordinary recover()-based test. See
// TestUnlockOfUnlockedMutex in the standard library's sync package for
// the equivalent test, which uses a subprocess to observe the crash.
