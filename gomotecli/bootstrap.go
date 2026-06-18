// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package gomoteclient

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// gomoteModule is the module path built during bootstrap.
const gomoteModule = "golang.org/x/build/cmd/gomote"

// resolveBinary locates a usable gomote binary, returning its absolute path, the
// source it came from, and the module version when known.
//
// Order: Config.BinaryPath, then PATH, then bootstrap (only if AllowBootstrap).
func resolveBinary(ctx context.Context, cfg Config, log *slog.Logger) (path string, src Source, version string, err error) {
	if cfg.BinaryPath != "" {
		abs, verr := validateBinary(cfg.BinaryPath)
		if verr != nil {
			return "", SourceUnknown, "", fmt.Errorf("gomoteclient: invalid BinaryPath: %w", verr)
		}
		return abs, SourceExplicit, "", nil
	}

	if p, lerr := exec.LookPath("gomote"); lerr == nil {
		if abs, verr := validateBinary(p); verr == nil && !inWorkingDir(abs) {
			return abs, SourcePATH, "", nil
		} else if verr != nil {
			log.Warn("gomote found on PATH but rejected", "path", p, "reason", verr)
		}
	}

	if !cfg.AllowBootstrap {
		return "", SourceUnknown, "", fmt.Errorf("gomoteclient: gomote not found on PATH and AllowBootstrap is false")
	}
	return bootstrap(ctx, cfg, log)
}

// validateBinary verifies that path refers to a regular, owner-executable file
// that is not world-writable and does not live in a world-writable directory.
// It returns the cleaned absolute path.
func validateBinary(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	fi, err := os.Stat(abs)
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", abs)
	}
	if fi.Mode().Perm()&0o111 == 0 {
		return "", fmt.Errorf("%s is not executable", abs)
	}
	if fi.Mode().Perm()&0o002 != 0 {
		return "", fmt.Errorf("%s is world-writable", abs)
	}
	if di, err := os.Stat(filepath.Dir(abs)); err == nil && di.Mode().Perm()&0o002 != 0 {
		return "", fmt.Errorf("%s is in a world-writable directory", abs)
	}
	return abs, nil
}

// inWorkingDir reports whether abs is located inside the current working
// directory subtree, which would make it a candidate for a cwd-trojan binary.
func inWorkingDir(abs string) bool {
	wd, err := os.Getwd()
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(wd, abs)
	if err != nil {
		return false
	}
	return rel != ".." &&
		!strings.HasPrefix(rel, ".."+string(filepath.Separator)) &&
		!filepath.IsAbs(rel)
}

// bootstrap builds gomote into the sandbox and returns the resulting binary.
// The build runs in an isolated environment with module checksum verification
// left enabled. An empty Config.GomoteVersion resolves "@latest".
func bootstrap(ctx context.Context, cfg Config, log *slog.Logger) (string, Source, string, error) {
	sandbox := cfg.SandboxDir
	if sandbox == "" {
		cache, err := os.UserCacheDir()
		if err != nil {
			return "", SourceUnknown, "", fmt.Errorf("gomoteclient: cannot determine cache dir: %w", err)
		}
		sandbox = filepath.Join(cache, "gomoteclient")
	}
	if err := os.MkdirAll(sandbox, 0o700); err != nil {
		return "", SourceUnknown, "", err
	}

	bin := filepath.Join(sandbox, "bin", "gomote")
	stamp := filepath.Join(sandbox, "version.stamp")

	requested := cfg.GomoteVersion
	if requested == "" {
		requested = "latest"
		log.Warn("bootstrapping gomote@latest; build is not reproducible (set Config.GomoteVersion to pin)")
	}

	// Reuse a cached build only when an explicit version matches the stamp.
	if requested != "latest" {
		if data, err := os.ReadFile(stamp); err == nil && strings.TrimSpace(string(data)) == requested {
			if abs, verr := validateBinary(bin); verr == nil {
				log.Debug("reusing bootstrapped gomote", "path", abs, "version", requested)
				return abs, SourceBootstrap, requested, nil
			}
		}
	}

	goBin, err := exec.LookPath("go")
	if err != nil {
		return "", SourceUnknown, "", fmt.Errorf("gomoteclient: a Go toolchain is required to bootstrap gomote: %w", err)
	}

	spec := gomoteModule + "@" + requested
	args := []string{"install", spec}
	cmd := exec.CommandContext(ctx, goBin, args...)
	cmd.Dir = sandbox
	cmd.Env = bootstrapEnv(sandbox)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	log.Info("bootstrapping gomote", "spec", spec, "sandbox", sandbox)
	if err := cmd.Run(); err != nil {
		return "", SourceUnknown, "", &CommandError{
			Args:     []string{goBin, "install", spec},
			ExitCode: exitCode(err),
			Stderr:   stderr.String(),
			Err:      err,
		}
	}

	abs, err := validateBinary(bin)
	if err != nil {
		return "", SourceUnknown, "", fmt.Errorf("gomoteclient: bootstrapped binary failed validation: %w", err)
	}

	// Record the resolved module version (best effort) so a floating @latest
	// build is auditable after the fact.
	resolved := resolvedVersion(ctx, goBin, abs)
	if resolved == "" {
		resolved = requested
	}
	writeStamp(stamp, resolved)
	log.Info("bootstrapped gomote", "path", abs, "version", resolved)
	return abs, SourceBootstrap, resolved, nil
}

// bootstrapEnv returns an isolated environment for the bootstrap build. Caches
// and module storage are redirected into the sandbox, and checksum verification
// is intentionally left enabled (GONOSUMCHECK / -insecure are never set).
func bootstrapEnv(sandbox string) []string {
	keep := []string{
		"HOME", "PATH", "USER", "LOGNAME",
		"SSL_CERT_FILE", "SSL_CERT_DIR",
		"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY",
		"http_proxy", "https_proxy", "no_proxy",
		"GOPROXY", "GOSUMDB", "GOTOOLCHAIN",
	}
	env := allowlistEnv(keep)
	env = append(env,
		"GOBIN="+filepath.Join(sandbox, "bin"),
		"GOPATH="+filepath.Join(sandbox, "gopath"),
		"GOMODCACHE="+filepath.Join(sandbox, "gopath", "pkg", "mod"),
		"GOCACHE="+filepath.Join(sandbox, "gocache"),
		"GOFLAGS=-mod=mod",
		"GO111MODULE=on",
	)
	return env
}

// resolvedVersion reads the module version embedded in the built binary via
// "go version -m". It returns "" if the version cannot be determined.
func resolvedVersion(ctx context.Context, goBin, bin string) string {
	cmd := exec.CommandContext(ctx, goBin, "version", "-m", bin)
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		for i, f := range fields {
			if f == "golang.org/x/build" && i+1 < len(fields) {
				return fields[i+1]
			}
		}
	}
	return ""
}

// writeStamp atomically records the resolved version next to the binary.
func writeStamp(path, version string) {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(version+"\n"), 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, path)
}

// exitCode extracts a process exit code from an exec error, or -1.
func exitCode(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}
