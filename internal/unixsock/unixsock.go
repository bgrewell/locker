// Package unixsock creates the unix socket lockerd listens on, with ownership and permissions that decide who may
// connect.
package unixsock

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// DefaultMode is the permission mode of the socket when no group is set: only its owner may connect.
const DefaultMode fs.FileMode = 0o600

// GroupMode is the permission mode of the socket when a group is set: its owner and the group may connect.
const GroupMode fs.FileMode = 0o660

// DirMode is the permission mode of the socket's directory when Listen has to create it.
const DirMode fs.FileMode = 0o755

// ErrNotSocket is returned (wrapped) by RemoveStale and Listen when something other than a socket is in the way.
var ErrNotSocket = errors.New("not a socket")

// ErrInUse is returned (wrapped) by RemoveStale and Listen when another process is still listening on the socket.
var ErrInUse = errors.New("socket is in use by another process")

// ErrUntrustedDir is returned (wrapped) by Listen when the socket's directory could let others replace the socket.
var ErrUntrustedDir = errors.New("untrusted socket directory")

// options holds the settings of Listen.
type options struct {
	gid       int
	dirOwners []int
	chown     func(path string, uid, gid int) error
}

// Option configures Listen.
type Option func(*options)

// WithGroup makes the socket owned by group gid with mode GroupMode. Without it the socket keeps the caller's
// group and has mode DefaultMode. A negative gid is ignored.
func WithGroup(gid int) Option {
	return func(o *options) {
		if gid >= 0 {
			o.gid = gid
		}
	}
}

// WithDirOwners replaces the set of uids allowed to own the socket's directory. The default is root and the
// effective uid of the process.
func WithDirOwners(uids ...int) Option {
	return func(o *options) {
		o.dirOwners = append([]int(nil), uids...)
	}
}

// withChown replaces the function used to change the socket's group. It lets tests observe the call.
func withChown(f func(path string, uid, gid int) error) Option {
	return func(o *options) {
		if f != nil {
			o.chown = f
		}
	}
}

// Listen listens on a unix socket at path, which must be absolute.
//
// The socket's directory is created with DirMode if it does not exist. It must be a real directory (not a
// symlink) owned by a trusted uid (see WithDirOwners) and not writable by group or others, so that no one else can
// remove or replace the socket. A stale socket left at path by an earlier run is removed; anything else at path
// is refused with ErrNotSocket.
//
// The socket is created with the process umask temporarily set to 0177, so it is never reachable by anyone but its
// owner, even for a moment. It is then given mode GroupMode and the group set by WithGroup, or kept at
// DefaultMode. Setting the umask affects the whole process, so Listen should be called during start-up, before
// other goroutines create files. Closing the listener removes the socket.
func Listen(path string, opts ...Option) (net.Listener, error) {
	o := options{gid: -1, dirOwners: []int{0, os.Geteuid()}, chown: os.Lchown}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, fmt.Errorf("socket path %q must be a clean absolute path", path)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, DirMode); err != nil {
		return nil, fmt.Errorf("create socket directory: %w", err)
	}
	if err := checkDir(dir, o.dirOwners); err != nil {
		return nil, err
	}
	if err := RemoveStale(path); err != nil {
		return nil, err
	}

	lis, err := listenPrivate(path)
	if err != nil {
		return nil, err
	}
	mode := DefaultMode
	if o.gid >= 0 {
		if err := o.chown(path, -1, o.gid); err != nil {
			_ = lis.Close() // The listener was never used; the chown error is what matters.
			return nil, fmt.Errorf("set socket group: %w", err)
		}
		mode = GroupMode
	}
	if err := os.Chmod(path, mode); err != nil {
		_ = lis.Close() // The listener was never used; the chmod error is what matters.
		return nil, fmt.Errorf("set socket mode: %w", err)
	}
	return lis, nil
}

// SetGroup gives the socket at path to group gid and sets mode GroupMode, for a socket created without a group
// because the group could not be looked up at the time. Anything other than a socket at path is refused with
// ErrNotSocket.
func SetGroup(path string, gid int) error {
	if gid < 0 {
		return fmt.Errorf("invalid gid %d", gid)
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if fi.Mode().Type() != fs.ModeSocket {
		return fmt.Errorf("%w: %s is a %s", ErrNotSocket, path, typeName(fi.Mode()))
	}
	if err := os.Lchown(path, -1, gid); err != nil {
		return fmt.Errorf("set socket group: %w", err)
	}
	if err := os.Chmod(path, GroupMode); err != nil {
		return fmt.Errorf("set socket mode: %w", err)
	}
	return nil
}

// listenPrivate binds the socket at path with a umask that leaves it accessible to its owner only.
func listenPrivate(path string) (net.Listener, error) {
	old := unix.Umask(0o177)
	lis, err := net.Listen("unix", path)
	unix.Umask(old)
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", path, err)
	}
	return lis, nil
}

// RemoveStale removes the socket at path left behind by an earlier run. Nothing at path is not an error. A socket
// that still accepts connections belongs to a running server and is reported with ErrInUse. Anything other than a
// socket (a regular file, a directory, a symlink) is left alone and reported with an error wrapping ErrNotSocket,
// because removing it could destroy data or follow a link planted by someone else.
func RemoveStale(path string) error {
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect %s: %w", path, err)
	}
	if fi.Mode().Type() != fs.ModeSocket {
		return fmt.Errorf("%w: %s is a %s; remove it or choose another socket_path", ErrNotSocket, path, typeName(fi.Mode()))
	}
	if conn, err := net.DialTimeout("unix", path, time.Second); err == nil {
		_ = conn.Close() // The probe connection carried no data.
		return fmt.Errorf("%w: %s", ErrInUse, path)
	} else if !errors.Is(err, syscall.ECONNREFUSED) {
		return fmt.Errorf("probe existing socket %s: %w", path, err)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove stale socket %s: %w", path, err)
	}
	return nil
}

// checkDir verifies that dir is a directory owned by one of owners and not writable by group or others.
func checkDir(dir string, owners []int) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("inspect socket directory: %w", err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("%w: %s is not a directory", ErrUntrustedDir, dir)
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%w: %s is writable by group or others (mode %04o)", ErrUntrustedDir, dir, fi.Mode().Perm())
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%w: cannot read the owner of %s", ErrUntrustedDir, dir)
	}
	if !slices.Contains(owners, int(st.Uid)) {
		return fmt.Errorf("%w: %s is owned by uid %d", ErrUntrustedDir, dir, st.Uid)
	}
	return nil
}

// typeName names the file type in mode for error messages.
func typeName(mode fs.FileMode) string {
	switch {
	case mode.IsRegular():
		return "regular file"
	case mode.IsDir():
		return "directory"
	case mode&fs.ModeSymlink != 0:
		return "symlink"
	case mode&fs.ModeNamedPipe != 0:
		return "named pipe"
	case mode&fs.ModeDevice != 0:
		return "device"
	default:
		return "non-socket file"
	}
}
