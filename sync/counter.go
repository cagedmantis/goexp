// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package sync

import (
	"sync/atomic"
	"unsafe" // also required for go:linkname below
)

// Counter is an int64, uint64, or float64 counter that is optimized for
// concurrent use. It is optimized for frequent writes and relatively
// infrequent reads. Writes are simple updates and remain fast even under
// many concurrent operations. Reads are slower and take time
// proportional to GOMAXPROCS.
//
// The zero value is a valid, ready-to-use Counter. A Counter must not be
// copied after first use.
type Counter[T float64 | int64 | uint64] struct {
	cache stripe
}

// Add adds delta to the counter.
//
// Add does NOT establish a happens-before relationship
// between the calling goroutine and other goroutines executing Add or Value.
// Callers must not rely on Add as a memory barrier or synchronization primitive
// to publish or synchronize access to other non-counter memory mutations.
// Overflow wraps around.
//
//go:norace
func (c *Counter[T]) Add(delta T) {
	// This pins the goroutine to the P. No other goroutine
	// can access this cache entry until the goroutine is unpinned
	// from the P. This is not a data race.
	pID := runtime_procPin()
	n := c.cache.get(pID)
	newVal := *(*T)(unsafe.Pointer(n)) + delta
	atomic.StoreUint64(n, *(*uint64)(unsafe.Pointer(&newVal)))
	runtime_procUnpin()
}

// Value returns the current total value of the counter.
// Value takes time proportional to GOMAXPROCS.
//
// The value returned by Value should be considered approximate while there
// are concurrent writers: it sums the per-P shards one at a time without
// pausing writers, so the total need not equal the counter's value at any
// single instant. It is exact only if the caller can guarantee there are no
// concurrent writers to the counter.
func (c *Counter[T]) Value() T {
	var sum T
	stripe := &c.cache
	stripeCap := int(stripe.stripeCap.Load())
	block := unsafe.Slice(stripe.block.Load(), stripeCap)

	// Iterate over all shards directly.
	for i := range stripeCap {
		n := block[i]
		// Use atomic load to ensure we read a consistent snapshot of the shard.
		v := atomic.LoadUint64((*uint64)(unsafe.Pointer(n)))
		sum += *(*T)(unsafe.Pointer(&v))
	}
	return sum
}

// runtime_procPin disables preemption and returns the current processor ID (P-ID).
// It ensures the goroutine stays on the current P until runtime_procUnpin is called.
//
//go:linkname runtime_procPin runtime.procPin
func runtime_procPin() int

// Implemented in runtime.
//
//go:linkname runtime_procUnpin runtime.procUnpin
func runtime_procUnpin()
