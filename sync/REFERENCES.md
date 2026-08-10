# References

Sources for the reader-writer lock implementations in this package. Each
implementation's type documentation cites the specific work it follows; this
file collects the full bibliography and records what was taken from where.

## Implementations in this package

| Type | Algorithm | Primary source |
|---|---|---|
| `RWMutex` | Per-P distributed reader count, writer preference | Hsieh & Weihl 1992 (per-thread locks); Linux `brlock` / `percpu_rw_semaphore` |
| `SNZIRWMutex` | Closable scalable nonzero indicator (C-SNZI) | Lev, Luchangco & Olszewski, SPAA 2009; Ellen, Lev, Luchangco & Moir, PODC 2007 |
| `CohortRWMutex` | C-RW-WP: per-group reader indicator + cohort writer lock | Calciu, Dice, Lev, Luchangco, Marathe & Shavit, PPoPP 2013; Dice, Marathe & Shavit, PPoPP 2012 |

Every implementation here matches [sync.RWMutex]'s semantics, which is the
admission criterion for this package: writer preference, cross-goroutine
`RUnlock`, goroutine migration between `RLock` and `RUnlock`, and a
ready-to-use zero value. The single shared deviation is that none of them
detects an unbalanced `RUnlock`, which would require exactly the centrally
visible reader accounting they exist to avoid.

BRAVO (Dice & Kogan, ATC 2019) was implemented and then removed for failing
that criterion; see the entry below, which is kept because the reason is a
useful result about porting it to Go.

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

**Implemented, then removed. It cannot be ported to `sync.RWMutex`'s method
set.**

BRAVO's read-unlock consumes a token that its read-lock returned, saying which
path the reader took. `RUnlock()` takes no arguments, so there is nowhere to
put one. Every way of recovering it fails:

- *Infer it.* The prototype here had `RUnlock` release a table slot if one
  existed for the lock and fall through to the underlying lock otherwise. That
  is a guess between two disjoint reader populations. It is count-preserving in
  aggregate — a slow-path reader can take a fast-path reader's slot, and the
  displaced reader then releases the underlying lock instead — so it survives
  ordinary testing, and this one did. But it is not exact per reader, and a
  deadlock was observed once under `BenchmarkRWMutexWrite100`. *The precise
  mechanism was never established*: a targeted stress test over 1,200 rounds at
  ten times the benchmark's intensity did not reproduce it. Recorded here as
  observed-but-undiagnosed, not as a root cause.
- *Key it on the goroutine.* Exact, and preserves the O(1) memory. But
  `sync.RWMutex` permits `RUnlock` from a goroutine other than the one that
  called `RLock`, and goroutine-keyed slots forbid precisely that. It trades
  the defect for a semantic deviation.
- *Make releases interchangeable*, so any goroutine can retire any reader's
  registration. That removes the need for a token — and it is C-SNZI, which
  this package implements as `SNZIRWMutex`.

The removal rests on the semantic argument, which stands independently of the
undiagnosed deadlock. Go's lack of a stable, cheap goroutine identity is the
root obstacle: the runtime exposes no linkname-reachable accessor (`runtime.Goid`
exists only in `export_test.go`), so even the goroutine-keyed variant would
need either the `g` pseudo-register from assembly or a version-dependent struct
offset.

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
3. `RWMutex` (per-P sharded), when writers are rare enough that an
   O(GOMAXPROCS) drain per `Lock` does not matter.
4. `CohortRWMutex`, on genuinely multi-socket hardware. On the single-socket
   machine this package has been measured on it has nothing to offer; see the
   sweep recorded on `cohortGroupSize`.
5. `sync.RWMutex`, when none of the above has been shown to help. It is
   smaller than all of them and its `Lock` is cheapest.
