// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package sync

import (
	"sync"
	"sync/atomic"
	"unsafe"
)

// RWMutex is a reader/writer mutual exclusion lock. Like [sync.RWMutex],
// the lock can be held by an arbitrary number of readers or a single
// writer, the zero value is an unlocked mutex ready for use, and a
// RWMutex must not be copied after first use.
//
// If any goroutine calls [RWMutex.Lock] while the lock is already held by
// one or more readers, concurrent calls to [RWMutex.RLock] will block
// until the writer has acquired (and released) the lock, to ensure that
// the lock eventually becomes available to the writer. As with
// [sync.RWMutex], this prohibits recursive read-locking, and a RLock
// cannot be upgraded into a Lock, nor can a Lock be downgraded into a
// RLock.
//
// [sync.RWMutex] tracks readers with a single atomic counter, so every
// RLock and RUnlock, regardless of which core or NUMA node it runs on,
// performs an atomic read-modify-write on the same cache line. Under
// heavy read concurrency that cache line is exactly the kind of centrally
// contended, coherence-bounced state that grows more expensive as core
// and NUMA-node count grows (see Hardware and its Habits, and the
// reader-writer locking progression in Locking, in Paul McKenney's "Is
// Parallel Programming Hard, And, If So, What Can You Do About It?").
//
// RWMutex instead shards the reader count across one counter per P (see
// GOMAXPROCS), using the same per-P striping [Counter] uses. RLock and
// RUnlock only ever touch the shard for the P they happen to run on, so
// concurrent readers never contend with each other, at the cost of Lock
// having to add up every shard: Lock is O(GOMAXPROCS) instead of O(1),
// and the lock occupies O(GOMAXPROCS) memory instead of a handful of
// words. This is the classic per-CPU reader-writer lock trade-off (Linux
// calls the analogous primitive percpu_rw_semaphore; folly calls it
// SharedMutex), sitting between a single shared-counter RWMutex and RCU:
// it keeps RWMutex's exact exclusion semantics (a reader never runs
// concurrently with a writer's critical section) rather than RCU's
// weaker "readers may see an old or new but always consistent version"
// contract, which requires redesigning the protected data structure
// around copy-and-publish. Prefer this RWMutex over [sync.RWMutex] when
// profiling shows RLock/RUnlock contention on a large or many-node
// machine; prefer [sync.RWMutex] otherwise, since it is smaller, and its
// Lock is cheaper.
//
// In the terminology of [the Go memory model], the n'th call to
// [RWMutex.Unlock] "synchronizes before" the m'th call to Lock for any
// n < m, just as for [sync.Mutex]. For any call to RLock, there exists an
// n such that the n'th call to Unlock "synchronizes before" that call to
// RLock, and the corresponding call to [RWMutex.RUnlock] "synchronizes
// before" the n+1'th call to Lock.
//
// Unlike [sync.RWMutex], RWMutex does not detect and report unbalanced
// RUnlock calls (an RUnlock with no matching RLock) as a run-time error;
// doing so would require the same precise, centrally-visible reader
// accounting the sharded design exists to avoid. An unbalanced RUnlock is
// a programming error, and its effect on RWMutex is undefined. Unbalanced
// Unlock calls are still reported, because they are caught by the
// embedded writer [sync.Mutex].
//
// [the Go memory model]: https://go.dev/ref/mem
type RWMutex struct {
	inited atomic.Bool
	initMu sync.Mutex

	w       sync.Mutex  // held by a writer for its entire critical section; also the wait queue for readers blocked by a writer
	shards  *stripe     // per-P reader counts
	writing atomic.Bool // announced (or held) by a writer; see the correctness note on Lock

	notifyMu sync.Mutex
	notify   chan struct{} // closed and replaced whenever a reader departs while writing is true, to wake a draining writer
}

// init lazily constructs the fields a zero-value RWMutex needs, so that,
// as with [sync.RWMutex], the zero value is ready to use.
func (rw *RWMutex) init() {
	if rw.inited.Load() {
		return
	}
	rw.initSlow()
}

//go:noinline
func (rw *RWMutex) initSlow() {
	rw.initMu.Lock()
	defer rw.initMu.Unlock()
	if rw.inited.Load() {
		// Another goroutine finished initializing while we were
		// waiting for initMu.
		return
	}
	rw.shards = newStripe()
	rw.notify = make(chan struct{})
	rw.inited.Store(true)
}

// shardAdd adds delta to *shard. The caller must currently hold the P
// pinned (runtime_procPin), which guarantees no other goroutine can be
// concurrently modifying *shard; see the comment on Counter.Add for why
// that makes the non-atomic read below race-free despite not performing a
// true atomic read-modify-write. The atomic store still ensures a
// concurrent sumShards, running on another P, always observes a whole,
// untorn value.
//
//go:norace
func shardAdd(shard *uint64, delta int64) {
	atomic.StoreUint64(shard, *(*uint64)(unsafe.Pointer(shard))+uint64(delta))
}

// RLock locks rw for reading.
//
// It should not be used for recursive read locking; a blocked Lock call
// excludes new readers from acquiring the lock. See the documentation on
// the RWMutex type.
func (rw *RWMutex) RLock() {
	rw.init()
	for {
		pid := runtime_procPin()
		shard := rw.shards.get(pid)
		shardAdd(shard, 1)
		if !rw.writing.Load() {
			runtime_procUnpin()
			return
		}
		// A writer has announced itself, or is holding the lock.
		// Undo the speculative increment. A writer's drain loop in
		// Lock may already have summed this shard including our +1
		// (that is the whole point of announcing before summing),
		// so we must wake it the same way RUnlock does: otherwise it
		// can wait forever on a decrement that already happened.
		shardAdd(shard, -1)
		runtime_procUnpin()
		rw.notifyDrain()
		// rw.w is held for the writer's entire critical section, so
		// waiting to acquire (and immediately release) it is exactly
		// "wait for the current writer to finish", after which we
		// retry from the top: another writer may have raced in
		// ahead of us.
		rw.w.Lock()
		rw.w.Unlock()
	}
}

// TryRLock tries to lock rw for reading and reports whether it succeeded.
//
// Note that while correct uses of TryRLock do exist, they are rare, and
// use of TryRLock is often a sign of a deeper problem in a particular use
// of mutexes.
func (rw *RWMutex) TryRLock() bool {
	rw.init()
	pid := runtime_procPin()
	shard := rw.shards.get(pid)
	shardAdd(shard, 1)
	if rw.writing.Load() {
		// See the comment in RLock: a writer's drain loop may already
		// have counted our speculative +1, so we must wake it.
		shardAdd(shard, -1)
		runtime_procUnpin()
		rw.notifyDrain()
		return false
	}
	runtime_procUnpin()
	return true
}

// RUnlock undoes a single RLock call; it does not affect other
// simultaneous readers. RUnlock need not be called by the same goroutine
// that called RLock, matching [sync.RWMutex.Unlock]'s documented
// allowance for Lock/Unlock. It is a run-time error if rw is not locked
// for reading on entry to RUnlock, but see the type documentation: unlike
// [sync.RWMutex], RWMutex does not detect this case.
func (rw *RWMutex) RUnlock() {
	rw.init()
	pid := runtime_procPin()
	shard := rw.shards.get(pid)
	shardAdd(shard, -1)
	runtime_procUnpin()
	if rw.writing.Load() {
		// A writer may be waiting in Lock's drain loop.
		rw.notifyDrain()
	}
}

// notifyDrain wakes a writer parked in Lock's drain loop, by closing the
// current notify channel and installing a fresh one. It must be called
// after any shard decrement that a writer's sumShards call may already
// have counted while writing was true - that includes both a genuine
// RUnlock and a speculative increment undone by RLock/TryRLock - since
// otherwise a writer can end up waiting on a decrement that already
// happened. See the correctness note on Lock for why installing a fresh
// channel under notifyMu cannot miss a wakeup: Lock always captures the
// current channel before checking sumShards, so any decrement is either
// already reflected in that check or closes the exact channel Lock is
// about to wait on.
func (rw *RWMutex) notifyDrain() {
	rw.notifyMu.Lock()
	close(rw.notify)
	rw.notify = make(chan struct{})
	rw.notifyMu.Unlock()
}

// Lock locks rw for writing. If the lock is already locked for reading or
// writing, Lock blocks until the lock is available.
//
// Correctness note: sync/atomic operations are sequentially consistent
// (https://go.dev/ref/mem), so there is a single total order over every
// shardAdd and every access of writing and notify below. Consider a
// reader whose RLock call takes the fast path, i.e. observes
// writing == false. Its shardAdd(shard, 1) precedes that load of writing
// in program order. If that load returns false, it must precede this
// method's writing.Store(true) in the total order (a Load can only return
// a value written before it in the order, and writing has no other
// writer while rw.w is held). Chaining program order and the total order
// gives: the reader's shardAdd(shard, +1) precedes this writing.Store,
// which precedes every sumShards call below in program order, which
// precedes them in the total order too. So every reader that
// successfully took the fast path is counted by some sumShards call this
// method makes, and the drain loop below cannot return before that
// reader's eventual RUnlock. (This is the same "flag observed then
// counter" argument Linux's percpu_rw_semaphore relies on, but Linux
// needs an explicit synchronize_rcu to get it, because the kernel's base
// memory model is far weaker than sequential consistency.)
func (rw *RWMutex) Lock() {
	rw.init()
	rw.w.Lock() // exclude other writers; also becomes readers' wait queue, see RLock
	rw.writing.Store(true)
	for {
		rw.notifyMu.Lock()
		ch := rw.notify
		rw.notifyMu.Unlock()
		if rw.sumShards() == 0 {
			return
		}
		// Wait for some reader to depart before re-checking. ch was
		// captured before the check above, so a departure that
		// raced with it either is already reflected in that
		// sumShards call, or will still close this exact ch.
		<-ch
	}
}

// TryLock tries to lock rw for writing and reports whether it succeeded.
//
// Note that while correct uses of TryLock do exist, they are rare, and
// use of TryLock is often a sign of a deeper problem in a particular use
// of mutexes.
func (rw *RWMutex) TryLock() bool {
	rw.init()
	if !rw.w.TryLock() {
		return false
	}
	rw.writing.Store(true)
	if rw.sumShards() != 0 {
		// Readers are active; give up. Some may now needlessly take
		// the slow path in RLock until rw.w.Unlock() below runs, but
		// that is a performance, not correctness, concern.
		rw.writing.Store(false)
		rw.w.Unlock()
		return false
	}
	return true
}

// Unlock unlocks rw for writing. It is a run-time error if rw is not
// locked for writing on entry to Unlock; this is enforced by the
// embedded writer [sync.Mutex].
//
// As with [sync.RWMutex], a locked RWMutex is not associated with a
// particular goroutine. One goroutine may [RWMutex.Lock] a RWMutex and
// then arrange for another goroutine to Unlock it.
func (rw *RWMutex) Unlock() {
	rw.writing.Store(false)
	rw.w.Unlock()
}

// sumShards returns the sum of every per-P shard. It takes time
// proportional to GOMAXPROCS.
func (rw *RWMutex) sumShards() int64 {
	st := rw.shards
	n := int(st.stripeCap.Load())
	block := unsafe.Slice(st.block.Load(), n)
	var total int64
	for i := 0; i < n; i++ {
		total += int64(atomic.LoadUint64(block[i]))
	}
	return total
}

// RLocker returns a [sync.Locker] interface that implements the Lock and
// Unlock methods by calling rw.RLock and rw.RUnlock.
func (rw *RWMutex) RLocker() sync.Locker {
	return (*rwRLocker)(rw)
}

type rwRLocker RWMutex

func (r *rwRLocker) Lock()   { (*RWMutex)(r).RLock() }
func (r *rwRLocker) Unlock() { (*RWMutex)(r).RUnlock() }
