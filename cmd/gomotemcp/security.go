// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// Boundary validation. The gomote client never invokes a shell and passes each
// argument as a separate token, so there is no shell-metacharacter injection
// surface. These checks add defense in depth at the LLM boundary: they keep
// untrusted input from being interpreted as flags, smuggling control characters
// across the line-delimited protocol, traversing the filesystem, or exhausting
// resources.

const (
	maxTokenLen = 4096
	maxArgs     = 256
	maxIDLen    = 256
)

var (
	// instanceIDRe and builderRe mirror the gomote client's own accepted forms
	// (e.g. user-gotip-linux-amd64-0, gotip-linux-amd64_c2s16-perf_vs_release).
	instanceIDRe = regexp.MustCompile(`^[A-Za-z0-9][\w.-]*$`)
	builderRe    = regexp.MustCompile(`^[A-Za-z0-9][\w.-]*$`)
)

func validateInstanceID(id string) error {
	if id == "" || len(id) > maxIDLen || !instanceIDRe.MatchString(id) {
		return errors.New("invalid instance_id")
	}
	return nil
}

func validateBuilderType(bt string, allow []string) error {
	if bt == "" || len(bt) > maxIDLen || !builderRe.MatchString(bt) {
		return errors.New("invalid builder_type")
	}
	if len(allow) > 0 && !slices.Contains(allow, bt) {
		return fmt.Errorf("builder_type %q is not permitted by this server", bt)
	}
	return nil
}

// validateToken rejects oversized values and control characters that could
// break argument tokenization or inject extra JSON-RPC lines.
func validateToken(tok string) error {
	if len(tok) > maxTokenLen {
		return errors.New("argument too long")
	}
	if strings.ContainsAny(tok, "\x00\n\r") {
		return errors.New("argument contains control characters")
	}
	return nil
}

func validateCommand(command string, args []string) error {
	if command == "" {
		return errors.New("command is required")
	}
	if err := validateToken(command); err != nil {
		return err
	}
	if len(args) > maxArgs {
		return errors.New("too many arguments")
	}
	for _, a := range args {
		if err := validateToken(a); err != nil {
			return err
		}
	}
	return nil
}

// validatePathArg validates a remote path or package operand. In addition to
// the token checks it rejects a leading '-', so the agent cannot smuggle a flag
// into a positional slot of the underlying gomote command.
func validatePathArg(p string) error {
	if p == "" {
		return errors.New("empty path")
	}
	if err := validateToken(p); err != nil {
		return err
	}
	if strings.HasPrefix(p, "-") {
		return fmt.Errorf("path %q must not begin with '-'", p)
	}
	return nil
}

// confinePath resolves a caller-supplied relative path against base and
// guarantees the result stays within base, defeating path traversal via "..",
// absolute paths, or embedded control characters from LLM input.
func confinePath(base, rel string) (string, error) {
	if rel == "" {
		return "", errors.New("path is required")
	}
	if strings.ContainsAny(rel, "\x00\n\r") {
		return "", errors.New("path contains control characters")
	}
	if filepath.IsAbs(rel) {
		return "", errors.New("path must be relative to the permitted directory")
	}
	// Join cleans the path; then confirm it did not climb out of base via "..".
	dest := filepath.Join(base, rel)
	within, err := filepath.Rel(base, dest)
	if err != nil || within == ".." || strings.HasPrefix(within, ".."+string(filepath.Separator)) {
		return "", errors.New("path escapes the permitted directory")
	}
	return dest, nil
}
