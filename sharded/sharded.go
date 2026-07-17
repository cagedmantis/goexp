// Copyright 2025 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package sharded

import (
	"runtime"
	"sync"
	"sync/atomic"
)

// Merger interface for the merge function.
type Merger[T any] interface {
	// Called by Sharded to reduce the number of shards in the pool.
	Merge(other T) T
}

// Shard is a handle to all shards checked out from a [Sharded].
type shard[T Merger[T]] struct {
	value   T
	element *element[*shard[T]] // ptr to the associated list element.
	dead    atomic.Bool

	// srcPid records the P slot this shard was last checked into. checkout
	// and checkin write it while holding exclusive access to the shard (via
	// the atomic pointer handoff on the cache slot), but UpdateEach reads it
	// from a concurrently-running goroutine, via the shard list, without
	// ever acquiring that same handoff first. That read only ever needs a
	// hint of where to attempt its CAS -- a stale value just makes the CAS
	// fail and the caller re-reads on retry -- but it does need the access
	// itself to be race-free, hence atomic rather than a plain int.
	srcPid      atomic.Int32
	sourceCache atomic.Pointer[[]atomic.Pointer[shard[T]]]
}

func (s *shard[T]) mergeKill(in T) T {
	s.kill()
	return s.value.Merge(in)
}

func (s *shard[T]) kill() {
	s.dead.Store(true)
}

func (s *shard[T]) isDead() bool {
	return s.dead.Load()
}

func (s *shard[T]) setCache(ca []atomic.Pointer[shard[T]]) {
	s.sourceCache.Store(&ca)
}

func (s *shard[T]) cache() []atomic.Pointer[shard[T]] {
	ptr := s.sourceCache.Load()

	if ptr == nil {
		return nil
	}

	return *ptr
}

// Sharded is a pool of values that are optimistically processor-local.
//
// The zero value is ready to use. If NewShard is nil, new shards will start
// with the zero value of T.
type Sharded[T Merger[T]] struct {
	noCopy

	muCache   sync.Mutex // Lock held when growing the cache
	muIterAll sync.Mutex // Lock held when iterating through the shards
	muList    sync.Mutex

	NewShard func() T

	cache atomic.Pointer[[]atomic.Pointer[shard[T]]]
	list  *List[*shard[T]]
}

func NewSharded[T Merger[T]](fn func() T) *Sharded[T] {
	s := &Sharded[T]{
		list:     NewList[*shard[T]](),
		NewShard: fn,
	}
	x := make([]atomic.Pointer[shard[T]], runtime.GOMAXPROCS(0))
	s.cache.Store(&x)
	return s
}

func (s *Sharded[T]) Get(fn func(T)) {
	ca := *s.cache.Load()
	// get value from local shard[p]
	// if it does not exists create a local shard[p]
	lsh := s.checkout(ca)

	fn(lsh.value)

	// check shard into shard[p]
	// if shard exists, checkout then merge and attempt
	// to check shard into shard[p] again.
	s.checkin(lsh, ca)
}

func (s *Sharded[T]) Update(fn func(T) T) {
	ca := *s.cache.Load()

	// retrieve shard from shard[p].
	// if it does not exists create a shard for shard[p]
	sh := s.checkout(ca)

	// run callback function and set the results to the
	// the value stored in the shard.
	sh.value = fn(sh.value)

	// check shard into shard[p]
	// if shard exists, checkout then merge and attempt
	// to check shard into shard[p] again.
	s.checkin(sh, ca)
}

func (s *Sharded[T]) UpdateEach(fn func(T) T) {
	// guard against other *Each operations from running.
	s.muIterAll.Lock()

	// guard against list updates
	s.muList.Lock()
	// copy the old list
	localList := s.list
	// create a new list
	s.list = NewList[*shard[T]]()

	// copy the old cache
	localCache := *s.cache.Load()
	// create a new cache
	cache := make([]atomic.Pointer[shard[T]], runtime.GOMAXPROCS(0))
	// set the new cache as the connonical cache
	s.cache.Store(&cache)

	// release the list lock
	s.muList.Unlock()

	// create a new shard to merge values into. This shard will then be checked into the
	// current cache.
	localShard := s.newBareShard()

	// Iterate over each element in the list.
	// At this point, nothing is being added to the list thus it does not need to hold a lock.

	// Once we start iterating over shards in the list, we can't merge into shards that have already been read.
	for e := localList.Front(); e != nil; e = e.Next() {
		// resolve each shard
		sh := e.Value

		for {
			if sh.isDead() {
				break
			}
			// lookup the shard in the cache
			if ok := localCache[sh.srcPid.Load()].CompareAndSwap(sh, nil); !ok {
				continue
			}
			// merge the two shards
			localShard.value = sh.mergeKill(localShard.value)
			break
		}
	}
	localShard.value = fn(localShard.value)

	s.muList.Lock()
	localShard.element = s.list.PushBack(localShard)
	s.muList.Unlock()

	s.checkin(localShard, cache)

	s.muIterAll.Unlock()
}

func (s *Sharded[T]) GetEach(fn func(T)) {
	s.UpdateEach(func(in T) T {
		fn(in)
		return in
	})
}

func (s *Sharded[T]) checkin(sh *shard[T], ca []atomic.Pointer[shard[T]]) {
	var ok bool
	for {
		// pin the P
		pid := runtime_procPin()

		sh.srcPid.Store(int32(pid))

		// TODO sub-optimal. Needs a cleaner way of keeping track of origin cache.
		if sh.cache() == nil {
			sh.setCache(ca)
		}

		// if there is no checked in shard for the current P
		// check sh into that slot.
		if ok = sh.cache()[pid].CompareAndSwap(nil, sh); ok {
			runtime_procUnpin()
			return
		}

		// Checkout the current P's shard.
		lsh := sh.cache()[pid].Swap(nil)

		// The shard has been checked out. Try again.
		// This should happen very infrequently.
		if lsh == nil {
			runtime_procUnpin()
			continue
		}
		// unpin to run the merge
		runtime_procUnpin()

		// Merge the values with the checkout shard's value.
		// invalidate lsh
		sh.value = lsh.mergeKill(sh.value)

		// run the loop until we can check the shard into the slot for the local P.
	}
}

// checkout checks out a shard associated with the current P. If a shard
// does not exist for the local P, create one.
func (s *Sharded[T]) checkout(ca []atomic.Pointer[shard[T]]) *shard[T] {
	// pin to the p
	pid := runtime_procPin()

	// look up the shard in the cache
	// TODO grow the cache if needed in spine. In non-premeptable mode.
	existingShard := ca[pid].Swap(nil)

	runtime_procUnpin()

	// shard exists
	if existingShard != nil {
		existingShard.srcPid.Store(int32(pid))
		return existingShard
	}
	sh := s.newBareShard()

	s.muList.Lock()
	sh.element = s.list.PushBack(sh)
	ca = *s.cache.Load()

	// TODO tweak
	sh.setCache(ca)
	s.muList.Unlock()
	sh.srcPid.Store(int32(pid))
	sh.setCache(ca)
	return sh
}

// shard without adding it to the list
func (s *Sharded[T]) newBareShard() *shard[T] {
	localShard := new(shard[T])
	if s.NewShard != nil {
		// defined value
		localShard.value = s.NewShard()
	} else {
		// default value
		localShard.value = *new(T)
	}
	return localShard
}
