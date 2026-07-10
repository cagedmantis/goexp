// Copyright 2025 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package sync

import (
	"sync/atomic"
	"unsafe" // also needed for go:linkname
)

// Counter assumes that writes are frequent and reads are relatively
// infrequent. Writes are simple updates and remain fast even under
// many concurrent operations. Reads are slower and take time
// proportional to GOMAXPROCS.
//
// The zero value is not usable; construct a Counter with NewCounter.
type Counter[T float64 | int64] struct {
	cache *stripe
}

// NewCounter returns a new Counter.
func NewCounter[T float64 | int64]() *Counter[T] {
	return &Counter[T]{
		cache: newStripe(),
	}
}

// Add adds delta to the counter.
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
// It does not provide a snapshot consistent view:
// The value returned by Value should be considered approximate while there
// are concurrent writers. In more specific terms, it's not guaranteed to
// represent a consistent snapshot of the underlying state, unless the caller
// can guarantee that there are no concurrent writers to the counter.
func (c *Counter[T]) Value() T {
	var sum T
	stripe := c.cache
	stripeCap := int(stripe.stripeCap.Load())
	block := unsafe.Slice(stripe.block.Load(), stripeCap)

	// Iterate over all shards directly.
	for i := 0; i < stripeCap; i++ {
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
