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
	// bravoTableSize is the number of slots in the process-wide visible
	// readers table. It must be a power of two. At 16 bytes per slot the whole
	// table is 64 KiB, shared by every BravoRWMutex in the process - which is
	// the entire point; see the type documentation.
	bravoTableSize = 4096

	// bravoInhibitFactor multiplies the measured cost of a bias revocation to
	// get the period for which reader bias stays disabled afterwards. The
	// paper uses 9.
	bravoInhibitFactor = 9

	// bravoDrainSpins is how many times a revoking writer spins on a slot
	// before yielding its P.
	bravoDrainSpins = 30

	// bravoWindowFactor overprovisions each lock's slot window relative to
	// GOMAXPROCS, to keep hash collisions between concurrent readers rare.
	bravoWindowFactor = 4
)

// bravoSlot is one entry in the visible readers table.
//
// A slot is owned by (lock, owner) jointly. lock is what a revoking writer
// scans for; owner is what a reader matches to find the slot it claimed. Both
// are needed: the writer must not care which goroutine holds a slot, and the
// reader must not release a slot belonging to anyone else.
//
// The two words are written in an order that leaves no state a scanner can
// mistake for an owned slot. A claim sets lock and then owner, so the
// intermediate state is (rw, 0); a release clears owner and then lock, so the
// intermediate state is again (rw, 0). Since goToken never returns 0 on a
// supported architecture, no reader ever matches owner == 0, and the writer's
// drain - which waits on lock alone - correctly treats the whole interval as
// occupied.
type bravoSlot struct {
	lock  atomic.Pointer[BravoRWMutex]
	owner atomic.Uintptr
}

// bravoTable is the process-wide visible readers table shared by every
// BravoRWMutex.
var bravoTable [bravoTableSize]bravoSlot

// BravoRWMutex is a reader/writer mutual exclusion lock with the method set of
// [sync.RWMutex]: the lock can be held by an arbitrary number of readers or a
// single writer, the zero value is an unlocked mutex ready for use, and it
// must not be copied after first use.
//
// It has one semantic deviation from [sync.RWMutex], and it is not a small
// one. See "Deviations" below before using this type.
//
// # Algorithm
//
// BravoRWMutex implements BRAVO - "Biased Locking for Reader-Writer Locks", by
// Dave Dice and Alex Kogan (USENIX ATC '19). See REFERENCES.md in this
// directory for the full citation.
//
// BRAVO is less a lock than a reader-scalability layer bolted onto one.
// BravoRWMutex embeds an ordinary [sync.RWMutex] and, while the lock is in
// "biased" mode, lets readers bypass it entirely:
//
//   - A reader hashes the lock's address together with its own goroutine
//     identity to a slot in a process-wide table and claims the slot with a
//     single CAS. A successful claim is the read lock; the embedded RWMutex,
//     and its centrally contended reader counter, are never touched.
//   - A writer takes the embedded RWMutex, clears the bias flag so no further
//     slots can be claimed, and then waits for the slots belonging to this
//     lock to empty.
//
// The distinctive part is what happens next. Having paid to revoke bias, the
// writer measures how long that took and inhibits bias for a multiple of that
// duration. During the inhibit period readers fall back to the embedded
// RWMutex, so a write-heavy phase degrades to plain [sync.RWMutex] behavior
// instead of making every writer pay a table scan. When writes subside, the
// first slow-path reader past the deadline re-enables bias. The lock tunes
// itself; callers need not know the read/write ratio in advance.
//
// # Why this over a distributed reader count
//
// A per-P or per-node reader count ([RWMutex], [CohortRWMutex], Linux's
// percpu_rw_semaphore) costs O(GOMAXPROCS) memory *per lock instance*. That is
// affordable for a handful of hot singletons and ruinous for a program holding
// many - which is why Linux restricts percpu_rw_semaphore to a few global
// locks. BRAVO amortizes one shared table across every lock in the process, so
// a BravoRWMutex costs a few words no matter how many exist. That, not raw
// read throughput, is the property it exists to provide, and
// [BenchmarkRWMutexManyLocks] is where to look for it.
//
// # Deviations from sync.RWMutex
//
// **RUnlock must be called from the goroutine that called RLock.**
// [sync.RWMutex] explicitly permits releasing a read lock from a different
// goroutine; BravoRWMutex does not, and doing so will panic (or, worse,
// misbehave) rather than work. Everything else - writer preference, migration
// between Ps, the zero value, TryLock/TryRLock - matches.
//
// The restriction is inherent, not an oversight. BRAVO's read-unlock in the
// paper consumes a token returned by its read-lock, saying which path the
// reader took. RUnlock takes no arguments, so the token has to come from
// somewhere else, and goroutine identity is the only thing available - which
// is precisely what forbids releasing from another goroutine. Inferring the
// path instead (release a slot if one exists, else the underlying lock) makes
// RUnlock a guess between two disjoint reader populations; that guess is
// count-preserving in aggregate but not exact per reader, and an earlier
// prototype of this type doing exactly that deadlocked under benchmark load.
// Making releases interchangeable so that any goroutine can retire any
// reader's registration removes the need for a token altogether - and that is
// C-SNZI, which this package provides as [SNZIRWMutex].
//
// For the same reason as the other implementations here, an unbalanced RUnlock
// is not detected.
//
// Java reached the same fork and resolved it the same way: StampedLock returns
// a stamp from every acquire and requires it back on release, and pays for
// that by not implementing ReadWriteLock and not being reentrant. Rust does
// not face the fork at all, because RwLockReadGuard is RAII and the guard can
// carry the token implicitly.
//
// # Portability
//
// The goroutine token comes from the g pseudo-register via a two-instruction
// assembly function; see goToken. On architectures without one the token is 0,
// the biased fast path is disabled entirely, and BravoRWMutex degenerates to a
// thin wrapper over [sync.RWMutex] - slower, but correct, and with the
// cross-goroutine restriction lifted since there is no fast path to attribute.
//
// # Memory model
//
// In the terminology of [the Go memory model], the n'th call to
// [BravoRWMutex.Unlock] "synchronizes before" the m'th call to Lock for any
// n < m, just as for [sync.Mutex]. For any call to RLock, there exists an n
// such that the n'th call to Unlock "synchronizes before" that call to RLock,
// and the corresponding call to [BravoRWMutex.RUnlock] "synchronizes before"
// the n+1'th call to Lock.
//
// [the Go memory model]: https://go.dev/ref/mem
type BravoRWMutex struct {
	inited atomic.Bool
	initMu sync.Mutex

	// rbias reports whether readers may currently take the fast path. It is
	// read on every RLock and written only by a writer revoking bias, so in
	// steady state its cache line is Shared everywhere and never invalidated.
	rbias atomic.Bool

	// inhibitUntil is the runtime nanotime deadline before which bias must not
	// be re-enabled.
	inhibitUntil atomic.Int64

	// fastPossible reports whether any fast-path reader may currently hold
	// this lock. When false, RUnlock skips probing the table entirely. This is
	// an optimization: correctness does not depend on it, only on owner
	// matching.
	fastPossible atomic.Bool

	// base is this lock's hashed offset into bravoTable and windowMask+1 is
	// the number of consecutive slots it may use. Written once during
	// initialization, read-only afterwards.
	base       uint32
	windowMask uint32

	// biasable is false when goToken is unavailable, which disables the fast
	// path for the lifetime of the lock.
	biasable bool

	// underlying is the fallback lock, used by readers whenever bias is off or
	// a slot claim fails, and by every writer.
	underlying sync.RWMutex
}

// init lazily constructs the fields a zero-value BravoRWMutex needs, so that,
// as with [sync.RWMutex], the zero value is ready to use.
func (rw *BravoRWMutex) init() {
	if rw.inited.Load() {
		return
	}
	rw.initSlow()
}

//go:noinline
func (rw *BravoRWMutex) initSlow() {
	rw.initMu.Lock()
	defer rw.initMu.Unlock()
	if rw.inited.Load() {
		// Another goroutine finished initializing while we waited for initMu.
		return
	}

	// Spread lock addresses so that locks allocated adjacently do not land on
	// adjacent windows.
	rw.base = uint32(mix(uint64(uintptr(unsafe.Pointer(rw))))) & (bravoTableSize - 1)

	// Size the window to the next power of two at or above
	// bravoWindowFactor * GOMAXPROCS. Overprovisioning relative to the
	// expected number of concurrent readers is what keeps the birthday-problem
	// collision rate low; every collision costs a reader its fast path. The
	// window is also what a revoking writer scans, so this trades revocation
	// cost against fast-path hit rate, and the inhibit heuristic is what makes
	// that trade affordable.
	w := uint32(1)
	for w < bravoWindowFactor*uint32(runtime.GOMAXPROCS(0)) && w < bravoTableSize {
		w <<= 1
	}
	rw.windowMask = w - 1

	rw.biasable = goToken() != 0
	rw.rbias.Store(rw.biasable)

	// base, windowMask and biasable are published by this store: every reader
	// of them runs after observing inited, and atomic.Bool is sequentially
	// consistent.
	rw.inited.Store(true)
}

// mix is fmix64 from MurmurHash3, used to spread both lock addresses and
// goroutine tokens - neither of which has well-distributed low bits - across
// the table.
func mix(h uint64) uint64 {
	h ^= h >> 33
	h *= 0xff51afd7ed558ccd
	h ^= h >> 33
	h *= 0xc4ceb9fe1a85ec53
	h ^= h >> 33
	return h
}

// slotFor returns the one slot this lock uses for the given goroutine.
//
// Hashing the goroutine rather than the P is what makes RUnlock O(1): the same
// token yields the same slot, so a release recomputes the address instead of
// searching for it. It also decouples the number of concurrent fast-path
// readers from GOMAXPROCS - a P-indexed table admits at most one fast reader
// per P, which matters because a reader may block while holding the lock - and
// it makes the whole path immune to migration, since nothing about the slot
// depends on where the goroutine is running. The paper hashes the thread for
// the same reasons.
func (rw *BravoRWMutex) slotFor(token uintptr) *bravoSlot {
	i := rw.base + uint32(mix(uint64(token))&uint64(rw.windowMask))
	return &bravoTable[i&(bravoTableSize-1)]
}

// claimFastSlot attempts to claim this goroutine's slot, reporting whether it
// succeeded. Failure means another reader - of this lock or, after an address
// collision, of a different one - already holds the slot, and the caller must
// use the underlying lock.
func (rw *BravoRWMutex) claimFastSlot(token uintptr) bool {
	s := rw.slotFor(token)
	if !s.lock.CompareAndSwap(nil, rw) {
		return false
	}
	s.owner.Store(token)
	return true
}

// findMySlot returns the slot this lock holds on behalf of token, or nil. It
// probes exactly one slot.
func (rw *BravoRWMutex) findMySlot(token uintptr) *bravoSlot {
	s := rw.slotFor(token)
	if s.lock.Load() == rw && s.owner.Load() == token {
		return s
	}
	return nil
}

// releaseSlot gives back a slot this goroutine owns.
func (s *bravoSlot) release() {
	s.owner.Store(0)
	s.lock.Store(nil)
}

// windowEmpty reports whether any slot in this lock's window still points at
// it.
func (rw *BravoRWMutex) windowEmpty() bool {
	for i := uint32(0); i <= rw.windowMask; i++ {
		if bravoTable[(rw.base+i)&(bravoTableSize-1)].lock.Load() == rw {
			return false
		}
	}
	return true
}

// markFastPossible records that a fast-path reader may hold this lock, taking
// the store only when the flag is not already set.
func (rw *BravoRWMutex) markFastPossible() {
	if !rw.fastPossible.Load() {
		rw.fastPossible.Store(true)
	}
}

// maybeEnableBias re-enables reader bias if it is off and the inhibit period
// set by the last revocation has expired. It runs on the reader slow path,
// where the caller already holds the embedded read lock.
func (rw *BravoRWMutex) maybeEnableBias() {
	if rw.biasable && !rw.rbias.Load() && runtime_nanotime() >= rw.inhibitUntil.Load() {
		rw.rbias.Store(true)
	}
}

// tryFastRead attempts the biased read path, reporting whether it took the
// lock.
//
// Correctness note. sync/atomic operations are sequentially consistent
// (https://go.dev/ref/mem), so there is a single total order over the slot
// CAS and every access of rbias. Suppose the claim succeeds and the rbias load
// below returns true. That load must precede any revoking writer's
// rbias.Store(false) in the total order, and the slot CAS precedes the load in
// program order; the writer's store precedes all of its drain loads in program
// order. So a writer that revokes after this point necessarily observes this
// slot as occupied and waits for it. Conversely a reader that finds rbias
// already cleared backs its claim out before the writer can finish draining,
// because the drain is still waiting on the very slot it is releasing.
func (rw *BravoRWMutex) tryFastRead() bool {
	if !rw.rbias.Load() {
		return false
	}
	token := goToken()
	if token == 0 {
		return false
	}
	if !rw.claimFastSlot(token) {
		return false
	}
	if rw.rbias.Load() {
		rw.markFastPossible()
		return true
	}
	// A writer revoked bias between our first read and our claim. Give back
	// the slot we own - by identity, never "some slot" - and fall through to
	// the underlying lock.
	if s := rw.findMySlot(token); s != nil {
		s.release()
	}
	return false
}

// RLock locks rw for reading.
//
// It should not be used for recursive read locking; a blocked Lock call
// excludes new readers from acquiring the lock. See the documentation on the
// BravoRWMutex type, in particular the requirement that RUnlock be called from
// this same goroutine.
func (rw *BravoRWMutex) RLock() {
	rw.init()
	if rw.tryFastRead() {
		return
	}
	rw.underlying.RLock()
	rw.maybeEnableBias()
}

// TryRLock tries to lock rw for reading and reports whether it succeeded.
//
// Note that while correct uses of TryRLock do exist, they are rare, and use of
// TryRLock is often a sign of a deeper problem in a particular use of mutexes.
func (rw *BravoRWMutex) TryRLock() bool {
	rw.init()
	if rw.tryFastRead() {
		return true
	}
	if !rw.underlying.TryRLock() {
		return false
	}
	rw.maybeEnableBias()
	return true
}

// RUnlock undoes a single RLock call; it does not affect other simultaneous
// readers.
//
// Unlike [sync.RWMutex.RUnlock], this must be called from the goroutine that
// called RLock; see the type documentation. It is a run-time error if rw is
// not locked for reading on entry to RUnlock, but as with the other
// implementations in this package that case is not detected.
func (rw *BravoRWMutex) RUnlock() {
	rw.init()
	if rw.fastPossible.Load() {
		if token := goToken(); token != 0 {
			if s := rw.findMySlot(token); s != nil {
				s.release()
				return
			}
		}
	}
	rw.underlying.RUnlock()
}

// revokeBias clears the bias flag, waits for this lock's slots to empty, and
// then inhibits bias for a multiple of the time the revocation took. The
// caller must hold the embedded write lock.
func (rw *BravoRWMutex) revokeBias() {
	start := runtime_nanotime()
	rw.rbias.Store(false)
	for i := uint32(0); i <= rw.windowMask; i++ {
		s := &bravoTable[(rw.base+i)&(bravoTableSize-1)]
		for spins := 0; s.lock.Load() == rw; spins++ {
			if spins < bravoDrainSpins {
				runtime_doSpin()
			} else {
				runtime.Gosched()
			}
		}
	}
	// No fast-path reader can exist now, and none can appear while we hold the
	// write lock: rbias is only set again by a slow-path reader, which must
	// first acquire the embedded read lock.
	rw.fastPossible.Store(false)
	now := runtime_nanotime()
	rw.inhibitUntil.Store(now + (now-start)*bravoInhibitFactor)
}

// Lock locks rw for writing. If the lock is already locked for reading or
// writing, Lock blocks until the lock is available.
func (rw *BravoRWMutex) Lock() {
	rw.init()
	rw.underlying.Lock()
	if rw.rbias.Load() {
		rw.revokeBias()
	}
}

// TryLock tries to lock rw for writing and reports whether it succeeded.
//
// Note that while correct uses of TryLock do exist, they are rare, and use of
// TryLock is often a sign of a deeper problem in a particular use of mutexes.
func (rw *BravoRWMutex) TryLock() bool {
	rw.init()
	if !rw.underlying.TryLock() {
		return false
	}
	if rw.rbias.Load() {
		// Clear bias before inspecting the window, never after: a reader that
		// claims a slot after this store observes the cleared flag and backs
		// out, so an empty window here means no fast-path reader can be
		// admitted behind us.
		rw.rbias.Store(false)
		if !rw.windowEmpty() {
			// Readers are active; give up rather than wait.
			rw.rbias.Store(true)
			rw.underlying.Unlock()
			return false
		}
		rw.fastPossible.Store(false)
		rw.inhibitUntil.Store(runtime_nanotime())
	}
	return true
}

// Unlock unlocks rw for writing. It is a run-time error if rw is not locked
// for writing on entry to Unlock; this is enforced by the embedded
// [sync.RWMutex].
//
// As with [sync.RWMutex], a locked BravoRWMutex is not associated with a
// particular goroutine, so one goroutine may Lock it and arrange for another
// to Unlock it. That freedom applies to the write lock only; see RUnlock.
func (rw *BravoRWMutex) Unlock() {
	rw.underlying.Unlock()
}

// RLocker returns a [sync.Locker] interface that implements the Lock and
// Unlock methods by calling rw.RLock and rw.RUnlock.
func (rw *BravoRWMutex) RLocker() sync.Locker {
	return (*bravoRLocker)(rw)
}

type bravoRLocker BravoRWMutex

func (r *bravoRLocker) Lock()   { (*BravoRWMutex)(r).RLock() }
func (r *bravoRLocker) Unlock() { (*BravoRWMutex)(r).RUnlock() }
