// Copyright 2025 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package sync

import (
	"math"
	"runtime"
	"sync"
	"testing"
)

func TestCounterAddInt64(t *testing.T) {
	t.Run("single goroutine add", func(t *testing.T) {
		c := NewCounter[int64]()
		var want int64 = 100000
		for range want {
			c.Add(1)
		}
		if got := c.Value(); got != want {
			t.Errorf("Add want %d, got %d", want, got)
		}
	})

	t.Run("GOMAXPROCS goroutines adding", func(t *testing.T) {
		c := NewCounter[int64]()
		var want int64 = 100000
		cpus := int64(runtime.GOMAXPROCS(0))
		var wg sync.WaitGroup

		for range cpus {
			wg.Add(1)
			go func() {
				for range want {
					c.Add(1)
				}
				wg.Done()
			}()
		}
		wg.Wait()
		want = want * cpus
		if got := c.Value(); got != want {
			t.Errorf("Add want %d, got %d", want, got)
		}
	})

	t.Run("GOMAXPROCS multiple goroutines adding", func(t *testing.T) {
		c := NewCounter[int64]()
		var want int64 = 100000
		cpus := int64(runtime.GOMAXPROCS(0) * 4)
		var wg sync.WaitGroup

		for range cpus {
			wg.Add(1)
			go func() {
				for range want {
					c.Add(1)
				}
				wg.Done()
			}()
		}
		wg.Wait()
		want = want * cpus
		if got := c.Value(); got != want {
			t.Errorf("Add want %d, got %d", want, got)
		}
	})
}

func TestCountersAddInt64(t *testing.T) {
	t.Run("single goroutine add", func(t *testing.T) {
		var wg sync.WaitGroup
		singleCounter := func() {
			defer wg.Done()

			c := NewCounter[int64]()
			var want int64 = 100000
			for range want {
				c.Add(1)
			}
			if got := c.Value(); got != want {
				t.Errorf("Add want %d, got %d", want, got)
			}
		}
		for range 1000 {
			wg.Add(1)
			go singleCounter()
		}
		wg.Wait()
	})

	t.Run("GOMAXPROCS goroutines adding", func(t *testing.T) {
		var wg sync.WaitGroup
		singleCounter := func() {
			defer wg.Done()

			c := NewCounter[int64]()
			var want int64 = 100000
			cpus := int64(runtime.GOMAXPROCS(0))
			var iwg sync.WaitGroup
			for range cpus {
				iwg.Add(1)
				go func() {
					for range want {
						c.Add(1)
					}
					iwg.Done()
				}()
			}
			iwg.Wait()
			want = want * cpus
			if got := c.Value(); got != want {
				t.Errorf("Add want %d, got %d", want, got)
			}
		}
		for range 1000 {
			wg.Add(1)
			go singleCounter()
		}
		wg.Wait()
	})

	t.Run("GOMAXPROCS multiple goroutines adding", func(t *testing.T) {
		var wg sync.WaitGroup
		singleCounter := func() {
			defer wg.Done()

			c := NewCounter[int64]()
			var want int64 = 100000
			cpus := int64(runtime.GOMAXPROCS(0) * 4)
			var iwg sync.WaitGroup

			for range cpus {
				iwg.Add(1)
				go func() {
					for range want {
						c.Add(1)
					}
					iwg.Done()
				}()
			}
			iwg.Wait()
			want = want * cpus
			if got := c.Value(); got != want {
				t.Errorf("Add want %d, got %d", want, got)
			}
		}
		for range 1000 {
			wg.Add(1)
			go singleCounter()
		}
		wg.Wait()
	})
}

func TestCounterAddFloat64(t *testing.T) {
	t.Run("single goroutine add", func(t *testing.T) {
		c := NewCounter[float64]()
		var want int64 = 100000
		for range want {
			c.Add(1)
		}
		if got := c.Value(); !floatEqual(got, float64(want)) {
			t.Errorf("Add want %d, got %v", want, got)
		}
	})

	t.Run("GOMAXPROCS goroutines adding", func(t *testing.T) {
		c := NewCounter[float64]()
		var want int64 = 100000
		cpus := int64(runtime.GOMAXPROCS(0))
		var wg sync.WaitGroup

		for range cpus {
			wg.Add(1)
			go func() {
				for range want {
					c.Add(1)
				}
				wg.Done()
			}()
		}
		wg.Wait()
		want = want * cpus
		if got := c.Value(); !floatEqual(got, float64(want)) {
			t.Errorf("Add want %d, got %v", want, got)
		}
	})

	t.Run("GOMAXPROCS multiple goroutines adding", func(t *testing.T) {
		c := NewCounter[float64]()
		var want int64 = 100000
		cpus := int64(runtime.GOMAXPROCS(0) * 4)
		var wg sync.WaitGroup

		for range cpus {
			wg.Add(1)
			go func() {
				for range want {
					c.Add(1)
				}
				wg.Done()
			}()
		}
		wg.Wait()
		want = want * cpus
		if got := c.Value(); !floatEqual(got, float64(want)) {
			t.Errorf("Add want %d, got %v", want, got)
		}
	})
}

func TestCountersAddFloat64(t *testing.T) {
	t.Run("single goroutine add", func(t *testing.T) {
		var wg sync.WaitGroup
		singleCounter := func() {
			defer wg.Done()

			c := NewCounter[float64]()
			var want int64 = 100000
			for range want {
				c.Add(1)
			}
			if got := c.Value(); !floatEqual(got, float64(want)) {
				t.Errorf("Add want %d, got %v", want, got)
			}
		}
		for range 1000 {
			wg.Add(1)
			go singleCounter()
		}
		wg.Wait()
	})

	t.Run("GOMAXPROCS goroutines adding", func(t *testing.T) {
		var wg sync.WaitGroup
		singleCounter := func() {
			defer wg.Done()

			c := NewCounter[float64]()
			var want int64 = 100000
			cpus := int64(runtime.GOMAXPROCS(0))
			var iwg sync.WaitGroup
			for range cpus {
				iwg.Add(1)
				go func() {
					for range want {
						c.Add(1)
					}
					iwg.Done()
				}()
			}
			iwg.Wait()
			want = want * cpus
			if got := c.Value(); !floatEqual(got, float64(want)) {
				t.Errorf("Add want %d, got %v", want, got)
			}
		}
		for range 1000 {
			wg.Add(1)
			go singleCounter()
		}
		wg.Wait()
	})

	t.Run("GOMAXPROCS multiple goroutines adding", func(t *testing.T) {
		var wg sync.WaitGroup
		singleCounter := func() {
			defer wg.Done()

			c := NewCounter[float64]()
			var want int64 = 100000
			cpus := int64(runtime.GOMAXPROCS(0) * 4)
			var iwg sync.WaitGroup

			for range cpus {
				iwg.Add(1)
				go func() {
					for range want {
						c.Add(1)
					}
					iwg.Done()
				}()
			}
			iwg.Wait()
			want = want * cpus
			if got := c.Value(); !floatEqual(got, float64(want)) {
				t.Errorf("Add want %d, got %v", want, got)
			}
		}
		for range 1000 {
			wg.Add(1)
			go singleCounter()
		}
		wg.Wait()
	})
}

func floatEqual(a, b float64) bool {
	if a == b {
		return true
	}
	const epsilon = 1e-9
	diff := math.Abs(a - b)
	if a == 0 || b == 0 || diff < math.SmallestNonzeroFloat64 {
		return diff <= epsilon
	}
	return diff <= epsilon*math.Max(math.Abs(a), math.Abs(b))
}
