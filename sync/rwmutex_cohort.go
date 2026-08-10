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

const (
	// cohortGroupSize is how many Ps share one reader-indicator counter and
	// one writer cohort. It stands in for a NUMA node; see the discussion of
	// Go's lack of topology information in the CohortRWMutex documentation.
	//
	// The default is 1, chosen by measurement rather than by theory, and the
	// measurement is worth recording because it is really a result about
	// C-RW-WP on single-socket hardware. Sweeping this constant on a 10-core
	// M1 Max (BenchmarkRWMutexReadOnly, ns/op, median of 3):
	//
	//	group size    1      2      4      8
	//	read-only    3.5    7.4   19.1   24.5
	//	1% writes   19.5   21.3   24.7   37.3
	//	10% writes  40.0   44.3   47.5   51.5
	//
	// Degradation is monotonic in group size on every mix. That is the
	// expected outcome, not a defect: grouping trades reader contention for a
	// narrower writer scan and for cache locality across a batch of
	// same-node writers, and on a single socket there is no interconnect to
	// keep traffic off, so the trade buys nothing and the contention is pure
	// cost.
	//
	// Setting this to 1 therefore gives every P its own counter and its own
	// cohort - which means the reader indicator degenerates to the per-P
	// scheme [RWMutex] already uses, and writer batching almost never fires,
	// since it requires a second writer waiting on the same P. In other
	// words, the configuration that measures best here is the one in which
	// C-RW-WP's distinguishing machinery is inactive. Its value lives
	// entirely in the NUMA locality this hardware cannot exhibit; raise this
	// constant to the cores-per-socket count on genuinely multi-socket
	// hardware, where the paper's results were obtained.
	cohortGroupSize = 1

	// cohortMaxBatch bounds how many writers in a row may be handed the
	// lock within one group before it is released globally. Without a
	// bound, a stream of same-group writers could starve both other groups
	// and all readers.
	cohortMaxBatch = 64

	// cohortDrainSpins is how many times a writer spins while draining
	// readers before yielding its P.
	cohortDrainSpins = 30
)

// cohortWriterGroup is the per-group half of the cohort lock: a local mutex
// that serializes writers within the group, and the bookkeeping needed to
// pass the global lock directly between them.
//
// batch and holdsGlobal are guarded by local - they are read and written
// only by the goroutine currently holding it.
type cohortWriterGroup struct {
	local sync.Mutex

	// waiters counts writers that are blocked on, or about to block on,
	// local. A releasing writer consults it to decide whether a same-group
	// successor exists.
	waiters atomic.Int32

	// batch counts consecutive intra-group handoffs.
	batch int

	// holdsGlobal reports whether this group currently owns the global
	// writer lock. It stays true across a handoff, which is what lets the
	// successor skip acquiring the global lock.
	holdsGlobal bool
}

// CohortRWMutex is a reader/writer mutual exclusion lock with the same
// semantics and method set as [sync.RWMutex]: the lock can be held by an
// arbitrary number of readers or a single writer, the zero value is an
// unlocked mutex ready for use, and it must not be copied after first use.
//
// # Algorithm
//
// CohortRWMutex implements C-RW-WP, the writer-preference member of the
// NUMA-aware reader-writer lock family introduced by Irina Calciu, Dave
// Dice, Yossi Lev, Victor Luchangco, Virendra Marathe and Nir Shavit in
// "NUMA-Aware Reader-Writer Locks" (PPoPP '13), which builds the writer side
// out of the lock cohorting technique of Dice, Marathe and Shavit ("Lock
// Cohorting: A General Technique for Designing NUMA Locks", PPoPP '12). See
// REFERENCES.md in this directory for full citations.
//
// The design has two halves, and they address different costs.
//
// The read side is a distributed reader indicator with one counter per
// group rather than one per P. Grouping matters in both directions: the
// counter's cache line stays within a group, so readers on different groups
// never contend, while a writer's drain scans only GOMAXPROCS/4 counters
// instead of GOMAXPROCS of them. Per-node indicators are the sweet spot on
// real hardware, because the coherence traffic worth eliminating is the
// cross-interconnect kind - intra-socket line sharing is an order of
// magnitude cheaper.
//
// The write side is a cohort lock: a global mutex plus a per-group mutex. A
// writer releasing the lock hands it directly to another writer in its own
// group, if one is waiting, without releasing the global mutex - up to
// cohortMaxBatch consecutive handoffs. This is the half that actually
// carries the NUMA win, and it is not about the lock word: a run of
// same-group writers keeps the *protected data's* working set resident in
// one cache hierarchy instead of dragging every modified line across the
// interconnect on each handoff.
//
// WP is writer preference. Readers check a writer-present flag after
// incrementing their counter and back out if a writer has announced itself,
// so a blocked Lock excludes new readers.
//
// # The Go caveat
//
// Go exposes no NUMA topology. There is no node ID, exported or internal,
// and a P has no stable affinity to a core, let alone a socket: the runtime
// hands Ps between Ms and the OS migrates Ms freely. This implementation
// therefore groups by P index, as a proxy: with cohortGroupSize at 4, Ps 0-3
// form one group, 4-7 the next, and so on. The proxy makes the cohort handoff
// structurally correct and narrows the writer's scan, but it cannot guarantee
// that a group corresponds to a socket, so the cache-locality benefit - the
// half that actually carries the NUMA win - is opportunistic rather than
// assured. On Linux one could do better with getcpu(2) via the vDSO plus
// /sys/devices/system/node, at the cost of portability and of fighting
// P-to-M-to-CPU churn.
//
// Consequently, on the single-socket hardware this package has been measured
// on, CohortRWMutex has nothing to offer over [RWMutex] or [SNZIRWMutex]: see
// the sweep recorded on cohortGroupSize, where the best-measuring
// configuration is precisely the one that switches C-RW-WP's distinguishing
// machinery off. Treat this implementation as untested rather than as
// evaluated: the design targets multi-socket machines, and the result that
// would justify it cannot be produced on one socket.
//
// # Memory model
//
// In the terminology of [the Go memory model], the n'th call to
// [CohortRWMutex.Unlock] "synchronizes before" the m'th call to Lock for any
// n < m, just as for [sync.Mutex]. For any call to RLock, there exists an n
// such that the n'th call to Unlock "synchronizes before" that call to
// RLock, and the corresponding call to [CohortRWMutex.RUnlock] "synchronizes
// before" the n+1'th call to Lock.
//
// # Deviations from sync.RWMutex
//
// Unlike [sync.RWMutex], CohortRWMutex does not detect and report an
// unbalanced RUnlock as a run-time error. An unbalanced RUnlock is a
// programming error and its effect is undefined. Unbalanced Unlock calls are
// still reported, because they are caught by the underlying [sync.Mutex].
//
// [the Go memory model]: https://go.dev/ref/mem
type CohortRWMutex struct {
	inited atomic.Bool
	initMu sync.Mutex

	// writing is set for as long as any writer holds the lock, including
	// across intra-group handoffs, and is what gives the lock its writer
	// preference.
	writing atomic.Bool

	// readers holds one reader counter per group, each on its own cache
	// line, reusing the same striped allocator as [Counter].
	readers *stripe

	// global is the outer half of the cohort lock; groups holds the inner
	// halves.
	global sync.Mutex
	groups []cohortWriterGroup

	// curGroup is the group of the writer currently holding the lock. It is
	// written and read only under that writer's group mutex.
	curGroup int

	// gate is closed and replaced when a writer fully releases the lock, to
	// wake readers that backed out. parked counts readers waiting on it; see
	// wakeReaders.
	parked atomic.Int64
	gateMu sync.Mutex
	gate   chan struct{}
}

// init lazily constructs the fields a zero-value CohortRWMutex needs, so
// that, as with [sync.RWMutex], the zero value is ready to use.
func (rw *CohortRWMutex) init() {
	if rw.inited.Load() {
		return
	}
	rw.initSlow()
}

//go:noinline
func (rw *CohortRWMutex) initSlow() {
	rw.initMu.Lock()
	defer rw.initMu.Unlock()
	if rw.inited.Load() {
		// Another goroutine finished initializing while we were waiting
		// for initMu.
		return
	}
	rw.readers = newStripe()
	// Size the group table from GOMAXPROCS, but never shrink below one
	// group. Ps that appear later, if GOMAXPROCS grows, fold into the last
	// group; that costs contention, not correctness.
	n := max((runtime.GOMAXPROCS(0)+cohortGroupSize-1)/cohortGroupSize, 1)
	rw.groups = make([]cohortWriterGroup, n)
	rw.gate = make(chan struct{})
	rw.inited.Store(true)
}

// group returns the group index for the given P.
func (rw *CohortRWMutex) group(pid int) int {
	g := pid / cohortGroupSize
	if g >= len(rw.groups) {
		g = len(rw.groups) - 1
	}
	return g
}

// readerCounter returns the reader counter for the current P's group. The
// caller must have the current P pinned.
func (rw *CohortRWMutex) readerCounter(pid int) *uint64 {
	return rw.readers.get(rw.group(pid))
}

// sumReaders returns the number of readers currently holding the lock. It
// takes time proportional to the number of groups, that is, to
// GOMAXPROCS/cohortGroupSize.
//
// Individual counters may wrap below zero when a goroutine migrates between
// RLock and RUnlock and so decrements a different group's counter than it
// incremented. Unsigned wraparound makes the total come out right anyway.
func (rw *CohortRWMutex) sumReaders() int64 {
	st := rw.readers
	n := min(int(st.stripeCap.Load()), len(rw.groups))
	block := unsafe.Slice(st.block.Load(), n)
	var total int64
	for i := range n {
		total += int64(atomic.LoadUint64(block[i]))
	}
	return total
}

// drainReaders waits for every reader to depart. The caller must already
// have set writing, so no new reader can be admitted.
func (rw *CohortRWMutex) drainReaders() {
	for spins := 0; rw.sumReaders() != 0; spins++ {
		if spins < cohortDrainSpins {
			runtime_doSpin()
		} else {
			runtime.Gosched()
		}
	}
}

// wakeReaders releases every reader parked in waitForWriter. It is called
// once per full writer release, not once per reader departure.
//
// With no reader parked there is nothing to wake, and closing and
// reallocating a channel under gateMu would be pure overhead on a path every
// Unlock takes. Skipping it cannot lose a wakeup: the caller clears writing
// before calling here, and sync/atomic is sequentially consistent
// (https://go.dev/ref/mem), so a reader whose parked.Add(1) this load misses
// must run its own load of writing after the caller cleared it, and so never
// parks. See the fuller argument on SNZIRWMutex.wakeReaders.
func (rw *CohortRWMutex) wakeReaders() {
	if rw.parked.Load() == 0 {
		return
	}
	rw.gateMu.Lock()
	ch := rw.gate
	rw.gate = make(chan struct{})
	rw.gateMu.Unlock()
	close(ch)
}

// waitForWriter blocks until a writer fully releases the lock. The gate
// channel is captured before writing is re-checked, so a reader that still
// observes a writer necessarily holds a channel that has yet to be closed.
//
// parked is incremented before writing is read, which is what lets
// wakeReaders skip the channel work when it is zero.
func (rw *CohortRWMutex) waitForWriter() {
	rw.parked.Add(1)
	rw.gateMu.Lock()
	ch := rw.gate
	rw.gateMu.Unlock()
	if rw.writing.Load() {
		<-ch
	}
	rw.parked.Add(-1)
}

// RLock locks rw for reading.
//
// It should not be used for recursive read locking; a blocked Lock call
// excludes new readers from acquiring the lock. See the documentation on the
// CohortRWMutex type.
func (rw *CohortRWMutex) RLock() {
	rw.init()
	for {
		pid := runtime_procPin()
		ctr := rw.readerCounter(pid)
		atomic.AddUint64(ctr, 1)
		runtime_procUnpin()
		if !rw.writing.Load() {
			return
		}
		// A writer has announced itself. Undo the arrival and wait. The
		// undo targets the counter we incremented, so it cannot be lost.
		atomic.AddUint64(ctr, ^uint64(0))
		rw.waitForWriter()
	}
}

// TryRLock tries to lock rw for reading and reports whether it succeeded.
//
// Note that while correct uses of TryRLock do exist, they are rare, and use
// of TryRLock is often a sign of a deeper problem in a particular use of
// mutexes.
func (rw *CohortRWMutex) TryRLock() bool {
	rw.init()
	pid := runtime_procPin()
	ctr := rw.readerCounter(pid)
	atomic.AddUint64(ctr, 1)
	runtime_procUnpin()
	if rw.writing.Load() {
		atomic.AddUint64(ctr, ^uint64(0))
		return false
	}
	return true
}

// RUnlock undoes a single RLock call; it does not affect other simultaneous
// readers. RUnlock need not be called by the same goroutine that called
// RLock, matching [sync.RWMutex]'s documented allowance for Lock/Unlock. It
// is a run-time error if rw is not locked for reading on entry to RUnlock,
// but see the type documentation: unlike [sync.RWMutex], CohortRWMutex does
// not detect this case.
func (rw *CohortRWMutex) RUnlock() {
	rw.init()
	pid := runtime_procPin()
	atomic.AddUint64(rw.readerCounter(pid), ^uint64(0))
	runtime_procUnpin()
}

// Lock locks rw for writing. If the lock is already locked for reading or
// writing, Lock blocks until the lock is available.
func (rw *CohortRWMutex) Lock() {
	rw.init()

	pid := runtime_procPin()
	gi := rw.group(pid)
	runtime_procUnpin()

	g := &rw.groups[gi]
	g.waiters.Add(1)
	g.local.Lock()
	g.waiters.Add(-1)

	if !g.holdsGlobal {
		// No same-group predecessor handed us the global lock.
		rw.global.Lock()
		g.holdsGlobal = true
	}
	rw.curGroup = gi

	// writing may already be set if we were handed the lock within our
	// cohort, in which case readers were never let back in and the drain
	// below finds nothing to do.
	rw.writing.Store(true)
	rw.drainReaders()
}

// TryLock tries to lock rw for writing and reports whether it succeeded.
//
// Note that while correct uses of TryLock do exist, they are rare, and use
// of TryLock is often a sign of a deeper problem in a particular use of
// mutexes.
func (rw *CohortRWMutex) TryLock() bool {
	rw.init()

	pid := runtime_procPin()
	gi := rw.group(pid)
	runtime_procUnpin()

	g := &rw.groups[gi]
	if !g.local.TryLock() {
		return false
	}
	if !g.holdsGlobal {
		if !rw.global.TryLock() {
			g.local.Unlock()
			return false
		}
		g.holdsGlobal = true
	}
	rw.curGroup = gi

	// Announce before looking, so that no reader can slip past the check.
	rw.writing.Store(true)
	if rw.sumReaders() != 0 {
		rw.releaseWriter(true)
		return false
	}
	return true
}

// Unlock unlocks rw for writing. It is a run-time error if rw is not locked
// for writing on entry to Unlock; this is enforced by the underlying
// [sync.Mutex].
//
// As with [sync.RWMutex], a locked CohortRWMutex is not associated with a
// particular goroutine. One goroutine may [CohortRWMutex.Lock] a
// CohortRWMutex and then arrange for another goroutine to Unlock it.
func (rw *CohortRWMutex) Unlock() {
	rw.releaseWriter(false)
}

// releaseWriter performs the cohort release. If a writer from the same group
// is waiting and the batch bound has not been reached, the global lock is
// retained and only the group lock changes hands, keeping readers excluded
// so the successor's drain is a no-op. Otherwise the lock is released
// completely and readers are admitted.
//
// force skips the handoff, which TryLock needs: a failed TryLock must not
// leave the lock held on a successor's behalf.
func (rw *CohortRWMutex) releaseWriter(force bool) {
	g := &rw.groups[rw.curGroup]

	if !force && g.batch < cohortMaxBatch && g.waiters.Load() > 0 {
		g.batch++
		// Hand the global lock, and the exclusion of readers, straight to
		// a same-group successor.
		g.local.Unlock()
		return
	}

	g.batch = 0
	g.holdsGlobal = false
	rw.writing.Store(false)
	rw.wakeReaders()
	rw.global.Unlock()
	g.local.Unlock()
}

// RLocker returns a [sync.Locker] interface that implements the Lock and
// Unlock methods by calling rw.RLock and rw.RUnlock.
func (rw *CohortRWMutex) RLocker() sync.Locker {
	return (*cohortRLocker)(rw)
}

type cohortRLocker CohortRWMutex

func (r *cohortRLocker) Lock()   { (*CohortRWMutex)(r).RLock() }
func (r *cohortRLocker) Unlock() { (*CohortRWMutex)(r).RUnlock() }
