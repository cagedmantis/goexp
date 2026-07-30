// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package sync_test

import (
	stdsync "sync"
	"testing"

	"argc.dev/goexp/sync"
)

// These benchmarks mirror the standard library's own sync.RWMutex
// benchmarks (see BenchmarkRWMutexUncontended and benchmarkRWMutex in
// sync/rwmutex_test.go), run once against stdlib's sync.RWMutex and once
// against this package's sharded RWMutex, so `go test -bench . -cpu
// 1,2,4,8,...` on a given machine directly compares the two designs as
// core count grows. The gap this package exists to close - contention on
// sync.RWMutex's single shared reader counter - only shows up under
// -cpu with enough parallelism and no other bottleneck, so
// BenchmarkRWMutexReadOnly is the most direct evidence: on a large
// multi-socket/NUMA machine, expect impl=stdlib to degrade as -cpu grows
// while impl=sharded stays roughly flat, right up until Lock's
// O(GOMAXPROCS) cost starts to dominate in the write-heavy benchmarks
// below.

// BenchmarkRWMutexUncontended matches the standard library's
// BenchmarkRWMutexUncontended: every goroutine gets its own, padded
// RWMutex, so there is no real contention. It mainly measures the fixed
// per-call overhead of each implementation.
func BenchmarkRWMutexUncontended(b *testing.B) {
	b.Run("impl=stdlib/op=rlock+lock/par=multi", func(b *testing.B) {
		type paddedRWMutex struct {
			stdsync.RWMutex
			pad [32]uint32
		}
		b.RunParallel(func(pb *testing.PB) {
			var rwm paddedRWMutex
			for pb.Next() {
				rwm.RLock()
				rwm.RLock()
				rwm.RUnlock()
				rwm.RUnlock()
				rwm.Lock()
				rwm.Unlock()
			}
		})
	})

	b.Run("impl=sharded/op=rlock+lock/par=multi", func(b *testing.B) {
		type paddedRWMutex struct {
			sync.RWMutex
			pad [32]uint32
		}
		b.RunParallel(func(pb *testing.PB) {
			var rwm paddedRWMutex
			for pb.Next() {
				rwm.RLock()
				rwm.RLock()
				rwm.RUnlock()
				rwm.RUnlock()
				rwm.Lock()
				rwm.Unlock()
			}
		})
	})
}

// BenchmarkRWMutexReadOnly hammers a single, shared RWMutex with nothing
// but concurrent readers - the scenario the sharded design targets. Under
// -cpu with many values, impl=stdlib should show ns/op growing with core
// (and, on a NUMA machine, node) count as goroutines contend on the
// single shared readerCount cache line, while impl=sharded should stay
// close to flat, since each P only ever touches its own shard.
func BenchmarkRWMutexReadOnly(b *testing.B) {
	b.Run("impl=stdlib/op=rlock/par=multi", func(b *testing.B) {
		var rwm stdsync.RWMutex
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				rwm.RLock()
				rwm.RUnlock()
			}
		})
	})

	b.Run("impl=sharded/op=rlock/par=multi", func(b *testing.B) {
		var rwm sync.RWMutex
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				rwm.RLock()
				rwm.RUnlock()
			}
		})
	})
}

// benchmarkStdRWMutex and benchmarkShardedRWMutex mirror the standard
// library's unexported benchmarkRWMutex: writeRatio controls how often a
// goroutine writes instead of reads (1 in writeRatio), and localWork
// simulates work done while a read lock is held.
func benchmarkStdRWMutex(b *testing.B, localWork, writeRatio int) {
	var rwm stdsync.RWMutex
	b.RunParallel(func(pb *testing.PB) {
		foo := 0
		for pb.Next() {
			foo++
			if foo%writeRatio == 0 {
				rwm.Lock()
				rwm.Unlock()
			} else {
				rwm.RLock()
				for i := 0; i != localWork; i++ {
					foo *= 2
					foo /= 2
				}
				rwm.RUnlock()
			}
		}
		_ = foo
	})
}

func benchmarkShardedRWMutex(b *testing.B, localWork, writeRatio int) {
	var rwm sync.RWMutex
	b.RunParallel(func(pb *testing.PB) {
		foo := 0
		for pb.Next() {
			foo++
			if foo%writeRatio == 0 {
				rwm.Lock()
				rwm.Unlock()
			} else {
				rwm.RLock()
				for i := 0; i != localWork; i++ {
					foo *= 2
					foo /= 2
				}
				rwm.RUnlock()
			}
		}
		_ = foo
	})
}

// BenchmarkRWMutexWrite100 and BenchmarkRWMutexWrite10 are 1%- and
// 10%-write mixes with no simulated read-side work, isolating pure
// lock/unlock overhead. Write10 is where impl=sharded's O(GOMAXPROCS)
// Lock cost is most likely to make it lose to impl=stdlib.
func BenchmarkRWMutexWrite100(b *testing.B) {
	b.Run("impl=stdlib/op=rw:write1in100/par=multi", func(b *testing.B) {
		benchmarkStdRWMutex(b, 0, 100)
	})
	b.Run("impl=sharded/op=rw:write1in100/par=multi", func(b *testing.B) {
		benchmarkShardedRWMutex(b, 0, 100)
	})
}

func BenchmarkRWMutexWrite10(b *testing.B) {
	b.Run("impl=stdlib/op=rw:write1in10/par=multi", func(b *testing.B) {
		benchmarkStdRWMutex(b, 0, 10)
	})
	b.Run("impl=sharded/op=rw:write1in10/par=multi", func(b *testing.B) {
		benchmarkShardedRWMutex(b, 0, 10)
	})
}

// BenchmarkRWMutexWorkWrite100 and BenchmarkRWMutexWorkWrite10 add a
// small amount of simulated work inside the read critical section, which
// is closer to a realistic read-mostly cache/config workload than the
// bare Write100/Write10 benchmarks above.
func BenchmarkRWMutexWorkWrite100(b *testing.B) {
	b.Run("impl=stdlib/op=rw:write1in100/work=100/par=multi", func(b *testing.B) {
		benchmarkStdRWMutex(b, 100, 100)
	})
	b.Run("impl=sharded/op=rw:write1in100/work=100/par=multi", func(b *testing.B) {
		benchmarkShardedRWMutex(b, 100, 100)
	})
}

func BenchmarkRWMutexWorkWrite10(b *testing.B) {
	b.Run("impl=stdlib/op=rw:write1in10/work=100/par=multi", func(b *testing.B) {
		benchmarkStdRWMutex(b, 100, 10)
	})
	b.Run("impl=sharded/op=rw:write1in10/work=100/par=multi", func(b *testing.B) {
		benchmarkShardedRWMutex(b, 100, 10)
	})
}
