// Copyright 2025 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package sharded

import (
	"math/bits"
	"runtime"
	"sync"
	"sync/atomic"
)

// counterAccum is the Merger[T] implementation Counter shards across
// Sharded's per-P slots.
type counterAccum int64

func (a counterAccum) Merge(b counterAccum) counterAccum {
	return a + b
}

type Counter struct {
	noCopy

	s *Sharded[counterAccum]
}

func NewCounter() *Counter {
	return &Counter{
		s: NewSharded(func() counterAccum { return 0 }),
	}
}

// Add adds delta to the counter's current-P shard.
func (c *Counter) Add(delta int64) {
	c.s.Update(func(v counterAccum) counterAccum {
		return v + counterAccum(delta)
	})
}

// Get returns the value of the current-P shard only, without merging
// contributions from other shards.
func (c *Counter) Get() int64 {
	var v counterAccum
	c.s.Get(func(cv counterAccum) { v = cv })
	return int64(v)
}

// Total returns the sum across all shards.
func (c *Counter) Total() int64 {
	var sum counterAccum
	c.s.GetEach(func(cv counterAccum) { sum += cv })
	return int64(sum)
}

const (
	spineInitSpineCap = 1
	spineBackSize     = 8
)

type SpineArr []atomic.Pointer[[spineBackSize]counterShard]

type Spine struct {
	noCopy

	mu sync.Mutex // Lock held to grow the spine

	spineCap atomic.Uint32
	spinePtr atomic.Pointer[SpineArr]
}

func NewSpine() *Spine {
	shardCount := max(8, runtime.GOMAXPROCS(0))
	// spine size must be a power of two.
	spineSize := LowestMultipleOfTwo(spineBackSize, shardCount)
	spine := make(SpineArr, spineSize)
	for idx := range spine {
		spine[idx].Store(new([spineBackSize]counterShard))
	}

	s := new(Spine)
	s.spinePtr.Store(&spine)
	s.spineCap.Store(spineBackSize * uint32(len(spine)))
	return s
}

func (s *Spine) Get(id int) *int64 {
	spineCap := int(s.spineCap.Load())
	var spine SpineArr

	for {
		if id < spineCap {
			// Fast path: lock-free read
			spine = *s.spinePtr.Load()
			spineID, backID := id/spineBackSize, id%spineBackSize
			return &(*spine[spineID].Load())[backID].counter
		}
		// Slow path: grow
		// Unpin from the p to grab the lock.
		runtime_procUnpin()
		s.mu.Lock()

		// Check again under lock
		spineCap = int(s.spineCap.Load())
		if id < spineCap {
			// Another goroutine must have grown the spine before
			// this goroutine obtained the lock. Release the lock
			// and attempt to return the counter.
			s.mu.Unlock()
			// Pin to a p again and update pid id before retrying
			// the counter retrieval.
			id = runtime_procPin()
			// Retry the counter retrieval.
			continue
		}
		// Grow the spine.
		s.Grow(id, &spine)
		s.mu.Unlock()

		// pin to a p again and update pid id before retrying
		// the counter retrieval.
		id = runtime_procPin()
	}
}

func (s *Spine) Grow(id int, spine *SpineArr) {
	spine = s.spinePtr.Load()

	targetSpineLen := LowestMultipleOfTwo(spineBackSize, id)
	if targetSpineLen <= len(*spine) {
		// Should never happen.
		return
	}
	newSpine := make(SpineArr, targetSpineLen)

	// Copy existing shards over.
	for idx := range len(*spine) {
		newSpine[idx].Store((*spine)[idx].Load())
	}
	// Initialize new slots
	for idx := len(*spine); idx < targetSpineLen; idx++ {
		newSpine[idx].Store(new([spineBackSize]counterShard))
	}
	s.spinePtr.Store(&newSpine)
	s.spineCap.Store(uint32(len(newSpine) * spineBackSize))
}

func (s *Spine) Cap() int {
	return int(s.spineCap.Load())
}

// return the lowest multiple of backSize as a multiple of two which would be equal or greater
// than n.
func LowestMultipleOfTwo(backSize, n int) int {
	if n <= backSize {
		return 1
	}
	// We want the smallest power of 2 that is >= ceil(n / backSize).
	// ceil(n / backSize) = (n + backSize - 1) / backSize.
	shardsNeeded := (n + backSize - 1) / backSize
	return 1 << bits.Len(uint(shardsNeeded-1))
}

type counterShard struct {
	counter int64
	_       [120]byte
}
