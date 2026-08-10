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
	_ rwMutex = (*BravoRWMutex)(nil)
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
// All but one entry match [sync.RWMutex]'s semantics exactly. The exception is
// bravo, which requires RUnlock from the goroutine that called RLock; see
// allowsCrossGoroutineRUnlock and the BravoRWMutex documentation for why that
// is inherent to the algorithm rather than a defect in the port.
var rwImpls = []rwImpl{
	{"stdlib", func() rwMutex { return new(stdsync.RWMutex) }},
	{"sharded", func() rwMutex { return new(RWMutex) }},
	{"snzi", func() rwMutex { return new(SNZIRWMutex) }},
	{"bravo", func() rwMutex { return new(BravoRWMutex) }},
	{"cohort", func() rwMutex { return new(CohortRWMutex) }},
}

// allowsCrossGoroutineRUnlock reports whether an implementation permits
// RUnlock from a goroutine other than the one that called RLock, as
// [sync.RWMutex] does.
//
// Only bravo does not. BRAVO's read-unlock needs the token its read-lock
// returned, RUnlock has nowhere to carry one, and goroutine identity is the
// only substitute available - which is exactly what makes releasing from
// another goroutine impossible. See the BravoRWMutex documentation.
func allowsCrossGoroutineRUnlock(name string) bool { return name != "bravo" }
