package lock

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"syscall"
)

// MaxLockfileSize is the largest lockfile ReadLockfile accepts. Larger files are treated as corrupt.
const MaxLockfileSize = 64 << 10

// ErrUntrustedLockfile is returned (wrapped) by ReadLockfile when the lockfile or its directory fails the trust
// checks: it is not a regular file, is a symlink, is owned by an unexpected user, or is writable by group or
// others. It wraps ErrCorruptLockfile, so callers that handle corrupt lockfiles handle untrusted ones the same way.
var ErrUntrustedLockfile = fmt.Errorf("untrusted lockfile: %w", ErrCorruptLockfile)

// ErrUnsafeLockDir is returned (wrapped) by CheckLockDir and EnsureLockDir when the lockfile directory is not a
// directory, is owned by an unexpected user, or is writable by group or others.
var ErrUnsafeLockDir = errors.New("unsafe lockfile directory")

// TrustOption adjusts which owners ReadLockfile, CheckLockDir and EnsureLockDir accept.
type TrustOption func(*trustPolicy)

type trustPolicy struct {
	owners []int
}

// WithTrustedOwners replaces the set of uids allowed to own the lockfile and its directory. The default is root
// and the effective uid of the current process.
func WithTrustedOwners(uids ...int) TrustOption {
	return func(p *trustPolicy) {
		p.owners = append([]int(nil), uids...)
	}
}

func newTrustPolicy(opts []TrustOption) trustPolicy {
	p := trustPolicy{owners: []int{0}}
	if euid := os.Geteuid(); euid != 0 {
		p.owners = append(p.owners, euid)
	}
	for _, opt := range opts {
		opt(&p)
	}
	return p
}

// check returns a description of why info is not trusted, or an empty string if it is.
func (p trustPolicy) check(info fs.FileInfo) string {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "cannot determine owner"
	}
	if !slices.Contains(p.owners, int(st.Uid)) {
		return fmt.Sprintf("owned by uid %d, want one of %v", st.Uid, p.owners)
	}
	if perm := info.Mode().Perm(); perm&0o022 != 0 {
		return fmt.Sprintf("mode %#o is writable by group or others", perm)
	}
	return ""
}

// CheckLockDir verifies that dir is a directory owned by a trusted user and not writable by group or others.
func CheckLockDir(dir string, opts ...TrustOption) error {
	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnsafeLockDir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: %s is not a directory", ErrUnsafeLockDir, dir)
	}
	if reason := newTrustPolicy(opts).check(info); reason != "" {
		return fmt.Errorf("%w: %s: %s", ErrUnsafeLockDir, dir, reason)
	}
	return nil
}

// EnsureLockDir creates dir with mode 0755 if it does not exist and then verifies it with CheckLockDir.
func EnsureLockDir(dir string, opts ...TrustOption) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create lockfile directory: %w", err)
	}
	return CheckLockDir(dir, opts...)
}
