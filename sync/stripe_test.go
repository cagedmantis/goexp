// Copyright 2025 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package sync

import (
	"testing"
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
