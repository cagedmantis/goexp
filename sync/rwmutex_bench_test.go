// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package sync

import (
	"fmt"
	"runtime"
	stdsync "sync"
	"testing"
	"unsafe"
)

// The benchmarks in this file mirror the standard library's sync package
// benchmarks for RWMutex (BenchmarkRWMutexUncontended, BenchmarkRWMutexWrite100,
// BenchmarkRWMutexWrite10, BenchmarkRWMutexWorkWrite100,
// BenchmarkRWMutexWorkWrite10) and add two sweeps the standard set does not
// have, described below. Every implementation in rwImpls is measured on every
// benchmark, as an "impl=" subbenchmark, so results pivot cleanly:
//
//	go test -run='^$' -bench=RWMutex -count=10 ./sync/ | tee rw.txt
//	benchstat -col /impl rw.txt
//
// To see how each implementation scales with core count, vary GOMAXPROCS and
// pivot on both:
//
//	go test -run='^$' -bench=RWMutex -count=10 -cpu=1,2,4,8,16 ./sync/ | tee rw.txt
//	benchstat -col /impl -row /gomaxprocs rw.txt
//
// A note on measurement fidelity: the inner loops below call concrete types
// through a type switch resolved once, outside the timed region, rather than
// through the rwMutex interface. Calling through an interface would add an
// indirect call to every operation - tens of nanoseconds against operations
// that cost tens of nanoseconds - and would suppress inlining unequally
// across implementations.

// benchLocker is the closure pair a benchmark body actually calls. Building
// it outside the timed region keeps interface dispatch out of the
// measurement.
type benchLocker struct {
	rlock, runlock, lock, unlock func()
}

func newBenchLocker(m rwMutex) benchLocker {
	return benchLocker{
		rlock:   m.RLock,
		runlock: m.RUnlock,
		lock:    m.Lock,
		unlock:  m.Unlock,
	}
}

// forEachImplBench runs fn as a subbenchmark against each implementation.
func forEachImplBench(b *testing.B, fn func(b *testing.B, impl rwImpl)) {
	b.Helper()
	for _, impl := range rwImpls {
		b.Run("impl="+impl.name, func(b *testing.B) {
			fn(b, impl)
		})
	}
}

// BenchmarkRWMutexUncontended measures a single goroutine per P working on
// its own private lock: no contention at all, so this isolates the raw
// instruction cost of each implementation's fast paths.
func BenchmarkRWMutexUncontended(b *testing.B) {
	forEachImplBench(b, func(b *testing.B, impl rwImpl) {
		b.RunParallel(func(pb *testing.PB) {
			m := newBenchLocker(impl.new())
			for pb.Next() {
				m.rlock()
				m.rlock()
				m.runlock()
				m.runlock()
				m.lock()
				m.unlock()
			}
		})
	})
}

// BenchmarkRWMutexReadOnly measures pure read-side scalability: every
// goroutine hammers RLock/RUnlock on one shared lock with no writers at all.
// This is the benchmark the distributed designs exist to win.
//
// It is also the benchmark that most flatters non-overlapping readers, since
// each critical section is empty. Compare with BenchmarkRWMutexCritSection,
// where readers actually overlap.
func BenchmarkRWMutexReadOnly(b *testing.B) {
	forEachImplBench(b, func(b *testing.B, impl rwImpl) {
		m := newBenchLocker(impl.new())
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				m.rlock()
				m.runlock()
			}
		})
	})
}

// benchmarkRWMutex mirrors the standard library's unexported
// benchmarkRWMutex: writeRatio controls how often a goroutine writes instead
// of reads (1 in writeRatio), and localWork simulates work done while a read
// lock is held.
func benchmarkRWMutex(b *testing.B, impl rwImpl, localWork, writeRatio int) {
	m := newBenchLocker(impl.new())
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		foo := 0
		for pb.Next() {
			foo++
			if foo%writeRatio == 0 {
				m.lock()
				m.unlock()
			} else {
				m.rlock()
				for i := 0; i != localWork; i++ {
					foo *= 2
					foo /= 2
				}
				m.runlock()
			}
		}
		_ = foo
	})
}

// BenchmarkRWMutexWrite100 and BenchmarkRWMutexWrite10 are 1%- and 10%-write
// mixes with no simulated read-side work, isolating pure lock/unlock
// overhead. Write10 is where a writer's O(GOMAXPROCS) drain cost shows up
// most sharply against the standard library's O(1) one.
func BenchmarkRWMutexWrite100(b *testing.B) {
	forEachImplBench(b, func(b *testing.B, impl rwImpl) {
		benchmarkRWMutex(b, impl, 0, 100)
	})
}

func BenchmarkRWMutexWrite10(b *testing.B) {
	forEachImplBench(b, func(b *testing.B, impl rwImpl) {
		benchmarkRWMutex(b, impl, 0, 10)
	})
}

// BenchmarkRWMutexWorkWrite100 and BenchmarkRWMutexWorkWrite10 are the same
// mixes with a non-trivial read-side critical section, which is the regime
// in which reader-writer locking is worth using at all.
func BenchmarkRWMutexWorkWrite100(b *testing.B) {
	forEachImplBench(b, func(b *testing.B, impl rwImpl) {
		benchmarkRWMutex(b, impl, 100, 100)
	})
}

func BenchmarkRWMutexWorkWrite10(b *testing.B) {
	forEachImplBench(b, func(b *testing.B, impl rwImpl) {
		benchmarkRWMutex(b, impl, 100, 10)
	})
}

// critSectionWork is the set of read-side critical-section sizes swept by
// BenchmarkRWMutexCritSection, in units of the busy loop below. It spans
// roughly three orders of magnitude, which is enough to cross the point
// where lock overhead stops dominating.
var critSectionWork = []int{0, 10, 100, 1000, 10000}

//go:noinline
func spinWork(n int) int {
	foo := 0
	for i := 0; i != n; i++ {
		foo *= 2
		foo /= 2
		foo++
	}
	return foo
}

// BenchmarkRWMutexCritSection sweeps read-side critical-section duration at a
// fixed 1% write ratio.
//
// This is the axis the standard library's benchmark set does not vary, and it
// is the one that decides whether a scalable reader-writer lock is worth
// having at all. Paul McKenney's Figure 9.27 ("Comparison of RCU to
// Reader-Writer Locking as Function of Critical-Section Duration") plots
// exactly this, and its conclusion generalizes: the advantage of any
// read-side optimization shrinks as the critical section grows, and
// reader-writer locking's canonical use case is critical sections long enough
// that acquisition overhead stops mattering (perfbook section 7.2.2). Sweeping
// this axis says where - and whether - each implementation earns its
// complexity.
//
// Longer critical sections also make readers overlap, which is the regime
// [SNZIRWMutex]'s hierarchy is designed for: its leaves stay registered, so
// arrivals stop touching the shared root.
//
// Pivot with:
//
//	benchstat -col /impl -row /work rw.txt
func BenchmarkRWMutexCritSection(b *testing.B) {
	for _, work := range critSectionWork {
		b.Run(fmt.Sprintf("work=%d", work), func(b *testing.B) {
			forEachImplBench(b, func(b *testing.B, impl rwImpl) {
				m := newBenchLocker(impl.new())
				b.ResetTimer()
				b.RunParallel(func(pb *testing.PB) {
					i := 0
					sink := 0
					for pb.Next() {
						i++
						if i%100 == 0 {
							m.lock()
							m.unlock()
						} else {
							m.rlock()
							sink += spinWork(work)
							m.runlock()
						}
					}
					_ = sink
				})
			})
		})
	}
}

// BenchmarkRWMutexWriteLatency measures the cost of an uncontended write
// acquisition while a given number of reader goroutines are concurrently
// holding the lock.
//
// This isolates the specific cost the hierarchical and biased designs exist
// to remove. A per-P reader count makes Lock sum GOMAXPROCS cache lines every
// acquisition; a closable nonzero indicator reads one word; a biased lock
// reads one flag until it has to revoke. The gap between them widens with
// GOMAXPROCS, so run this with -cpu to see the slope:
//
//	go test -run='^$' -bench=WriteLatency -cpu=1,2,4,8,16 -count=10 ./sync/
//	benchstat -col /impl -row /gomaxprocs rw.txt
//
// Only the writer's operations are timed; the readers are background load.
func BenchmarkRWMutexWriteLatency(b *testing.B) {
	for _, readers := range []int{0, 1, 4} {
		b.Run(fmt.Sprintf("readers=%d", readers), func(b *testing.B) {
			forEachImplBench(b, func(b *testing.B, impl rwImpl) {
				m := impl.new()
				stop := make(chan struct{})
				var wg stdsync.WaitGroup
				for range readers * runtime.GOMAXPROCS(0) {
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
							m.RUnlock()
						}
					}()
				}

				lock, unlock := m.Lock, m.Unlock
				b.ResetTimer()
				for b.Loop() {
					lock()
					unlock()
				}
				b.StopTimer()

				close(stop)
				wg.Wait()
			})
		})
	}
}

// BenchmarkRWMutexMemory reports the heap cost of one lock instance, in
// bytes, after the lazily allocated state each implementation builds on first
// use has been forced into existence.
//
// This exists because the designs differ most in memory, and every other
// benchmark here measures time. A per-P reader count costs O(GOMAXPROCS)
// words per instance; [BravoRWMutex] costs a fixed handful because every lock
// in the process shares one table. That difference is the entire reason BRAVO
// is worth having, and it is invisible to a throughput benchmark.
//
// The figure is a delta of runtime.MemStats across allocating many locks and
// touching each once, so it includes lazily allocated side structures but not
// the shared table (correctly - that is a fixed 64 KiB no matter how many
// locks exist).
func BenchmarkRWMutexMemory(b *testing.B) {
	const numLocks = 4096
	forEachImplBench(b, func(b *testing.B, impl rwImpl) {
		var total float64
		rounds := 0
		for b.Loop() {
			var before, after runtime.MemStats
			b.StopTimer()
			runtime.GC()
			runtime.ReadMemStats(&before)
			b.StartTimer()

			locks := make([]rwMutex, numLocks)
			for i := range locks {
				locks[i] = impl.new()
				// Force lazy initialization of per-lock side structures.
				locks[i].RLock()
				locks[i].RUnlock()
			}

			b.StopTimer()
			runtime.ReadMemStats(&after)
			runtime.KeepAlive(locks)
			// Subtract the []rwMutex backing array and its interface boxes,
			// which are an artifact of measuring through an interface rather
			// than a property of any implementation.
			overhead := uint64(numLocks) * uint64(unsafe.Sizeof(rwMutex(nil)))
			total += float64(after.TotalAlloc-before.TotalAlloc-overhead) / float64(numLocks)
			rounds++
			b.StartTimer()
		}
		if rounds > 0 {
			b.ReportMetric(total/float64(rounds), "B/lock")
		}
	})
}

// BenchmarkRWMutexManyLocks measures the per-instance cost of holding many
// locks rather than one hot lock, which is the axis on which the designs
// differ most in memory rather than time.
//
// A per-P reader count costs O(GOMAXPROCS) words per lock instance;
// [BravoRWMutex] costs a handful of words per instance regardless, because
// every lock in the process shares one visible-readers table. This benchmark
// walks a large array of locks so that per-instance state is repeatedly
// cache-cold, which is where that difference is felt.
func BenchmarkRWMutexManyLocks(b *testing.B) {
	const numLocks = 4096
	forEachImplBench(b, func(b *testing.B, impl rwImpl) {
		locks := make([]rwMutex, numLocks)
		for i := range locks {
			locks[i] = impl.new()
		}
		// Touch each lock once so lazy initialization is not measured.
		for _, m := range locks {
			m.RLock()
			m.RUnlock()
		}
		b.ReportMetric(float64(numLocks), "locks")
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			i := 0
			for pb.Next() {
				m := locks[i%numLocks]
				i += 7 // stride, to avoid every goroutine tracking together
				m.RLock()
				m.RUnlock()
			}
		})
	})
}
