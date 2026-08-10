// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package sync

// goToken returns a value identifying the calling goroutine.
//
// It returns the g pointer, read from the g pseudo-register, which the Go
// assembler makes available in every package. That is deliberately not the
// goroutine id: reaching the id means loading a field of the runtime's g
// struct at an offset that changes between Go releases, so a package doing
// that has to carry a per-version offset table (which is what
// github.com/petermattis/goid does). The pointer needs no layout knowledge at
// all, so it survives Go upgrades that would silently break an offset.
//
// The guarantee is exactly what [BravoRWMutex] needs and no more: two
// goroutines that are alive at the same time never share a token. The runtime
// recycles g structs, so a token may be reused after the goroutine that had it
// has exited - which is harmless here, because a goroutine that has exited
// cannot still be holding a read lock. See TestGoTokenDistinctAmongLive.
//
// On architectures without an assembly implementation goToken returns 0; see
// gtoken_stub.go and the fallback it forces in [BravoRWMutex].

// goTokenSupported reports whether goToken returns real goroutine identity on
// this architecture.
func goTokenSupported() bool { return goToken() != 0 }
