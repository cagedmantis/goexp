// Copyright 2025 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package sharded_test

import (
	"runtime"
	"sync"
	"testing"

	"argc.dev/goexp/sharded"
)

func TestCounterAdd(t *testing.T) {
	t.Run("single goroutine add", func(t *testing.T) {
		c := sharded.NewCounter()
		var want int64 = 100000
		for range want {
			c.Add(1)
		}
		if got := c.Total(); got != want {
			t.Errorf("Add want %d, got %d", want, got)
		}
	})

	t.Run("GOMAXPROCS goroutines adding", func(t *testing.T) {
		c := sharded.NewCounter()
		var want int64 = 100000
		cpus := int64(runtime.GOMAXPROCS(0))
		var wg sync.WaitGroup

		for range cpus {
			wg.Go(func() {
				for range want {
					c.Add(1)
				}
			})
		}
		wg.Wait()
		want = want * cpus
		if got := c.Total(); got != want {
			t.Errorf("Add want %d, got %d", want, got)
		}
	})

	t.Run("GOMAXPROCS multiple goroutines adding", func(t *testing.T) {
		c := sharded.NewCounter()
		var want int64 = 100000
		cpus := int64(runtime.GOMAXPROCS(0) * 4)
		var wg sync.WaitGroup

		for range cpus {
			wg.Go(func() {
				for range want {
					c.Add(1)
				}
			})
		}
		wg.Wait()
		want = want * cpus
		if got := c.Total(); got != want {
			t.Errorf("Add want %d, got %d", want, got)
		}
	})
}

func TestSpineGrow(t *testing.T) {
	s := sharded.NewSpine()
	s.Grow(10, nil)
}
