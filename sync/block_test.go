// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package sync

import (
	"runtime"
	"sync"
	"testing"
)

func TestAllocCounters(t *testing.T) {
	t.Run("single request", func(t *testing.T) {
		ps := runtime.GOMAXPROCS(0)

		// check for pointer uniqueness
		m := make(map[*uint64]bool)
		for ptr := range allocCounters(ps) {
			if _, ok := m[ptr]; ok {
				t.Errorf("duplicate ptrs detected %+v", ptr)
				continue
			}
			m[ptr] = true
		}
		if len(m) != ps {
			t.Errorf("want %d got %d", ps, len(m))
		}
	})

	t.Run("multiple request", func(t *testing.T) {
		ps := runtime.GOMAXPROCS(0)
		var m sync.Map
		var wg sync.WaitGroup

		singleMemRequest := func() {
			defer wg.Done()

			var ptrs []*uint64
			for ptr := range allocCounters(ps) {
				ptrs = append(ptrs, ptr)
			}
			if len(ptrs) != ps {
				t.Errorf("want %d got %d", ps, len(ptrs))
			}

			// check for pointer uniqueness
			for _, ptr := range ptrs {
				if _, ok := m.Load(ptr); ok {
					t.Errorf("duplicate ptrs detected %+v", ptr)
					continue
				}
				m.Store(ptr, true)
			}
		}

		for range 1000 {
			wg.Add(1)
			go singleMemRequest()
		}
		wg.Wait()
	})
}

func TestAllocCountersGrow(t *testing.T) {
	ps := runtime.GOMAXPROCS(0)
	var startSlice, endSlice []*uint64
	for ptr := range allocCounters(ps) {
		startSlice = append(startSlice, ptr)
	}
	if len(startSlice) != ps {
		t.Errorf("want %d got %d", ps, len(startSlice))
	}
	ps *= 2
	for ptr := range allocCounters(ps) {
		endSlice = append(endSlice, ptr)
	}
	if len(endSlice) != ps {
		t.Errorf("want %d got %d", ps, len(endSlice))
	}
}
