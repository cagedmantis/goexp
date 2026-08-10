// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package sync

import _ "unsafe" // for go:linkname

// runtime_procPin disables preemption and returns the current processor ID
// (P-ID). It ensures the goroutine stays on the current P until
// runtime_procUnpin is called.
//
//go:linkname runtime_procPin runtime.procPin
func runtime_procPin() int

// runtime_procUnpin re-enables preemption, undoing a single
// runtime_procPin. Implemented in the runtime.
//
//go:linkname runtime_procUnpin runtime.procUnpin
func runtime_procUnpin()

// runtime_nanotime returns the runtime's monotonic clock in nanoseconds. It
// is considerably cheaper than time.Now, which matters because
// [BravoRWMutex] consults it on the reader slow path. The standard library's
// sync package pulls the same symbol for sync.Mutex's starvation-mode
// bookkeeping.
//
//go:linkname runtime_nanotime runtime.nanotime
func runtime_nanotime() int64

// runtime_doSpin executes a short, architecture-appropriate pause sequence
// (PAUSE on x86, YIELD on arm64). It is what sync.Mutex uses for its active
// spin phase, and it is what the drain loops in this package use before
// falling back to runtime.Gosched.
//
// This symbol is pushed into the standard library's sync package by the
// runtime; we pull it back out from there.
//
//go:linkname runtime_doSpin sync.runtime_doSpin
func runtime_doSpin()
