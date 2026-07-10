// Copyright 2025 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package sync_test

import (
	"math"
	"math/rand/v2"
	"sync/atomic"
	"testing"
	"unsafe"

	"golang.org/x/sys/cpu"

	"argc.dev/goexp/sync"
)

func BenchmarkCounter(b *testing.B) {
	b.Run("impl=atomic/op=Add/value=int64/par=single", func(b *testing.B) {
		var c atomic.Int64
		b.ResetTimer()
		for range b.N {
			c.Add(1)
		}
	})

	b.Run("impl=counter/op=Add/value=int64/par=single", func(b *testing.B) {
		c := sync.NewCounter[int64]()
		b.ResetTimer()
		for range b.N {
			c.Add(1)
		}
	})

	b.Run("impl=atomic/op=Add/value=float64/par=single", func(b *testing.B) {
		var c atomicFloat64
		b.ResetTimer()
		for range b.N {
			c.Add(1)
		}
	})

	b.Run("impl=counter/op=Add/value=float64/par=single", func(b *testing.B) {
		c := sync.NewCounter[float64]()
		b.ResetTimer()
		for range b.N {
			c.Add(1)
		}
	})

	b.Run("impl=atomic/op=Value/value=int64/par=single", func(b *testing.B) {
		var c atomic.Int64
		c.Add(1)
		b.ResetTimer()
		for range b.N {
			c.Load()
		}
	})

	b.Run("impl=counter/op=Value/value=int64/par=single", func(b *testing.B) {
		c := sync.NewCounter[int64]()
		c.Add(1)
		b.ResetTimer()
		for range b.N {
			c.Value()
		}
	})

	b.Run("impl=atomic/op=Value/value=float64/par=single", func(b *testing.B) {
		var c atomicFloat64
		c.Add(1)
		b.ResetTimer()
		for range b.N {
			c.Value()
		}
	})

	b.Run("impl=counter/op=Value/value=float64/par=single", func(b *testing.B) {
		c := sync.NewCounter[float64]()
		c.Add(1)
		b.ResetTimer()
		for range b.N {
			c.Value()
		}
	})

}

func BenchmarkCounterParallel(b *testing.B) {
	b.Run("impl=atomic/op=Add/value=int64/par=multi", func(b *testing.B) {
		var c atomic.Int64
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				c.Add(1)
			}
		})
	})

	b.Run("impl=counter/op=Add/value=int64/par=multi", func(b *testing.B) {
		c := sync.NewCounter[int64]()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				c.Add(1)
			}
		})
	})

	b.Run("impl=atomic/op=Add/value=float64/par=multi", func(b *testing.B) {
		var c atomicFloat64
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				c.Add(1)
			}
		})
	})

	b.Run("impl=counter/op=Add/value=float64/par=multi", func(b *testing.B) {
		c := sync.NewCounter[float64]()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				c.Add(1)
			}
		})
	})

	b.Run("impl=atomic/op=Value/value=int64/par=multi", func(b *testing.B) {
		var c atomic.Int64
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				c.Load()
			}
		})
	})

	b.Run("impl=counter/op=Value/value=int64/par=multi", func(b *testing.B) {
		c := sync.NewCounter[int64]()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				c.Value()
			}
		})
	})

	b.Run("impl=atomic/op=Value/value=float64/par=multi", func(b *testing.B) {
		var c atomicFloat64
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				c.Value()
			}
		})
	})

	b.Run("impl=counter/op=Value/value=float64/par=multi", func(b *testing.B) {
		c := sync.NewCounter[float64]()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				c.Value()
			}
		})
	})
}

func BenchmarkCounterMixed(b *testing.B) {
	b.Run("impl=atomic/op=value:add=1:99/value=int64/par=multi", func(b *testing.B) {
		var c atomic.Int64
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if rand.IntN(100) != 0 {
					c.Add(1)
				} else {
					c.Load()
				}
			}
		})
	})

	b.Run("impl=counter/op=value:add=1:99/value=int64/par=multi", func(b *testing.B) {
		c := sync.NewCounter[int64]()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if rand.IntN(100) != 0 {
					c.Add(1)
				} else {
					c.Value()
				}
			}
		})
	})

	b.Run("impl=atomic/op=value:add=1:99/value=float64/par=multi", func(b *testing.B) {
		var c atomicFloat64
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if rand.IntN(100) != 0 {
					c.Add(1)
				} else {
					c.Value()
				}
			}
		})
	})

	b.Run("impl=counter/op=value:add=1:99/value=float64/par=multi", func(b *testing.B) {
		c := sync.NewCounter[float64]()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if rand.IntN(100) != 0 {
					c.Add(1)
				} else {
					c.Value()
				}
			}
		})
	})

	b.Run("impl=atomic/op=value:add=10:90/value=int64/par=multi", func(b *testing.B) {
		var c atomic.Int64
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if rand.IntN(100) < 90 {
					c.Add(1)
				} else {
					c.Load()
				}
			}
		})
	})

	b.Run("impl=counter/op=value:add=10:90/value=int64/par=multi", func(b *testing.B) {
		c := sync.NewCounter[int64]()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if rand.IntN(100) < 90 {
					c.Add(1)
				} else {
					c.Value()
				}
			}
		})
	})

	b.Run("impl=atomic/op=value:add=10:90/value=float64/par=multi", func(b *testing.B) {
		var c atomicFloat64
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if rand.IntN(100) < 90 {
					c.Add(1)
				} else {
					c.Value()
				}
			}
		})
	})

	b.Run("impl=counter/op=value:add=10:90/value=float64/par=multi", func(b *testing.B) {
		c := sync.NewCounter[float64]()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if rand.IntN(100) < 90 {
					c.Add(1)
				} else {
					c.Value()
				}
			}
		})
	})
}

func newCounters[T int64 | float64](n int) []*sync.Counter[T] {
	c := make([]*sync.Counter[T], n)
	for idx := range n {
		c[idx] = sync.NewCounter[T]()
	}
	return c
}

func BenchmarkCounterRandom(b *testing.B) {
	const countPerCacheLine = int(unsafe.Sizeof(cpu.CacheLinePad{}) / unsafe.Sizeof(uint64(0)))

	b.Run("impl=atomic/op=value:add=1:99/value=int64/par=multi", func(b *testing.B) {
		c := make([]atomic.Int64, countPerCacheLine)
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if rand.IntN(100) != 0 {
					c[rand.IntN(countPerCacheLine)].Add(1)
				} else {
					c[rand.IntN(countPerCacheLine)].Load()
				}
			}
		})
	})

	b.Run("impl=counter/op=value:add=1:99/value=int64/par=multi", func(b *testing.B) {
		c := newCounters[int64](countPerCacheLine)
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if rand.IntN(100) != 0 {
					c[rand.IntN(countPerCacheLine)].Add(1)
				} else {
					c[rand.IntN(countPerCacheLine)].Value()
				}
			}
		})
	})

	b.Run("impl=atomic/op=value:add=1:99/value=float64/par=multi", func(b *testing.B) {
		c := make([]atomicFloat64, countPerCacheLine)
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if rand.IntN(100) != 0 {
					c[rand.IntN(countPerCacheLine)].Add(1)
				} else {
					c[rand.IntN(countPerCacheLine)].Value()
				}
			}
		})
	})

	b.Run("impl=counter/op=value:add=1:99/value=float64/par=multi", func(b *testing.B) {
		c := newCounters[float64](countPerCacheLine)
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if rand.IntN(100) != 0 {
					c[rand.IntN(countPerCacheLine)].Add(1)
				} else {
					c[rand.IntN(countPerCacheLine)].Value()
				}
			}
		})
	})

	b.Run("impl=atomic/op=value:add=10:90/value=int64/par=multi", func(b *testing.B) {
		c := make([]atomic.Int64, countPerCacheLine)
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if rand.IntN(100) < 90 {
					c[rand.IntN(countPerCacheLine)].Add(1)
				} else {
					c[rand.IntN(countPerCacheLine)].Load()
				}
			}
		})
	})

	b.Run("impl=counter/op=value:add=10:90/value=int64/par=multi", func(b *testing.B) {
		c := newCounters[int64](countPerCacheLine)
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if rand.IntN(100) < 90 {
					c[rand.IntN(countPerCacheLine)].Add(1)
				} else {
					c[rand.IntN(countPerCacheLine)].Value()
				}
			}
		})
	})

	b.Run("impl=atomic/op=value:add=10:90/value=float64/par=multi", func(b *testing.B) {
		c := make([]atomicFloat64, countPerCacheLine)
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if rand.IntN(100) < 90 {
					c[rand.IntN(countPerCacheLine)].Add(1)
				} else {
					c[rand.IntN(countPerCacheLine)].Value()
				}
			}
		})
	})

	b.Run("impl=counter/op=value:add=10:90/value=float64/par=multi", func(b *testing.B) {
		c := newCounters[float64](countPerCacheLine)
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if rand.IntN(100) < 90 {
					c[rand.IntN(countPerCacheLine)].Add(1)
				} else {
					c[rand.IntN(countPerCacheLine)].Value()
				}
			}
		})
	})
}

type atomicFloat64 struct {
	val atomic.Uint64
}

func (af *atomicFloat64) Add(delta float64) {
	for {
		old := af.val.Load()
		newVal := math.Float64bits(math.Float64frombits(old) + delta)
		if af.val.CompareAndSwap(old, newVal) {
			break
		}
	}
}

func (af *atomicFloat64) Value() float64 {
	return math.Float64frombits(af.val.Load())
}
