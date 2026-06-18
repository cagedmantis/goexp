// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package gomoteclient

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestValidateBinary(t *testing.T) {
	dir := t.TempDir() // 0700, not world-writable
	good := filepath.Join(dir, "gomote")
	if err := os.WriteFile(good, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if abs, err := validateBinary(good); err != nil || abs != good {
		t.Fatalf("validateBinary(good) = %q, %v", abs, err)
	}

	notExec := filepath.Join(dir, "data")
	if err := os.WriteFile(notExec, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := validateBinary(notExec); err == nil {
		t.Error("expected non-executable file to be rejected")
	}

	if runtime.GOOS != "windows" {
		ww := filepath.Join(dir, "wide")
		if err := os.WriteFile(ww, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		// Chmod explicitly: WriteFile's mode is subject to umask.
		if err := os.Chmod(ww, 0o757); err != nil {
			t.Fatal(err)
		}
		if _, err := validateBinary(ww); err == nil {
			t.Error("expected world-writable binary to be rejected")
		}
	}

	if _, err := validateBinary(filepath.Join(dir, "missing")); err == nil {
		t.Error("expected missing file to be rejected")
	}
}

func TestNewBootstrapDisabled(t *testing.T) {
	// Point PATH at an empty dir so gomote cannot be found.
	t.Setenv("PATH", t.TempDir())
	_, err := New(context.Background(), Config{AllowBootstrap: false})
	if err == nil {
		t.Fatal("expected error when gomote is absent and bootstrap disabled")
	}
	if !strings.Contains(err.Error(), "AllowBootstrap") {
		t.Errorf("error = %v, want mention of AllowBootstrap", err)
	}
}

func TestNewWithExplicitBinary(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "gomote")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	c, err := New(context.Background(), Config{BinaryPath: bin})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if info := c.Info(); info.BinaryPath != bin || info.BinarySource != SourceExplicit {
		t.Errorf("Info = %+v", info)
	}
}

func TestBootstrapEnvIsolation(t *testing.T) {
	t.Setenv("GOPATH", "/host/gopath")
	t.Setenv("GOCACHE", "/host/gocache")
	sandbox := "/sandbox"
	env := bootstrapEnv(sandbox)

	want := map[string]string{
		"GOBIN":   filepath.Join(sandbox, "bin"),
		"GOPATH":  filepath.Join(sandbox, "gopath"),
		"GOCACHE": filepath.Join(sandbox, "gocache"),
	}
	got := map[string]string{}
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			got[k] = v
		}
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("env %s = %q, want %q (host value must not leak)", k, got[k], v)
		}
	}
	// Checksum verification must not be disabled.
	for _, kv := range env {
		if strings.HasPrefix(kv, "GONOSUMCHECK") || strings.Contains(kv, "-insecure") {
			t.Errorf("bootstrap weakened module verification: %q", kv)
		}
	}
}

// TestBootstrapSandboxBuild exercises the real sandbox build path. It performs
// no coordinator calls and creates no buildlets, but it does download and
// compile gomote, so it is guarded three ways: it skips under -short, it
// requires opt-in via GOMOTECLIENT_INTEGRATION=1 (so it stays dormant in CI's
// plain "go test ./..."), and it skips when no Go toolchain is present.
func TestBootstrapSandboxBuild(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping sandbox build in -short mode")
	}
	if os.Getenv("GOMOTECLIENT_INTEGRATION") != "1" {
		t.Skip("set GOMOTECLIENT_INTEGRATION=1 to run the sandbox build integration test")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not available")
	}

	sandbox := t.TempDir()
	c, err := New(context.Background(), Config{
		SandboxDir:     sandbox,
		AllowBootstrap: true,
		// Empty GomoteVersion resolves @latest per the approved design.
	})
	if err != nil {
		t.Fatalf("bootstrap New: %v", err)
	}

	info := c.Info()
	if info.BinarySource != SourceBootstrap {
		t.Errorf("BinarySource = %v, want bootstrap", info.BinarySource)
	}
	if !info.SandboxReady {
		t.Error("SandboxReady = false")
	}
	if _, err := validateBinary(info.BinaryPath); err != nil {
		t.Errorf("bootstrapped binary invalid: %v", err)
	}
	if !strings.HasPrefix(info.BinaryPath, sandbox) {
		t.Errorf("binary %q not under sandbox %q", info.BinaryPath, sandbox)
	}
}
