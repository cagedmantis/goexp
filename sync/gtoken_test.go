// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package sync

import (
	"runtime"
	stdsync "sync"
	"testing"
)

// TestGoTokenStable verifies that a goroutine's token does not change
// underneath it, including across a scheduling point that may migrate it to a
// different P. [BravoRWMutex] relies on this to find, at RUnlock, the slot it
// claimed at RLock.
func TestGoTokenStable(t *testing.T) {
	if !goTokenSupported() {
		t.Skip("goToken unavailable on this architecture")
	}
	want := goToken()
	for range 1000 {
		if got := goToken(); got != want {
			t.Fatalf("token changed within one goroutine: %#x -> %#x", want, got)
		}
		runtime.Gosched()
	}
}

// TestGoTokenDistinctAmongLive verifies the property [BravoRWMutex] actually
// needs: no two goroutines that are alive at the same time share a token.
//
// Tokens are *not* unique over the life of the program. The runtime keeps a
// free list of g structs and reuses them, so a token is recycled once its
// goroutine exits. That is harmless here - a goroutine that has exited cannot
// still hold a read lock - but it does mean the weaker "alive at the same
// time" property is the one to test, and the reason this test holds every
// goroutine open until all of them have registered.
func TestGoTokenDistinctAmongLive(t *testing.T) {
	if !goTokenSupported() {
		t.Skip("goToken unavailable on this architecture")
	}
	const n = 500
	var mu stdsync.Mutex
	seen := make(map[uintptr]int, n)

	var start, hold, done stdsync.WaitGroup
	start.Add(1)
	hold.Add(1)
	done.Add(n)
	for i := range n {
		go func(i int) {
			defer done.Done()
			start.Wait()
			tok := goToken()
			mu.Lock()
			if prev, dup := seen[tok]; dup {
				t.Errorf("token %#x shared by live goroutines %d and %d", tok, prev, i)
			}
			seen[tok] = i
			mu.Unlock()
			hold.Wait() // stay alive until everyone has registered
		}(i)
	}
	start.Done()
	for {
		mu.Lock()
		got := len(seen)
		mu.Unlock()
		if got == n {
			break
		}
		runtime.Gosched()
	}
	hold.Done()
	done.Wait()

	if len(seen) != n {
		t.Fatalf("got %d distinct tokens across %d live goroutines, want %d", len(seen), n, n)
	}
}

// TestGoTokenNonZero guards the invariant the bravoSlot protocol depends on:
// a real token is never 0, so the intermediate slot state (lock set, owner
// still 0) can never be mistaken by a scanner for an owned slot.
func TestGoTokenNonZero(t *testing.T) {
	if !goTokenSupported() {
		t.Skip("goToken unavailable on this architecture")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if goToken() == 0 {
			t.Error("goToken returned 0 on a supported architecture")
		}
	}()
	<-done
}
