// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build amd64

#include "textflag.h"

// func goToken() uintptr
//
// g is the Go assembler's pseudo-register for the current goroutine's g
// pointer. Reading it needs no knowledge of the g struct's layout, so this
// does not have to track Go releases.
TEXT ·goToken(SB), NOSPLIT|NOFRAME, $0-8
	MOVQ	g, AX
	MOVQ	AX, ret+0(FP)
	RET
