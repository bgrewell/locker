// Package nss looks up users and groups through the system's name service switch (NSS), so accounts from LDAP,
// SSSD or systemd-homed are found as well as those in /etc/passwd and /etc/group.
//
// lockerd is built without cgo, where the standard library's os/user package reads only /etc/passwd and
// /etc/group. The Resolver therefore runs getent(1) and id(1), which go through NSS, without a shell, with a
// minimal environment and from the fixed system directories of safeexec.Dirs.
package nss

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"locker/internal/safeexec"
)

// DefaultTimeout bounds each lookup.
const DefaultTimeout = 5 * time.Second

// ErrNotFound is returned (wrapped) when NSS knows no such user or group.
var ErrNotFound = errors.New("not found")

// ErrIdentityMismatch is returned (wrapped) by UserName and GroupNames when a user's name does not resolve back to
// the same uid.
var ErrIdentityMismatch = errors.New("user name does not resolve back to the same uid")

// getentNotFound is the exit status getent uses when a key is not found.
const getentNotFound = 2

// Runner runs the command name with args and returns its standard output and standard error. It must not use a
// shell. A non-zero exit status is reported as an error from which the status can be read with ExitCode.
type Runner func(ctx context.Context, name string, args ...string) (stdout, stderr []byte, err error)

// Resolver resolves user IDs to names and group memberships. The zero value is not usable; create one with New. A
// Resolver is safe for concurrent use.
type Resolver struct {
	run     Runner
	timeout time.Duration
	getent  string
	id      string
}

// Option configures a Resolver.
type Option func(*Resolver)

// WithRunner sets the function used to run getent and id. A nil runner is ignored.
func WithRunner(r Runner) Option {
	return func(res *Resolver) {
		if r != nil {
			res.run = r
		}
	}
}

// WithTimeout bounds each lookup. Non-positive values are ignored.
func WithTimeout(d time.Duration) Option {
	return func(res *Resolver) {
		if d > 0 {
			res.timeout = d
		}
	}
}

// New returns a Resolver configured by opts. By default it runs getent and id with ExecRunner, which resolves
// them in safeexec.Dirs, and bounds each lookup by DefaultTimeout.
func New(opts ...Option) *Resolver {
	r := &Resolver{run: ExecRunner, timeout: DefaultTimeout, getent: "getent", id: "id"}
	for _, opt := range opts {
		if opt != nil {
			opt(r)
		}
	}
	return r
}

// ExecRunner runs a command directly, without a shell, with a minimal environment (the fixed safeexec.Path and
// LC_ALL=C). A name without a slash is resolved to an absolute path in safeexec.Dirs, never through the daemon's
// own PATH.
func ExecRunner(ctx context.Context, name string, args ...string) (stdout, stderr []byte, err error) {
	path, err := safeexec.Lookup(name)
	if err != nil {
		return nil, nil, err
	}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = []string{"PATH=" + safeexec.Path, "LC_ALL=C"}
	var out, errOut bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	cmd.WaitDelay = time.Second
	err = cmd.Run()
	return out.Bytes(), errOut.Bytes(), err
}

// ExitCode returns the exit status carried by err, or -1 if err does not carry one.
func ExitCode(err error) int {
	var ee interface{ ExitCode() int }
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

// UserName returns the name of the user with ID uid. It returns an error wrapping ErrNotFound when NSS knows no
// such user.
//
// The name is then looked up again and must resolve back to uid; otherwise an error wrapping
// ErrIdentityMismatch is returned. This keeps a name that NSS maps to another account (duplicate entries across
// sources, or a numeric-looking name) from being recorded as a lock holder or passed to id(1).
func (r *Resolver) UserName(ctx context.Context, uid uint32) (string, error) {
	key := strconv.FormatUint(uint64(uid), 10)
	fields, err := r.getentEntry(ctx, "passwd", key)
	if err != nil {
		return "", err
	}
	if len(fields) < 3 || fields[0] == "" || fields[2] != key {
		return "", fmt.Errorf("getent passwd %s: unexpected entry", key)
	}
	name := fields[0]
	if !validName(name) {
		return "", fmt.Errorf("%w: uid %d has the unusable name %q", ErrIdentityMismatch, uid, name)
	}
	back, err := r.getentEntry(ctx, "passwd", name)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return "", fmt.Errorf("%w: uid %d is named %q, but that name does not resolve", ErrIdentityMismatch, uid, name)
		}
		return "", err
	}
	if len(back) < 3 || back[0] != name || back[2] != key {
		got := "?"
		if len(back) >= 3 {
			got = back[2]
		}
		return "", fmt.Errorf("%w: uid %d is named %q, but that name resolves to uid %s", ErrIdentityMismatch, uid, name, got)
	}
	return name, nil
}

// GroupID returns the ID of the group named name. It returns an error wrapping ErrNotFound when NSS knows no such
// group.
func (r *Resolver) GroupID(ctx context.Context, name string) (uint32, error) {
	if !validName(name) {
		return 0, fmt.Errorf("invalid group name %q", name)
	}
	fields, err := r.getentEntry(ctx, "group", name)
	if err != nil {
		return 0, err
	}
	if len(fields) < 3 || fields[0] != name {
		return 0, fmt.Errorf("getent group %s: unexpected entry", name)
	}
	gid, err := strconv.ParseUint(fields[2], 10, 32)
	if err != nil {
		return 0, fmt.Errorf("getent group %s: invalid gid %q", name, fields[2])
	}
	return uint32(gid), nil
}

// GroupNames returns the names of every group the user with ID uid belongs to, including the primary group, as
// id(1) reports them.
func (r *Resolver) GroupNames(ctx context.Context, uid uint32) ([]string, error) {
	name, err := r.UserName(ctx, uid)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	stdout, stderr, err := r.run(ctx, r.id, "-Gn", "--", name)
	if err != nil {
		return nil, commandError("id -Gn "+name, err, stderr)
	}
	groups := strings.Fields(string(stdout))
	if len(groups) == 0 {
		return nil, fmt.Errorf("id -Gn %s: no groups reported", name)
	}
	return groups, nil
}

// getentEntry runs "getent <db> -- <key>" and returns the colon-separated fields of the single entry printed.
func (r *Resolver) getentEntry(ctx context.Context, db, key string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	stdout, stderr, err := r.run(ctx, r.getent, db, "--", key)
	if err != nil {
		if ExitCode(err) == getentNotFound {
			return nil, fmt.Errorf("%s %s: %w", db, key, ErrNotFound)
		}
		return nil, commandError("getent "+db+" "+key, err, stderr)
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(stdout)), "\n")
	if line == "" {
		return nil, fmt.Errorf("%s %s: %w", db, key, ErrNotFound)
	}
	return strings.Split(line, ":"), nil
}

// commandError describes a failed command, including its standard error when there is any.
func commandError(what string, err error, stderr []byte) error {
	if msg := strings.TrimSpace(string(stderr)); msg != "" {
		return fmt.Errorf("%s: %w: %s", what, err, msg)
	}
	return fmt.Errorf("%s: %w", what, err)
}

// validName reports whether name can be passed to getent or id as a user or group name: not empty, not starting
// with a dash and free of separators and control characters.
func validName(name string) bool {
	if name == "" || strings.HasPrefix(name, "-") || len(name) > 256 {
		return false
	}
	for _, c := range name {
		if c <= ' ' || c == ':' || c == '/' || c == 0x7f {
			return false
		}
	}
	return true
}
