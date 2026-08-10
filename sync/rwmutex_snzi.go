// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package sync

import (
	"runtime"
	"sync"
	"sync/atomic"
	"unsafe"
)

// Bit layout of SNZIRWMutex.root. The high bit records whether the
// indicator is closed to new arrivals; the remaining bits hold the surplus
// (the number of registered leaves plus the number of in-flight arrivals
// that have registered with the root but not yet resolved).
const (
	snziClosedBit = uint64(1) << 63
	snziSurplus   = snziClosedBit - 1
)

// snziDrainSpins is how many times a writer spins on the root word before
// yielding its P. Drains are typically sub-microsecond, so spinning first
// avoids a scheduler round-trip in the common case; yielding afterwards
// keeps a writer from burning a P against a long read-side critical
// section.
const snziDrainSpins = 30

// SNZIRWMutex is a reader/writer mutual exclusion lock with the same
// semantics and method set as [sync.RWMutex]: the lock can be held by an
// arbitrary number of readers or a single writer, the zero value is an
// unlocked mutex ready for use, and it must not be copied after first use.
//
// # Algorithm
//
// SNZIRWMutex tracks readers with a closable scalable nonzero indicator
// (C-SNZI), the primitive introduced by Yossi Lev, Victor Luchangco and
// Marek Olszewski in "Scalable Reader-Writer Locks" (SPAA '09), which is in
// turn a closable variant of the scalable nonzero indicator (SNZI) of Faith
// Ellen, Yossi Lev, Victor Luchangco and Mark Moir ("SNZI: Scalable Nonzero
// Indicators", PODC '07). See REFERENCES.md in this directory for full
// citations.
//
// The founding observation is that a reader-writer lock never needs to know
// how many readers there are - only whether there are any. Maintaining an
// exact count is what forces a distributed reader-count design (see
// [RWMutex], and the per-thread-lock scheme of Hsieh and Weihl that Linux's
// brlock and lglock implement) to make the writer sum every shard, so that
// acquiring the write lock costs O(GOMAXPROCS) cache misses. An indicator
// that answers only "is the surplus nonzero?" can be arranged as a
// hierarchy whose root answers that question in O(1).
//
// This implementation uses the two-level form of that hierarchy: one leaf
// per P (reusing the same cache-line-aligned per-P striping as [Counter]),
// and a single root word.
//
//   - A reader arriving at a leaf whose count is already nonzero simply
//     increments the leaf. Nothing outside that P's cache line is touched.
//   - A reader arriving at an empty leaf must first register the leaf with
//     the root, so a 0 -> nonzero leaf transition costs one root CAS.
//   - Departures mirror this: a leaf returning to zero deregisters from the
//     root.
//
// The root therefore counts nonempty leaves (plus arrivals in flight), and
// its surplus is zero exactly when no reader holds the lock. A writer reads
// one word instead of GOMAXPROCS of them.
//
// "Closable" is the writer's drain protocol, and it replaces the separate
// writer-announcement flag that [RWMutex] uses. [SNZIRWMutex.Lock] sets the
// closed bit in the same word as the surplus, in a single CAS, so the flag a
// reader must consult and the count a writer must drain are the same word
// and cannot disagree.
//
// A reader arriving at an empty leaf is refused outright, because
// registering with the root is itself the CAS that observes the closed bit.
// A reader arriving at an already-registered leaf never touches the root, so
// it re-reads the root once after incrementing its leaf and backs out if a
// writer has closed the indicator in the meantime. That read costs a
// shared-state cache hit, not a coherence miss, since the root is written
// only on leaf transitions.
//
// What this design does *not* need is a per-departure wakeup. A draining
// writer polls one word, so departing readers signal nothing at all; only a
// writer's release touches the channel that parks excluded readers, once.
//
// # Trade-offs
//
// Relative to [RWMutex], SNZIRWMutex moves cost from the writer to the
// reader. Lock is O(1) rather than O(GOMAXPROCS). In exchange, a reader
// whose leaf is empty pays a CAS on the shared root word, so a workload of
// brief, non-overlapping readers - each RLock finding its leaf at zero -
// touches the root on every acquisition and can be slower than [RWMutex].
// SNZIRWMutex is at its best when read-side critical sections overlap, which
// keeps leaves nonempty and root traffic near zero. This is the trade-off
// Paul McKenney summarizes as "give up some update-side performance" in
// Quick Quiz 5.65 of "Is Parallel Programming Hard, And, If So, What Can You
// Do About It?" - except that here it is the read side that gives ground,
// and only when readers do not overlap.
//
// Like [RWMutex] and [sync.RWMutex], a blocked Lock excludes new readers, so
// the lock cannot be recursively read-locked and an RLock cannot be upgraded
// to a Lock.
//
// # Memory model
//
// In the terminology of [the Go memory model], the n'th call to
// [SNZIRWMutex.Unlock] "synchronizes before" the m'th call to Lock for any
// n < m, just as for [sync.Mutex]. For any call to RLock, there exists an n
// such that the n'th call to Unlock "synchronizes before" that call to
// RLock, and the corresponding call to [SNZIRWMutex.RUnlock] "synchronizes
// before" the n+1'th call to Lock.
//
// # Deviations from sync.RWMutex
//
// Unlike [sync.RWMutex], SNZIRWMutex does not detect and report an
// unbalanced RUnlock (an RUnlock with no matching RLock) as a run-time
// error. An unbalanced RUnlock is a programming error and its effect is
// undefined. Unbalanced Unlock calls are still reported, because they are
// caught by the embedded writer [sync.Mutex].
//
// [the Go memory model]: https://go.dev/ref/mem
type SNZIRWMutex struct {
	inited atomic.Bool
	initMu sync.Mutex

	w sync.Mutex // held by a writer for its entire critical section

	// root is the C-SNZI root: the closed bit plus the surplus. Readers
	// touch it only on a leaf's 0 <-> nonzero transition; writers read it
	// once per drain iteration.
	root atomic.Uint64

	// leaves holds one C-SNZI leaf counter per P, each on its own cache
	// line.
	leaves *stripe

	// gate is closed and replaced by a writer's Unlock to release readers
	// that found the indicator closed. Unlike [RWMutex], which signals on
	// every reader departure, this costs one channel operation per writer -
	// and none at all when parked is zero, which is the common case.
	//
	// parked counts readers in waitForWriter; see wakeReaders.
	parked atomic.Int64
	gateMu sync.Mutex
	gate   chan struct{}
}

// init lazily constructs the fields a zero-value SNZIRWMutex needs, so that,
// as with [sync.RWMutex], the zero value is ready to use.
func (rw *SNZIRWMutex) init() {
	if rw.inited.Load() {
		return
	}
	rw.initSlow()
}

//go:noinline
func (rw *SNZIRWMutex) initSlow() {
	rw.initMu.Lock()
	defer rw.initMu.Unlock()
	if rw.inited.Load() {
		// Another goroutine finished initializing while we were waiting
		// for initMu.
		return
	}
	rw.leaves = newStripe()
	rw.gate = make(chan struct{})
	rw.inited.Store(true)
}

// rootArrive registers one arrival with the root, reporting whether it
// succeeded. It fails only if the indicator is closed, which means a writer
// holds or is acquiring the lock.
func (rw *SNZIRWMutex) rootArrive() bool {
	for {
		s := rw.root.Load()
		if s&snziClosedBit != 0 {
			return false
		}
		if rw.root.CompareAndSwap(s, s+1) {
			return true
		}
	}
}

// rootDepart deregisters one arrival from the root, preserving the closed
// bit. A surplus of zero means the caller has departed more times than it
// arrived, which is an unbalanced RUnlock; rather than corrupt the closed
// bit by underflowing into it, rootDepart returns without doing anything.
func (rw *SNZIRWMutex) rootDepart() {
	for {
		s := rw.root.Load()
		if s&snziSurplus == 0 {
			return
		}
		if rw.root.CompareAndSwap(s, s-1) {
			return
		}
	}
}

// leafArrive performs a C-SNZI Arrive at leaf, reporting whether it
// succeeded. It fails only if the indicator is closed.
//
// The 0 -> 1 transition registers with the root before claiming the leaf,
// never after: registering first means the root's surplus is an upper bound
// on the number of readers at every instant, so a writer that observes a
// zero surplus can be certain no reader is in flight. If the leaf is claimed
// by someone else in the meantime, the registration is handed back.
func (rw *SNZIRWMutex) leafArrive(leaf *uint64) bool {
	for {
		c := atomic.LoadUint64(leaf)
		if c > 0 {
			if atomic.CompareAndSwapUint64(leaf, c, c+1) {
				return true
			}
			continue
		}
		if !rw.rootArrive() {
			return false
		}
		if atomic.CompareAndSwapUint64(leaf, 0, 1) {
			return true
		}
		// Another arrival claimed this leaf between our load and our CAS,
		// so it owns the root registration; give ours back and retry.
		rw.rootDepart()
	}
}

// tryLeafDepart performs a C-SNZI Depart at leaf, reporting whether it found
// a nonzero count to decrement.
func (rw *SNZIRWMutex) tryLeafDepart(leaf *uint64) bool {
	for {
		c := atomic.LoadUint64(leaf)
		if c == 0 {
			return false
		}
		if atomic.CompareAndSwapUint64(leaf, c, c-1) {
			if c == 1 {
				rw.rootDepart()
			}
			return true
		}
	}
}

// arrive performs a full reader arrival: a C-SNZI Arrive followed by the
// writer-preference check. It reports whether the reader may proceed.
//
// Correctness note. Go's sync/atomic operations are sequentially consistent
// (https://go.dev/ref/mem), so there is a single total order over every leaf
// CAS and every access of root. Suppose a reader's leaf CAS succeeds and the
// root load below then observes the indicator open. The load returning
// "open" places it before any writer's closing CAS in that total order, and
// the leaf CAS precedes the load in program order; a writer's closing CAS
// precedes all of its drain loads, in program order. So the writer's drain
// observes this leaf as registered - and it stays registered until this very
// reader departs, since a leaf deregisters only on returning to zero.
// Therefore no writer can complete Lock while this reader holds the lock.
//
// Conversely, a reader that observes the indicator closed backs out and
// waits, which is what makes a blocked Lock exclude new readers exactly,
// rather than merely eventually.
func (rw *SNZIRWMutex) arrive(leaf *uint64) bool {
	if !rw.leafArrive(leaf) {
		// Refused at the root; nothing was registered, so nothing to undo.
		return false
	}
	if rw.root.Load()&snziClosedBit == 0 {
		return true
	}
	// A writer closed the indicator after we incremented an
	// already-registered leaf. Back out.
	rw.depart(leaf)
	return false
}

// depart performs a full reader departure from leaf, falling back to any
// nonempty leaf if this one is empty. See departAnyLeaf.
func (rw *SNZIRWMutex) depart(leaf *uint64) {
	if rw.tryLeafDepart(leaf) {
		return
	}
	// This P's leaf is empty, so the unit this reader is giving back is
	// recorded on some other leaf; see departAnyLeaf.
	//
	// The retry is not optional, and getting this wrong is a liveness bug
	// rather than merely a slow path. A single scan can legitimately observe
	// every leaf at zero even though this reader still owes a departure,
	// because a unit is briefly invisible while a concurrent arrival has
	// registered with the root but not yet claimed its leaf, and because two
	// concurrent scans can race for the same leaf so that the loser's scan
	// passes indices the winner has already emptied. Giving up in that
	// window drops the departure for good: the leaf total stays one too
	// high, the root surplus never reaches zero, and the next writer spins
	// in closeIndicator forever.
	//
	// Retrying terminates. At every instant the total across all leaves
	// equals the number of readers that hold the lock and have not finished
	// departing, and this reader is one of them, so at least one unit exists
	// and is either already visible or belongs to an in-flight arrival that
	// is about to publish it.
	for spins := 0; !rw.departAnyLeaf(); spins++ {
		if spins < snziDrainSpins {
			runtime_doSpin()
		} else {
			runtime.Gosched()
		}
	}
}

// departAnyLeaf decrements some nonempty leaf, reporting whether it found
// one.
//
// It is the fallback for a reader whose goroutine migrated to a different P
// between RLock and RUnlock, or whose RUnlock was called from a different
// goroutine entirely - both of which [sync.RWMutex] permits. Which leaf is
// decremented does not matter: what a writer waits on is the root's surplus
// reaching zero, and the surplus reaches zero exactly when every leaf is
// empty, which in turn happens exactly when the total across all leaves - one
// per active reader, regardless of where each reader's count was recorded -
// reaches zero.
//
// It takes time proportional to GOMAXPROCS, but only on the migration path.
func (rw *SNZIRWMutex) departAnyLeaf() bool {
	st := rw.leaves
	n := int(st.stripeCap.Load())
	block := unsafe.Slice(st.block.Load(), n)
	for i := range n {
		if rw.tryLeafDepart(block[i]) {
			return true
		}
	}
	return false
}

// RLock locks rw for reading.
//
// It should not be used for recursive read locking; a blocked Lock call
// excludes new readers from acquiring the lock. See the documentation on the
// SNZIRWMutex type.
func (rw *SNZIRWMutex) RLock() {
	rw.init()
	for {
		pid := runtime_procPin()
		ok := rw.arrive(rw.leaves.get(pid))
		runtime_procUnpin()
		if ok {
			return
		}
		// The indicator is closed: a writer holds or is acquiring the
		// lock. Wait for it to finish, then retry from the top, since
		// another writer may race in ahead of us.
		rw.waitForWriter()
	}
}

// TryRLock tries to lock rw for reading and reports whether it succeeded.
//
// Note that while correct uses of TryRLock do exist, they are rare, and use
// of TryRLock is often a sign of a deeper problem in a particular use of
// mutexes.
func (rw *SNZIRWMutex) TryRLock() bool {
	rw.init()
	pid := runtime_procPin()
	ok := rw.arrive(rw.leaves.get(pid))
	runtime_procUnpin()
	return ok
}

// RUnlock undoes a single RLock call; it does not affect other simultaneous
// readers. RUnlock need not be called by the same goroutine that called
// RLock, matching [sync.RWMutex]'s documented allowance for Lock/Unlock. It
// is a run-time error if rw is not locked for reading on entry to RUnlock,
// but see the type documentation: unlike [sync.RWMutex], SNZIRWMutex does
// not detect this case.
func (rw *SNZIRWMutex) RUnlock() {
	rw.init()
	pid := runtime_procPin()
	leaf := rw.leaves.get(pid)
	runtime_procUnpin()
	rw.depart(leaf)
}

// closeIndicator sets the closed bit, blocking new arrivals, then waits for
// the surplus to drain to zero. On return, no reader holds the lock and none
// can acquire it until openIndicator is called.
func (rw *SNZIRWMutex) closeIndicator() {
	for {
		s := rw.root.Load()
		if rw.root.CompareAndSwap(s, s|snziClosedBit) {
			break
		}
	}
	for spins := 0; rw.root.Load()&snziSurplus != 0; spins++ {
		if spins < snziDrainSpins {
			runtime_doSpin()
		} else {
			runtime.Gosched()
		}
	}
}

// openIndicator clears the closed bit, admitting new readers.
func (rw *SNZIRWMutex) openIndicator() {
	for {
		s := rw.root.Load()
		if rw.root.CompareAndSwap(s, s&^snziClosedBit) {
			return
		}
	}
}

// wakeReaders releases every reader parked in waitForWriter by closing the
// current gate channel and installing a fresh one. It is called once per
// writer release, not once per reader.
//
// The parked count is checked first because the uncontended case dominates:
// with no reader waiting there is nothing to wake, and taking gateMu to close
// and reallocate a channel would then be pure overhead on every Unlock. That
// overhead is not marginal - it is most of what an uncontended Unlock costs.
//
// Skipping the wakeup cannot lose one. The caller has already cleared the
// closed bit before calling here, and sync/atomic operations are sequentially
// consistent (https://go.dev/ref/mem), so there is a single total order over
// the closed bit and parked. Take any reader that parks. Its parked.Add(1)
// precedes its own load of the closed bit in program order. If this load of
// parked returns zero, that load precedes the reader's Add in the total
// order, so the caller's earlier clearing of the closed bit precedes it too -
// and therefore the reader's subsequent load of the closed bit sees it clear
// and the reader does not park at all.
func (rw *SNZIRWMutex) wakeReaders() {
	if rw.parked.Load() == 0 {
		return
	}
	rw.gateMu.Lock()
	ch := rw.gate
	rw.gate = make(chan struct{})
	rw.gateMu.Unlock()
	close(ch)
}

// waitForWriter blocks until a writer releases the lock.
//
// The gate channel is captured before the closed bit is re-checked, which is
// what makes the wakeup race-free: openIndicator always runs before
// wakeReaders swaps the channel, so a reader that still observes the
// indicator closed necessarily captured a channel that wakeReaders has yet
// to close. Observing an already-closed channel is harmless - RLock simply
// retries.
//
// parked is incremented before the closed bit is read, which is what lets
// wakeReaders skip the channel work when it is zero; see the argument there.
func (rw *SNZIRWMutex) waitForWriter() {
	rw.parked.Add(1)
	rw.gateMu.Lock()
	ch := rw.gate
	rw.gateMu.Unlock()
	if rw.root.Load()&snziClosedBit != 0 {
		<-ch
	}
	rw.parked.Add(-1)
}

// Lock locks rw for writing. If the lock is already locked for reading or
// writing, Lock blocks until the lock is available.
//
// Lock is O(1) in GOMAXPROCS: it reads the single root word rather than
// summing per-P state.
func (rw *SNZIRWMutex) Lock() {
	rw.init()
	rw.w.Lock() // exclude other writers
	rw.closeIndicator()
}

// TryLock tries to lock rw for writing and reports whether it succeeded.
//
// Note that while correct uses of TryLock do exist, they are rare, and use
// of TryLock is often a sign of a deeper problem in a particular use of
// mutexes.
func (rw *SNZIRWMutex) TryLock() bool {
	rw.init()
	if !rw.w.TryLock() {
		return false
	}
	// Close first, then look: closing before reading the surplus is what
	// guarantees no reader can slip in behind the check.
	for {
		s := rw.root.Load()
		if rw.root.CompareAndSwap(s, s|snziClosedBit) {
			break
		}
	}
	if rw.root.Load()&snziSurplus != 0 {
		// Readers are active; give up rather than wait.
		rw.openIndicator()
		rw.wakeReaders()
		rw.w.Unlock()
		return false
	}
	return true
}

// Unlock unlocks rw for writing. It is a run-time error if rw is not locked
// for writing on entry to Unlock; this is enforced by the embedded writer
// [sync.Mutex].
//
// As with [sync.RWMutex], a locked SNZIRWMutex is not associated with a
// particular goroutine. One goroutine may [SNZIRWMutex.Lock] a SNZIRWMutex
// and then arrange for another goroutine to Unlock it.
func (rw *SNZIRWMutex) Unlock() {
	rw.openIndicator()
	rw.wakeReaders()
	rw.w.Unlock()
}

// RLocker returns a [sync.Locker] interface that implements the Lock and
// Unlock methods by calling rw.RLock and rw.RUnlock.
func (rw *SNZIRWMutex) RLocker() sync.Locker {
	return (*snziRLocker)(rw)
}

type snziRLocker SNZIRWMutex

func (r *snziRLocker) Lock()   { (*SNZIRWMutex)(r).RLock() }
func (r *snziRLocker) Unlock() { (*SNZIRWMutex)(r).RUnlock() }
