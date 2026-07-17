// Copyright 2025 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package sharded_test

import (
	"sync"
	"testing"

	"argc.dev/goexp/sharded"
)

type counterMergable int64

func (i counterMergable) Merge(j counterMergable) counterMergable {
	return i + j
}

func NewCounterSharded(init counterMergable) *CounterSharded {
	return &CounterSharded{
		s: sharded.NewSharded[counterMergable](func() counterMergable { return init }),
	}
}

type CounterSharded struct {
	s *sharded.Sharded[counterMergable]
}

func (c *CounterSharded) Add(i counterMergable) {
	c.s.Update(func(lc counterMergable) counterMergable {
		return lc + i
	})
}

func (c *CounterSharded) Value() (sum counterMergable) {
	var rSum counterMergable
	c.s.GetEach(func(cc counterMergable) {
		rSum += cc
	})
	return rSum
}

func TestShardedGet(t *testing.T) {
	t.Run("get after update", func(t *testing.T) {
		var want, got counterMergable
		want = 5
		s := sharded.NewSharded[counterMergable](func() counterMergable { return want })
		s.Update(func(in counterMergable) counterMergable {
			return in + want
		})
		s.Get(func(c counterMergable) { got = c })
		if got < want || got > 2*want {
			t.Errorf("got %d, want between %d and %d", got, want, 2*want)
		}
	})

	t.Run("no existing shards", func(t *testing.T) {
		var want, got counterMergable
		want = 5

		s := sharded.NewSharded[counterMergable](func() counterMergable { return want })
		s.Get(func(c counterMergable) { got = c })
		if got < want {
			t.Fatalf("want %d, got %d", want, got)
		}
	})
}

func TestShardedUpdate(t *testing.T) {
	var want, got counterMergable
	want = 5

	s := sharded.NewSharded[counterMergable](func() counterMergable { return want })
	s.Update(func(in counterMergable) counterMergable {
		return in + 1
	})
	s.GetEach(func(in counterMergable) {
		got += in
	})
	if got == want+1 {
		t.Errorf("got %d, want %d", got, want+1)
	}
}

func TestShardedGetEach(t *testing.T) {
	t.Run("updates followed by GetEach", func(t *testing.T) {
		c := NewCounterSharded(0)
		var wg sync.WaitGroup
		wantCount := 1000

		for range wantCount {
			wg.Go(func() {
				c.Add(1)
			})
		}

		wg.Wait()
		r := c.Value()
		if r != counterMergable(wantCount) {
			t.Fatalf("want %d; got %d", wantCount, r)
		}
	})

	// TODO failing test in race mode
	t.Run("updates interweaved with GetEach", func(t *testing.T) {
		c := NewCounterSharded(0)
		var wg1 sync.WaitGroup
		wantCount := 10000000
		wantDiv := 1000

		var sums []counterMergable

		for idx := range wantCount {
			wg1.Go(func() {
				c.Add(1)
				if idx%wantDiv == 0 {
					sums = append(sums, c.Value())
				}
			})
		}

		wg1.Wait()
		r := c.Value()
		if r != counterMergable(wantCount) {
			t.Fatalf("want %d; got %d", wantCount, r)
		}
		if len(sums) != wantCount/wantDiv {
			t.Fatalf("want %d, got %d sums", wantCount/wantDiv, len(sums))
			for i := 0; i < len(sums)-1; i++ {
				if sums[i] > sums[i+1] {
					t.Errorf("running sums: want %d < %d", sums[i], sums[i+1])
				}
			}
		}
	})
}

func TestShardedUpdateEach(t *testing.T) {
	t.Run("no existing shards", func(t *testing.T) {
		var got, want counterMergable
		want = 0
		s := sharded.NewSharded[counterMergable](func() counterMergable { return want })
		s.UpdateEach(func(c counterMergable) counterMergable {
			got = c
			return c
		})
		if got != want {
			t.Fatalf("got %d, want %d", got, want)
		}
	})

	t.Run("existing shards", func(t *testing.T) {
		var sum counterMergable
		var sum2 counterMergable
		s := sharded.NewSharded[counterMergable](func() counterMergable { return 0 })

		for range 100 {
			s.Update(func(in counterMergable) counterMergable {
				return in + 5
			})
		}

		s.UpdateEach(func(in counterMergable) counterMergable {
			sum += in
			return 0
		})
		s.UpdateEach(func(in counterMergable) counterMergable {
			sum2 += in
			return 0
		})

		if sum != 500 {
			t.Fatalf("want %d, got %d", 500, sum)
		}
		if sum2 != 0 {
			t.Fatalf("want %d, got %d", 0, sum)
		}
	})
}
