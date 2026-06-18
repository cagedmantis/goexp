// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package gomoteclient

import (
	"slices"
	"strings"
)

// Info is a point-in-time snapshot of a Client's state. The Env field is
// redacted: values of secret-looking keys are masked.
type Info struct {
	// BinaryPath is the absolute path to the resolved gomote binary.
	BinaryPath string
	// BinarySource indicates how the binary was located.
	BinarySource Source
	// SandboxDir is the configured sandbox directory (may be empty).
	SandboxDir string
	// SandboxReady reports whether the binary was built into the sandbox.
	SandboxReady bool
	// GomoteVersion is the module version when known (bootstrap builds), else "".
	GomoteVersion string
	// ActiveInstances are the IDs of instances created via this Client that
	// have not been destroyed, sorted lexically.
	ActiveInstances []string
	// Env is the redacted environment passed to the gomote subprocess.
	Env []string
}

// Info returns a snapshot of the client's binary, sandbox, tracked instances,
// and (redacted) subprocess environment. It performs no command execution.
func (c *Client) Info() Info {
	c.mu.Lock()
	ids := make([]string, 0, len(c.instances))
	for id := range c.instances {
		ids = append(ids, id)
	}
	c.mu.Unlock()
	slices.Sort(ids)

	return Info{
		BinaryPath:      c.bin,
		BinarySource:    c.source,
		SandboxDir:      c.cfg.SandboxDir,
		SandboxReady:    c.source == SourceBootstrap,
		GomoteVersion:   c.version,
		ActiveInstances: ids,
		Env:             redactEnv(c.env),
	}
}

// redactEnv masks the values of secret-looking environment keys.
func redactEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && v != "" && secretKeyRe.MatchString(k) {
			out = append(out, k+"=***REDACTED***")
		} else {
			out = append(out, kv)
		}
	}
	return out
}
