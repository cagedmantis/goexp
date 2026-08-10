// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package sync

import (
	stdsync "sync"
)

// rwMutex is the method set shared by every reader-writer lock in this
// package and by [sync.RWMutex]. Every implementation is exercised through
// this interface so that the tests in rwmutex_test.go and the benchmarks in
// rwmutex_bench_test.go apply uniformly, and so that adding an
// implementation is a one-line change to rwImpls.
//
// Note that the benchmarks deliberately do *not* call through this
// interface in their inner loops; see rwmutex_bench_test.go.
type rwMutex interface {
	Lock()
	Unlock()
	TryLock() bool
	RLock()
	RUnlock()
	TryRLock() bool
	RLocker() stdsync.Locker
}

var (
	_ rwMutex = (*stdsync.RWMutex)(nil)
	_ rwMutex = (*RWMutex)(nil)
	_ rwMutex = (*SNZIRWMutex)(nil)
	_ rwMutex = (*CohortRWMutex)(nil)
)

// rwImpl names one reader-writer lock implementation under test.
type rwImpl struct {
	// name is used as a benchmark and subtest key. Keeping it to the bare
	// implementation name lets benchstat pivot on it with
	// "benchstat -col /impl".
	name string
	// new returns a fresh, zero-valued lock.
	new func() rwMutex
}

// rwImpls is the set of implementations every shared test and benchmark
// runs against. stdlib is first so it reads as the baseline column in
// benchstat output.
//
// Every entry must match [sync.RWMutex]'s semantics; that is the admission
// criterion for this package, and it is what lets one test suite apply to all
// of them without per-implementation exceptions. BRAVO was implemented and
// removed for failing it - see REFERENCES.md.
var rwImpls = []rwImpl{
	{"stdlib", func() rwMutex { return new(stdsync.RWMutex) }},
	{"sharded", func() rwMutex { return new(RWMutex) }},
	{"snzi", func() rwMutex { return new(SNZIRWMutex) }},
	{"cohort", func() rwMutex { return new(CohortRWMutex) }},
}
