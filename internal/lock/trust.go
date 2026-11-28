package lock

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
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

// TrustOption adjusts which owners ReadLockfile, ReadTrustedFile, CheckLockDir and EnsureLockDir accept.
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
	reason, err := newTrustPolicy(opts).checkDir(dir)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnsafeLockDir, err)
	}
	if reason != "" {
		return fmt.Errorf("%w: %s", ErrUnsafeLockDir, reason)
	}
	return nil
}

// checkDir returns a description of why dir is not trusted, or an empty string if it is. An error is returned
// only when dir cannot be inspected.
func (p trustPolicy) checkDir(dir string) (string, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return fmt.Sprintf("%s is not a directory", dir), nil
	}
	if reason := p.check(info); reason != "" {
		return fmt.Sprintf("%s: %s", dir, reason), nil
	}
	return "", nil
}

// openTrusted opens path read-only without following symlinks and without blocking, and checks that it is a
// regular file passing p. A non-empty reason means the file is open-able but untrusted; f is then nil. Errors from
// opening or inspecting the file are returned unwrapped, so a missing file can be tested with errors.Is and
// fs.ErrNotExist. The caller must close f.
func (p trustPolicy) openTrusted(path string) (f *os.File, reason string, err error) {
	f, err = os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Sprintf("%s is a symlink", path), nil
		}
		return nil, "", err
	}
	info, err := f.Stat()
	if err == nil {
		switch {
		case !info.Mode().IsRegular():
			reason = fmt.Sprintf("%s is not a regular file (%s)", path, info.Mode().Type())
		default:
			if r := p.check(info); r != "" {
				reason = fmt.Sprintf("%s: %s", path, r)
			}
		}
	}
	if err != nil || reason != "" {
		_ = f.Close() // Read-only descriptor; a close error cannot lose data.
		return nil, reason, err
	}
	return f, "", nil
}

// ErrUntrustedFile is returned (wrapped) by ReadTrustedFile when the file or its directory fails the trust checks.
var ErrUntrustedFile = errors.New("untrusted file")

// ErrFileTooLarge is returned (wrapped) by ReadTrustedFile when the file is larger than the permitted size.
var ErrFileTooLarge = errors.New("file too large")

// ReadTrustedFile reads a small file that controls security decisions, such as a configuration file, applying the
// same trust checks as ReadLockfile.
//
// The file is opened without following symlinks and without blocking, and its contents are returned only if it is
// a regular file owned by a trusted user (see WithTrustedOwners), is not writable by group or others, and sits in a
// directory meeting the same ownership and mode rules. Failing any of these returns an error wrapping
// ErrUntrustedFile. At most maxSize bytes are read; a larger file yields an error wrapping ErrFileTooLarge.
//
// If the file does not exist the error from opening it is returned unwrapped, so callers can test it with
// errors.Is and fs.ErrNotExist.
func ReadTrustedFile(path string, maxSize int64, opts ...TrustOption) ([]byte, error) {
	p := newTrustPolicy(opts)
	f, reason, err := p.openTrusted(path)
	if err != nil {
		return nil, err
	}
	if reason != "" {
		return nil, fmt.Errorf("%w: %s", ErrUntrustedFile, reason)
	}
	defer func() {
		_ = f.Close() // Read-only descriptor; a close error cannot lose data.
	}()

	reason, err = p.checkDir(filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("%w: directory: %v", ErrUntrustedFile, err)
	}
	if reason != "" {
		return nil, fmt.Errorf("%w: directory %s", ErrUntrustedFile, reason)
	}

	data, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if int64(len(data)) > maxSize {
		return nil, fmt.Errorf("%w: %s exceeds %d bytes", ErrFileTooLarge, path, maxSize)
	}
	return data, nil
}

// EnsureLockDir creates dir with mode 0755 if it does not exist and then verifies it with CheckLockDir.
func EnsureLockDir(dir string, opts ...TrustOption) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create lockfile directory: %w", err)
	}
	return CheckLockDir(dir, opts...)
}
