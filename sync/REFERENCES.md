# References

Sources for the reader-writer lock implementations in this package. Each
implementation's type documentation cites the specific work it follows; this
file collects the full bibliography and records what was taken from where.

## Implementations in this package

| Type | Algorithm | Primary source |
|---|---|---|
| `RWMutex` | Per-P distributed reader count, writer preference | Hsieh & Weihl 1992 (per-thread locks); Linux `brlock` / `percpu_rw_semaphore` |
| `SNZIRWMutex` | Closable scalable nonzero indicator (C-SNZI) | Lev, Luchangco & Olszewski, SPAA 2009; Ellen, Lev, Luchangco & Moir, PODC 2007 |
| `BravoRWMutex` | Biased locking over `sync.RWMutex`, goroutine-keyed slots | Dice & Kogan, USENIX ATC 2019 |
| `CohortRWMutex` | C-RW-WP: per-group reader indicator + cohort writer lock | Calciu, Dice, Lev, Luchangco, Marathe & Shavit, PPoPP 2013; Dice, Marathe & Shavit, PPoPP 2012 |

All of these provide writer preference, tolerate goroutine migration between
`RLock` and `RUnlock`, and have a ready-to-use zero value. None detects an
unbalanced `RUnlock`, which would require exactly the centrally visible reader
accounting they exist to avoid.

`BravoRWMutex` has one further deviation, and it is load-bearing: **`RUnlock`
must be called from the goroutine that called `RLock`**, which
[sync.RWMutex] permits and this does not. The reason is inherent to the
algorithm rather than to the port; see the BRAVO entry below. Two tests in the
shared suite - `TestRWMutexRLocker` and `TestRWMutexRUnlockFromOtherGoroutine`,
both modelled on the standard library's - are skipped for it on that basis,
gated by `allowsCrossGoroutineRUnlock`.

## Bibliography

**Lev, Yossi; Luchangco, Victor; Olszewski, Marek.** "Scalable Reader-Writer
Locks." *Proceedings of the 21st Annual ACM Symposium on Parallelism in
Algorithms and Architectures (SPAA '09)*, pp. 101–110, 2009.
<https://dl.acm.org/doi/10.1145/1583991.1584020>

The source for `SNZIRWMutex`. Introduces C-SNZI, a *closable* scalable
nonzero indicator, and three reader-writer locks built on it: a general lock
combining a C-SNZI lockword with a mutex-protected queue for fairness policy,
a FIFO lock whose queue entries themselves contain C-SNZI roots (so a burst of
readers coalesces into the tail entry rather than each contending on the tail
pointer), and a hardening of the Solaris kernel reader-writer lock.

The paper's lasting contribution is the modular decomposition it established
— *a reader-writer lock is a writer mutex plus a pluggable read indicator* —
which the 2012/2013 cohort work and the 2019 BRAVO work both build on.

`SNZIRWMutex` implements the C-SNZI read indicator directly, in its two-level
form (one leaf per P, one root), paired with a plain `sync.Mutex` for writers
rather than the paper's priority-capable queue. The essential property taken
from the paper is that the indicator answers only "is the surplus nonzero?",
which is all a reader-writer lock needs, and which is what makes the writer's
query O(1) instead of O(shards).

A patent covering the same work discloses the algorithms in more detail than
the paper: US 2010/0241774 A1, "Scalable reader-writer lock."
<https://patents.google.com/patent/US20100241774>

**Ellen, Faith; Lev, Yossi; Luchangco, Victor; Moir, Mark.** "SNZI: Scalable
Nonzero Indicators." *PODC 2007*, pp. 13–22.

The non-closable predecessor. Defines the Arrive/Depart/Query interface and
the hierarchy in which only a node's 0 ↔ nonzero transition propagates to its
parent. The full SNZI node encodes a (count, version) pair updated by a
single CAS, with a distinguished transitional state, to make arrivals
linearizable at arbitrary tree depth. `SNZIRWMutex` uses a two-level tree, for
which the simpler leaf protocol in `leafArrive`/`tryLeafDepart` suffices; see
the comments there for the invariant it maintains.

One implementation note earned the hard way, since the papers state the
invariant but not this consequence. Because `sync.RWMutex` allows `RUnlock`
from a different goroutine than `RLock`, and because a goroutine may migrate
between Ps, a departure often cannot be applied to the leaf the arrival used
and must instead retire a unit from *any* leaf. **That search must not give
up.** A single scan can observe every leaf at zero while the caller still owes
a departure — a unit is briefly invisible after an arrival registers with the
root but before it claims its leaf, and two concurrent scans can race so the
loser passes indices the winner already emptied. Abandoning the departure
leaves the leaf total permanently one too high, the root surplus never reaches
zero, and the next writer spins in `closeIndicator` forever.

This was a real bug in this implementation, reproducing roughly once per two
thousand test iterations, and it is fixed by retrying in `depart`. The retry
terminates: the total across all leaves always equals the number of readers
that hold the lock and have not finished departing, and the caller is one of
them, so a unit necessarily exists.

**Dice, Dave; Kogan, Alex.** "BRAVO — Biased Locking for Reader-Writer
Locks." *USENIX ATC 2019*. <https://arxiv.org/pdf/1810.01553>

A reader-scalability layer over any existing reader-writer lock: readers in
biased mode claim a slot in a process-wide table instead of touching the
underlying lock, and a writer revokes bias, drains the table, and then inhibits
bias for a multiple of the measured revocation cost so that write-heavy phases
degrade to the underlying lock rather than paying a scan per acquisition. The
property that distinguishes it from every distributed-reader-count design is
O(1) memory *per lock*: one shared table serves every lock in the process.

**Implemented as `BravoRWMutex`, at the cost of one semantic deviation.**

BRAVO's read-unlock consumes a token that its read-lock returned, saying which
path the reader took. `RUnlock()` takes no arguments, so there is nowhere to
put one, and only two resolutions exist:

- *Infer the path* - release a table slot if one exists for this lock,
  otherwise the underlying lock. This is a guess between two disjoint reader
  populations. It is count-preserving in aggregate (a slow-path reader can take
  a fast-path reader's slot, and the displaced reader then releases the
  underlying lock), so it survives ordinary testing, but it is not exact per
  reader. An earlier prototype did this and deadlocked once under
  `BenchmarkRWMutexWrite100`. *The precise mechanism was never established*: a
  targeted stress test over 1,200 rounds at ten times the benchmark's intensity
  did not reproduce it. Recorded as observed-but-undiagnosed, not as a root
  cause. This approach was abandoned.
- *Key the slot on the goroutine* - exact, and what `BravoRWMutex` does. Each
  slot records `(lock, owner)`; a reader finds its own slot by token and can
  never retire anyone else's. The price is that `RUnlock` from a different
  goroutine cannot work, because there is no token to match.

Making releases interchangeable, so any goroutine can retire any reader's
registration, removes the need for a token altogether - and that is C-SNZI,
which this package provides as `SNZIRWMutex`. The three options are the whole
design space; there is no fourth.

Go supplies no stable, cheap goroutine identity: the runtime exposes no
linkname-reachable accessor (`runtime.Goid` exists only in `export_test.go`),
and reaching the id means reading a field of the `g` struct at an offset that
moves between releases. `goToken` instead reads the **`g` pointer** from the
`g` pseudo-register in two instructions of assembly, which needs no layout
knowledge and so survives Go upgrades. The pointer is recycled after a
goroutine exits, which is harmless - a dead goroutine cannot hold a read lock -
so the guarantee is the weaker but sufficient "distinct among goroutines alive
at the same time." On architectures with no assembly implementation the token
is 0 and the biased path is disabled entirely.

Two implementation notes worth recording:

- **Slots are keyed by hashed goroutine token, not by P.** Indexing by P was
  tried first and is worse in three ways: it caps concurrent fast-path readers
  at GOMAXPROCS (readers can block while holding a read lock, so more than that
  many can be live), it forces `RUnlock` to scan the window whenever a
  goroutine has migrated, and it makes the hit rate depend on scheduling. In a
  test holding 32 concurrent readers, P-indexing put 2 of them on the fast path;
  token-hashing puts 29. Token-hashing also makes `RUnlock` O(1) - it
  recomputes the slot address instead of searching for it - and immune to
  migration by construction. The paper hashes the thread for the same reasons.
- **What BRAVO buys is memory, not throughput.** Measured per-lock heap cost
  after forcing lazy initialization (`BenchmarkRWMutexMemory`, 4096 locks):
  `stdlib` 8 B, **`bravo` 48 B**, `sharded` 464 B, `snzi` 464 B, `cohort`
  816 B. The distributed designs pay O(GOMAXPROCS) per instance; BRAVO pays a
  fixed amount because every lock in the process shares one 64 KiB table. At
  10 cores that is roughly a 10x difference, and it grows with core count.

Java reached the same fork and resolved it the same way. `StampedLock` returns
a stamp from every acquire and requires it back on release, paying for that by
not implementing `ReadWriteLock` and not being reentrant. Rust never faces the
fork, because `RwLockReadGuard` is RAII and the guard carries the token
implicitly - which is a property of the lock API, not of the language runtime.

**Calciu, Irina; Dice, Dave; Lev, Yossi; Luchangco, Victor; Marathe,
Virendra J.; Shavit, Nir.** "NUMA-Aware Reader-Writer Locks." *PPoPP 2013*.

The source for `CohortRWMutex`, specifically the C-RW-WP variant (writer
preference; the paper also gives C-RW-NP, neutral, and C-RW-RP, reader
preference). Distributes the reader indicator per NUMA node and builds the
writer lock as a cohort lock.

**Dice, Dave; Marathe, Virendra J.; Shavit, Nir.** "Lock Cohorting: A General
Technique for Designing NUMA Locks." *PPoPP 2012*. Extended version in *ACM
TOPC*, 2015.

The cohort construction `CohortRWMutex`'s writer side follows: a global lock
plus per-node locks, where a releasing thread preferentially passes ownership
to a same-node successor, bounded to prevent starvation. The gain is not in
the lock word but in keeping the protected data's working set resident in one
node's cache across a batch of writers.

**Hsieh, Wilson C.; Weihl, William E.** "Scalable Reader-Writer Locks for
Parallel Systems." *Proceedings of the 6th International Parallel Processing
Symposium*, 1992.

The ancestor of `RWMutex`: read by acquiring only your own per-thread lock,
write by acquiring all of them. Linux's `brlock` (2.4), `lglock`, and
`percpu_rw_semaphore` are the same idea. McKenney's summary of the trade-off
(perfbook §7.2.2) applies verbatim to `RWMutex`: readers incur "only
atomic-instruction and memory-barrier overhead, with no cache misses," while
writers "incur cache misses as well as atomic-instruction and memory-barrier
overhead — multiplied by the number of threads."

**Kashyap, Sanidhya; Calciu, Irina; Cheng, Xiaohe; Min, Changwoo; Kumar,
Ashish.** "Scalable and Practical Locking with Shuffling." *SOSP 2019*.

Not implemented here. ShflLock reorders the MCS waiter queue in the
background so same-socket waiters become adjacent, obtaining cohort-like
locality at plain-MCS memory footprint. It is the modern descendant of the
FIFO C-SNZI lock in Lev et al. 2009, and the natural next implementation to
add to this package.

**McKenney, Paul E.** "Is Parallel Programming Hard, And, If So, What Can You
Do About It?" v2025.12.18a.
<https://mirrors.edge.kernel.org/pub/linux/kernel/people/paulmck/perfbook/>

Not an algorithm source — a discipline on when any of the above is the right
tool. Relevant sections:

- **§7.2.2 "Reader-Writer Locks"** presents the centralized implementation
  and the Hsieh-Weihl per-thread-lock alternative, and concludes that "the
  canonical use case for reader-writer locking involves very long read-side
  critical sections, preferably measured in hundreds of microseconds or even
  milliseconds."
- **§9.4 "Sequence Locks"** and **§9.5 "Read-Copy Update (RCU)"** are the
  alternatives to reader-writer locking for short critical sections. Neither
  fits the `sync.RWMutex` method set — a seqlock reader must be able to retry
  and cannot be given exclusion, and RCU readers see a consistent old-or-new
  version rather than being excluded from writers — which is why neither
  appears in this package. In Go, RCU's read side is `atomic.Pointer[T]` plus
  copy-on-write, with the garbage collector supplying the reclamation that
  makes RCU expensive to implement in C.
- **Figures 9.25–9.27** measure RCU against reader-writer locking on a
  448-CPU x86 system: rwlock is more than four orders of magnitude slower at
  192 CPUs with zero-length critical sections, and the gap narrows steadily as
  critical-section duration grows. These measure the *centralized* rwlock, so
  they are a statement about the baseline rather than about the algorithms
  implemented here — but Figure 9.27's methodology is the reason
  `BenchmarkRWMutexCritSection` in this package sweeps critical-section
  duration rather than fixing it.
- **Quick Quiz 5.65** is McKenney's one-line assessment of the SNZI approach:
  "give up some update-side performance… Any number of approaches that apply
  hierarchy… should work quite well."
- **Table 9.10** is the decision table for choosing among reference counting,
  hazard pointers, sequence locks, and RCU.

Notably absent from perfbook: BRAVO (no mention), lock cohorting
(bibliography only). It is the best available argument for why a scalable
reader-writer lock is usually the wrong answer, not a survey of scalable
reader-writer locks.

## Choosing among these

Ordered for a hot, read-mostly lock in Go, and subject to what the benchmarks
in this package actually report on your hardware:

1. `atomic.Pointer[T]` with copy-on-write, if readers can tolerate seeing a
   consistent old-or-new version. Not a lock; beats every entry below.
2. `SNZIRWMutex`, for a single hot lock whose read-side critical sections
   overlap.
3. `BravoRWMutex`, when the program holds many lock instances rather than one
   hot one - its per-lock memory is ~10x lower than the distributed designs and
   does not grow with GOMAXPROCS - and when every `RUnlock` can be issued from
   the goroutine that took the read lock.
4. `RWMutex` (per-P sharded), for one hot lock with short read critical
   sections, when writers are rare enough that an O(GOMAXPROCS) drain per
   `Lock` does not matter and O(GOMAXPROCS) memory per instance is affordable.
5. `CohortRWMutex`, on genuinely multi-socket hardware. On the single-socket
   machine this package has been measured on it has nothing to offer; see the
   sweep recorded on `cohortGroupSize`.
6. `sync.RWMutex`, when none of the above has been shown to help. It is
   smaller than all of them and its `Lock` is cheapest.
