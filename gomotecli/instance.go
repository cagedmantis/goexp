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
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

var (
	// builderRe matches gomote builder type names, e.g. gotip-linux-amd64 or
	// gotip-linux-amd64_c2s16-perf_vs_release.
	builderRe = regexp.MustCompile(`^[A-Za-z0-9][\w.-]*$`)
	// instanceRe matches gomote instance names, e.g. user-gotip-linux-amd64-0.
	instanceRe = regexp.MustCompile(`^[A-Za-z0-9][\w.-]*$`)
	// envKeyRe matches valid environment-variable keys.
	envKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// BuilderType is a gomote builder (host) type such as "gotip-linux-amd64". The
// authoritative set is dynamic and version-dependent; discover it at runtime
// with [Client.BuilderTypes] (which runs "gomote create -list") rather than
// hard-coding names. The named type exists to keep builder identifiers from
// being confused with arbitrary strings at call sites and to centralize
// validation.
type BuilderType string

// Validate reports whether b is syntactically a valid builder type. It checks
// shape only; it does not confirm the type exists on the coordinator.
func (b BuilderType) Validate() error {
	if !builderRe.MatchString(string(b)) {
		return fmt.Errorf("gomoteclient: invalid builder type %q", string(b))
	}
	return nil
}

// String returns the builder type as a string.
func (b BuilderType) String() string { return string(b) }

// EnvVar is a typed environment assignment passed via gomote's -e flag.
type EnvVar struct {
	Key   string
	Value string
}

// String renders the variable as KEY=VALUE.
func (e EnvVar) String() string { return e.Key + "=" + e.Value }

func (e EnvVar) validate() error {
	if !envKeyRe.MatchString(e.Key) {
		return fmt.Errorf("gomoteclient: invalid environment key %q", e.Key)
	}
	if strings.ContainsAny(e.Value, "\x00\n") {
		return fmt.Errorf("gomoteclient: environment value for %q contains an illegal character", e.Key)
	}
	return nil
}

// Instance is a handle to a single created gomote buildlet. It is safe for
// concurrent use; its methods are stateless apart from the shared Client.
type Instance struct {
	id      string
	builder BuilderType
	client  *Client
}

// ID returns the gomote instance name.
func (in *Instance) ID() string { return in.id }

// BuilderType returns the builder type the instance was created from. It is the
// zero value for instances obtained via [Client.Instance].
func (in *Instance) BuilderType() BuilderType { return in.builder }

// InstanceInfo describes an instance reported by Client.List.
type InstanceInfo struct {
	ID  string
	Raw string // the full, unparsed line as printed by gomote list
}

// CreateOptions configures Client.Create.
type CreateOptions struct {
	// BuilderType is the gomote builder type, e.g. "gotip-linux-amd64". Required.
	BuilderType BuilderType
	// SetUpEnv are environment variables applied to the new instance via -e.
	SetUpEnv []EnvVar
	// Setup requests that gomote push GOROOT and build the Go toolchain on the
	// new instance (the -setup flag). It is off by default.
	Setup bool
	// RetrySafe permits transparent retries of Create. It is off by default
	// because a retried create can leak buildlets; enable it only when the
	// caller cleans up orphans.
	RetrySafe bool
}

// Create provisions a new buildlet and returns a handle to it. Create is not
// retried by default (see CreateOptions.RetrySafe).
func (c *Client) Create(ctx context.Context, opt CreateOptions) (*Instance, error) {
	if err := opt.BuilderType.Validate(); err != nil {
		return nil, err
	}
	args := []string{"create"}
	if opt.Setup {
		args = append(args, "-setup")
	}
	for _, e := range opt.SetUpEnv {
		if err := e.validate(); err != nil {
			return nil, err
		}
		args = append(args, "-e", e.String())
	}
	args = append(args, string(opt.BuilderType))

	res, err := c.execRetry(ctx, opt.RetrySafe, args)
	if err != nil {
		return nil, err
	}
	id, err := parseInstanceID(res.Stdout, string(opt.BuilderType))
	if err != nil {
		return nil, err
	}
	in := &Instance{id: id, builder: opt.BuilderType, client: c}
	c.track(id, string(opt.BuilderType))
	return in, nil
}

// BuilderTypes returns the builder types the coordinator currently offers, by
// running "gomote create -list". The result is authoritative for the connected
// server and should be preferred over hard-coded names.
func (c *Client) BuilderTypes(ctx context.Context) ([]BuilderType, error) {
	res, err := c.execRetry(ctx, true, []string{"create", "-list"})
	if err != nil {
		return nil, err
	}
	var out []BuilderType
	sc := bufio.NewScanner(bytes.NewReader(res.Stdout))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || !builderRe.MatchString(line) {
			continue
		}
		out = append(out, BuilderType(line))
	}
	return out, nil
}

// Instance returns a handle to an existing buildlet by ID without contacting
// the coordinator. The ID is validated for format only; operations on it fail
// if the buildlet does not actually exist.
func (c *Client) Instance(id string) (*Instance, error) {
	if !instanceRe.MatchString(id) {
		return nil, fmt.Errorf("gomoteclient: invalid instance ID %q", id)
	}
	return &Instance{id: id, client: c}, nil
}

// List returns the buildlets currently associated with the gomote credentials.
func (c *Client) List(ctx context.Context) ([]InstanceInfo, error) {
	res, err := c.execRetry(ctx, true, []string{"list"})
	if err != nil {
		return nil, err
	}
	var out []InstanceInfo
	sc := bufio.NewScanner(bytes.NewReader(res.Stdout))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		id := strings.Fields(line)[0]
		if !instanceRe.MatchString(id) {
			continue
		}
		out = append(out, InstanceInfo{ID: id, Raw: line})
	}
	return out, nil
}

// RunOptions configures Instance.Run.
type RunOptions struct {
	// Dir is the working directory on the instance (-dir).
	Dir string
	// Path sets the remote PATH (-path); elements are joined with ",". The
	// gomote tokens $PATH and $WORKDIR are passed through verbatim, and the
	// special element "EMPTY" runs with no $PATH at all.
	Path []string
	// Env are environment variables for the command (-e).
	Env []EnvVar
	// System runs the command in the system context rather than the work
	// directory (-system). gomote also implies this when Command is absolute.
	System bool
	// Debug requests debug information about the command before it runs (-debug).
	Debug bool
	// Firewall enables the outbound firewall for the instance lifetime (-firewall).
	Firewall bool
	// BuilderEnv selects an alternate builder to emulate; it must share the same
	// underlying host type (-builderenv).
	BuilderEnv string
	// Until reruns the command until its output matches this regexp (-until).
	// Bound it with the context to avoid running forever.
	Until string
	// Command is the remote program to execute. Required.
	Command string
	// Args are the remote program's arguments. They may begin with "-".
	Args []string
}

// Run executes a command on the instance and returns its captured output. Run
// is retried only on transient infrastructure errors, never on a non-zero exit
// from the remote command itself.
func (in *Instance) Run(ctx context.Context, opt RunOptions) (RunResult, error) {
	if opt.Command == "" {
		return RunResult{}, fmt.Errorf("gomoteclient: RunOptions.Command is required")
	}
	args := []string{"run"}
	if opt.System {
		args = append(args, "-system")
	}
	if opt.Debug {
		args = append(args, "-debug")
	}
	if opt.Firewall {
		args = append(args, "-firewall")
	}
	if opt.Dir != "" {
		if err := validatePositional(opt.Dir); err != nil {
			return RunResult{}, err
		}
		args = append(args, "-dir", opt.Dir)
	}
	if len(opt.Path) > 0 {
		// gomote's -path is a comma-separated list (not colon-separated).
		args = append(args, "-path", strings.Join(opt.Path, ","))
	}
	if opt.BuilderEnv != "" {
		if err := validateFlagValue(opt.BuilderEnv); err != nil {
			return RunResult{}, err
		}
		args = append(args, "-builderenv", opt.BuilderEnv)
	}
	if opt.Until != "" {
		if err := validateFlagValue(opt.Until); err != nil {
			return RunResult{}, err
		}
		args = append(args, "-until", opt.Until)
	}
	for _, e := range opt.Env {
		if err := e.validate(); err != nil {
			return RunResult{}, err
		}
		args = append(args, "-e", e.String())
	}
	args = append(args, in.id, opt.Command)
	args = append(args, opt.Args...)
	return in.client.execRetry(ctx, true, args)
}

// PutTarOptions configures Instance.PutTar.
type PutTarOptions struct {
	// Dir is the destination directory on the instance (-dir).
	Dir string
	// File is the local .tar.gz archive to upload. Required.
	File string
}

// PutTar uploads and extracts a tar archive onto the instance.
func (in *Instance) PutTar(ctx context.Context, opt PutTarOptions) error {
	if opt.File == "" {
		return fmt.Errorf("gomoteclient: PutTarOptions.File is required")
	}
	if err := validatePositional(opt.File); err != nil {
		return err
	}
	args := []string{"puttar"}
	if opt.Dir != "" {
		if err := validatePositional(opt.Dir); err != nil {
			return err
		}
		args = append(args, "-dir", opt.Dir)
	}
	args = append(args, in.id, opt.File)
	_, err := in.client.execRetry(ctx, true, args)
	return err
}

// PutBootstrap places the bootstrap toolchain on the instance (gomote
// putbootstrap), a prerequisite for building Go from source on some hosts.
func (in *Instance) PutBootstrap(ctx context.Context) error {
	_, err := in.client.execRetry(ctx, true, []string{"putbootstrap", in.id})
	return err
}

// PutOptions configures Instance.Put.
type PutOptions struct {
	// Source is the local file to upload. Required.
	Source string
	// Dest is the destination path on the instance. Optional.
	Dest string
	// Mode optionally sets the destination Unix file mode (-mode). When zero,
	// gomote defaults to the source file's mode.
	Mode os.FileMode
}

// Put uploads a single file to the instance.
func (in *Instance) Put(ctx context.Context, opt PutOptions) error {
	if opt.Source == "" {
		return fmt.Errorf("gomoteclient: PutOptions.Source is required")
	}
	if err := validatePositional(opt.Source); err != nil {
		return err
	}
	args := []string{"put"}
	if opt.Mode != 0 {
		args = append(args, "-mode", "0"+strconv.FormatUint(uint64(opt.Mode.Perm()), 8))
	}
	args = append(args, in.id, opt.Source)
	if opt.Dest != "" {
		if err := validatePositional(opt.Dest); err != nil {
			return err
		}
		args = append(args, opt.Dest)
	}
	_, err := in.client.execRetry(ctx, true, args)
	return err
}

// GetOptions configures Instance.Get.
type GetOptions struct {
	// Dir is the remote directory to archive (-dir). Optional.
	Dir string
	// Output is the local path to write the downloaded .tar.gz to. Required.
	Output string
}

// Get downloads files from the instance as a tar archive (gomote gettar) and
// writes them to GetOptions.Output.
//
// gomote gettar writes "<instance>.tar.gz" into its working directory rather
// than to stdout, so Get runs it inside a private temporary directory and then
// moves the result to Output. This keeps the download off the caller's working
// directory and out of any retry-duplicated state.
func (in *Instance) Get(ctx context.Context, opt GetOptions) error {
	if opt.Output == "" {
		return fmt.Errorf("gomoteclient: GetOptions.Output is required")
	}
	tmp, err := os.MkdirTemp("", "gomoteclient-gettar-")
	if err != nil {
		return fmt.Errorf("gomoteclient: gettar: %w", err)
	}
	defer os.RemoveAll(tmp)

	args := []string{"gettar"}
	if opt.Dir != "" {
		if err := validatePositional(opt.Dir); err != nil {
			return err
		}
		args = append(args, "-dir", opt.Dir)
	}
	args = append(args, in.id)
	if _, err := in.client.execRetryIn(ctx, true, tmp, args); err != nil {
		return err
	}

	produced := filepath.Join(tmp, in.id+".tar.gz")
	if err := moveFile(produced, opt.Output); err != nil {
		return fmt.Errorf("gomoteclient: gettar: %w", err)
	}
	return nil
}

// LsOptions configures Instance.Ls.
type LsOptions struct {
	// Dir is the remote directory to list, relative to the work dir. Optional.
	Dir string
	// Recursive lists directories recursively (-R).
	Recursive bool
	// Digest requests file digests (-d).
	Digest bool
	// Skip is a list of relative directories to skip (-skip), joined with ",".
	Skip []string
}

// Ls lists the contents of a directory on the instance (gomote ls) and returns
// the non-empty output lines.
func (in *Instance) Ls(ctx context.Context, opt LsOptions) ([]string, error) {
	args := []string{"ls"}
	if opt.Recursive {
		args = append(args, "-R")
	}
	if opt.Digest {
		args = append(args, "-d")
	}
	if len(opt.Skip) > 0 {
		for _, s := range opt.Skip {
			if err := validateFlagValue(s); err != nil {
				return nil, err
			}
		}
		args = append(args, "-skip", strings.Join(opt.Skip, ","))
	}
	args = append(args, in.id)
	if opt.Dir != "" {
		if err := validatePositional(opt.Dir); err != nil {
			return nil, err
		}
		args = append(args, opt.Dir)
	}
	res, err := in.client.execRetry(ctx, true, args)
	if err != nil {
		return nil, err
	}
	var out []string
	sc := bufio.NewScanner(bytes.NewReader(res.Stdout))
	for sc.Scan() {
		if line := strings.TrimRight(sc.Text(), "\r"); line != "" {
			out = append(out, line)
		}
	}
	return out, nil
}

// Remove deletes files or directories on the instance (gomote rm). Pass "." to
// delete everything in the work directory. At least one path is required.
func (in *Instance) Remove(ctx context.Context, paths ...string) error {
	if len(paths) == 0 {
		return fmt.Errorf("gomoteclient: Remove requires at least one path")
	}
	args := []string{"rm", in.id}
	for _, p := range paths {
		if err := validatePositional(p); err != nil {
			return err
		}
		args = append(args, p)
	}
	_, err := in.client.execRetry(ctx, true, args)
	return err
}

// Ping reports whether the instance is alive and reachable (gomote ping). A nil
// return means healthy; a missing instance reports errors.Is(err,
// ErrInstanceNotFound).
func (in *Instance) Ping(ctx context.Context) error {
	_, err := in.client.execRetry(ctx, true, []string{"ping", in.id})
	return err
}

// Push synchronizes the instance's Go checkout (gomote push).
func (in *Instance) Push(ctx context.Context) error {
	_, err := in.client.execRetry(ctx, true, []string{"push", in.id})
	return err
}

// Destroy tears down the instance. It is idempotent: an already-gone instance
// is treated as success.
func (in *Instance) Destroy(ctx context.Context) error {
	_, err := in.client.execRetry(ctx, true, []string{"destroy", in.id})
	if err != nil {
		if errors.Is(err, ErrInstanceNotFound) {
			in.client.untrack(in.id)
			return nil
		}
		return err
	}
	in.client.untrack(in.id)
	return nil
}

// validatePositional rejects values that could be misread as flags or that
// contain control characters, guarding against argument injection.
func validatePositional(s string) error {
	if strings.HasPrefix(s, "-") {
		return fmt.Errorf("gomoteclient: argument %q must not begin with '-'", s)
	}
	if strings.ContainsAny(s, "\x00\n") {
		return fmt.Errorf("gomoteclient: argument %q contains an illegal character", s)
	}
	return nil
}

// validateFlagValue rejects control characters in a value that becomes a flag
// argument. Unlike validatePositional it permits a leading '-', because the
// value is passed as a separate argv element after its flag and is never parsed
// as a flag itself.
func validateFlagValue(s string) error {
	if strings.ContainsAny(s, "\x00\n") {
		return fmt.Errorf("gomoteclient: value %q contains an illegal character", s)
	}
	return nil
}

// moveFile relocates src to dst. It first tries an atomic os.Rename, then falls
// back to a streaming copy when rename fails (most commonly because src and dst
// live on different filesystems, e.g. $TMPDIR and the destination volume).
func moveFile(src, dst string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// parseInstanceID extracts the created instance name from gomote create output.
// It returns the last line that both validates as an instance name and contains
// the builder type, tolerating interleaved status output.
func parseInstanceID(out []byte, builder string) (string, error) {
	sc := bufio.NewScanner(bytes.NewReader(out))
	var found string
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || !instanceRe.MatchString(line) || !strings.Contains(line, builder) {
			continue
		}
		found = line
	}
	if found == "" {
		return "", fmt.Errorf("gomoteclient: could not parse instance ID from create output")
	}
	return found, nil
}

// isUnknownInstance reports whether stderr indicates the instance no longer
// exists, which Destroy treats as success.
func isUnknownInstance(res RunResult) bool {
	s := strings.ToLower(string(res.Stderr))
	return strings.Contains(s, "no such") ||
		strings.Contains(s, "unknown") ||
		strings.Contains(s, "not found") ||
		strings.Contains(s, "expired")
}
