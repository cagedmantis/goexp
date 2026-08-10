// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build arm64 || amd64

package sync

// goToken is implemented in gtoken_arm64.s and gtoken_amd64.s. See gtoken.go
// for what it guarantees.
func goToken() uintptr
