// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package gomoteclient is an ergonomic, concurrency-safe wrapper around the
// gomote command-line tool (golang.org/x/build/cmd/gomote). It is intended to
// replace ad-hoc shelling out to the gomote binary with strongly-typed,
// context-aware, retry-capable command construction.
//
// # Transport
//
// The client wraps the gomote CLI; it does not speak the coordinator gRPC
// protocol directly. The CLI handles authentication, so callers only need a
// working, authenticated gomote on PATH (or allow the client to bootstrap one).
// Command execution goes through the unexported runner interface, which both
// isolates the os/exec dependency for testing and leaves room for an alternative
// backend in the future.
//
// # Security posture
//
// The client never invokes a shell: commands are executed by absolute path with
// an explicit argument vector, eliminating the shell-injection surface that
// arises from string concatenation. Inputs that become argv elements (builder
// types, instance IDs, environment keys) are validated to prevent flag
// smuggling. The subprocess receives an explicit, curated environment rather
// than inheriting the host's, and [Client.Info] redacts secret-looking values.
//
// Bootstrapping (building gomote from source when it is missing) is opt-in via
// [Config.AllowBootstrap]. Builds run in an isolated sandbox with module
// checksum verification left enabled. Pinning [Config.GomoteVersion] yields a
// reproducible build; leaving it empty resolves "@latest", which is convenient
// but not reproducible and is logged as a warning.
//
// # Example
//
//	c, err := gomoteclient.New(ctx, gomoteclient.Config{})
//	if err != nil {
//		log.Fatal(err)
//	}
//	inst, err := c.Create(ctx, gomoteclient.CreateOptions{BuilderType: "gotip-linux-amd64"})
//	if err != nil {
//		log.Fatal(err)
//	}
//	defer inst.Destroy(ctx)
//	res, err := inst.Run(ctx, gomoteclient.RunOptions{
//		Dir:     "tmp/sharded",
//		Command: "go",
//		Args:    []string{"test", "-bench", "."},
//	})
//	_ = res
//
// # Coverage
//
// The wrapper exposes create, list, run, push, destroy, ping, ls, rm, the
// put/puttar/putbootstrap upload family, and gettar download. Builder types are
// the named [BuilderType]; discover the authoritative set for the connected
// coordinator with [Client.BuilderTypes] rather than hard-coding names. The
// coordinator address is selectable via [Config.Server]. gomote's interactive
// (ssh, rdp) and group subcommands are intentionally out of scope: they do not
// fit a captured-output, single-instance model.
package gomoteclient
