// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package sync

import (
	"iter"
	"sync"
	"unsafe"

	"golang.org/x/sys/cpu"
)

// counterBlockLen is the number of int64 a block contains.
const counterBlockLen = int(unsafe.Sizeof(cpu.CacheLinePad{}) / unsafe.Sizeof(uint64(0)))

// counterBlock contains a collection of int64 which fit into a cache line.
// It is intended to be accessed by a single P.
type counterBlock struct {
	line [counterBlockLen]uint64
}

type counterBlocks []counterBlock // one block per P -  memBlocks.blocks[pID].line[memBlocksIndex]

var (
	countBlockMu      sync.Mutex
	countBlocksActive counterBlocks
	countBlocksIndex  int
)

// allocCounters returns an iterator of pointers to uint64 values of the provided length. Each uint64
// is guaranteed to be located in a P-local cache line to minimize false sharing.
func allocCounters(size int) iter.Seq[*uint64] {
	countBlockMu.Lock()
	defer countBlockMu.Unlock()

	// When countBlocksActive == nil, the counter block has not been allocated yet.
	// When size > len(countBlocksActive), the requested number of P's has changed and a new allocCounters
	// should be allocated to accommodate the new P count.
	// When countBlocksIndex == counterBlockLen all of the counterBlocks have been utilized and a new
	// allocation needs to be made for the request.
	if countBlocksActive == nil || size > len(countBlocksActive) || countBlocksIndex == counterBlockLen {
		countBlocksActive = make(counterBlocks, size)
		countBlocksIndex = 0
	}
	iterCb := countBlocksActive
	iterCbIndex := countBlocksIndex
	countBlocksIndex++

	return func(yield func(*uint64) bool) {
		for pID := range size {
			c := &iterCb[pID].line[iterCbIndex]
			if !yield(c) {
				return
			}
		}
	}
}
