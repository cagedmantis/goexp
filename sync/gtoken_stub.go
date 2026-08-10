// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build !arm64 && !amd64

package sync

// goToken returns 0 on architectures with no assembly implementation, which
// [BravoRWMutex] treats as "goroutine identity unavailable" and responds to by
// never taking its biased fast path. The lock stays correct everywhere; it is
// only fast where a token can be had.
func goToken() uintptr { return 0 }
