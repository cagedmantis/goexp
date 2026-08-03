// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package sync

import (
	"runtime"
	"testing"
	"unsafe"
)

func TestStripeGet(t *testing.T) {
	s := newStripe()

	for idx := range s.cap() {
		runtime_procPin()
		n := s.get(idx)
		(*n) += 1
		(*n) += 1
		runtime_procUnpin()
	}
	for idx := range s.cap() {
		runtime_procPin()
		n := s.get(idx)
		if *n != 2 {
			t.Errorf("Get(%d) want 2, got %d", idx, *n)
		}
		runtime_procUnpin()
	}
}

func TestStripeGrow(t *testing.T) {
	s := newStripe()
	initCap := s.cap()

	for idx := range s.cap() {
		runtime_procPin()
		n := s.get(idx)
		(*n) += 1
		(*n) += 1
		runtime_procUnpin()
	}

	updCap := s.cap() * 2
	for idx := range updCap {
		runtime_procPin()
		n := s.get(idx)
		(*n) += 1
		(*n) += 1
		runtime_procUnpin()
	}

	var got uint64
	for idx := range s.cap() {
		runtime_procPin()
		got += *(s.get(idx))
		runtime_procUnpin()
	}
	want := uint64(initCap*2 + updCap*2)
	if want != got {
		t.Errorf("Total sum of values want %d, got %d", want, got)
	}
}

// TestStripeGrow_PIDEqualsGOMAXPROCS demonstrates the bug that would occur if
// stripe.grow used max(runtime.GOMAXPROCS(0), pID) instead of pID+1.
// When a goroutine is pinned to a P whose ID is >= GOMAXPROCS (for example,
// after GOMAXPROCS was dynamically reduced), targetStripeLen must be at least
// pID+1 so that index pID is in bounds.
func TestStripeGrow_PIDEqualsGOMAXPROCS(t *testing.T) {
	oldProcs := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(oldProcs)

	s := new(stripe)
	pID := runtime.GOMAXPROCS(0) // pID == 1, equal to current GOMAXPROCS

	// Calling grow(pID) must grow the stripe capacity to at least pID+1
	// so that index pID is in bounds.
	// Without pID+1 in max(runtime.GOMAXPROCS(0), pID+1), targetStripeLen
	// would evaluate to max(1, 1) = 1, leaving index 1 out of bounds.
	s.grow(pID)

	if cap := s.cap(); cap <= pID {
		t.Fatalf("after grow(%d), cap = %d, want > %d", pID, cap, pID)
	}

	// Verify that the shard at index pID is allocated and accessible without panic.
	block := unsafe.Slice(s.block.Load(), s.cap())
	if block[pID] == nil {
		t.Errorf("block[%d] is nil after grow", pID)
	}
}
