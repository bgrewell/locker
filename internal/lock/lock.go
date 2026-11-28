// Package lock reads, writes and removes the lockfile shared by lockerd and the PAM module.
package lock

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// LockStatus describes whether the system is currently locked.
type LockStatus int

const (
	// StatusUnknown indicates that the lock state could not be determined.
	StatusUnknown LockStatus = iota
	// StatusLocked indicates that the system is locked.
	StatusLocked
	// StatusUnlocked indicates that the system is not locked.
	StatusUnlocked
)

// ErrCorruptLockfile is returned (wrapped) by ReadLockfile when the lockfile exists but cannot be parsed.
var ErrCorruptLockfile = errors.New("corrupt lockfile")

// ErrNoLockfile is returned by RemoveLockfile when there is no lockfile to remove.
var ErrNoLockfile = errors.New("system is not locked")

// LockFile is the lock held on the system, as stored in the lockfile. lockerd writes it and the PAM module reads
// it at every login. It is stored as JSON; the field names below are part of the on-disk format.
type LockFile struct {
	// User is the name of the lock holder.
	User string `json:"user" yaml:"user"`
	// UID is the user ID of the lock holder.
	UID int `json:"uid" yaml:"uid"`
	// Reason is the free-text reason for the lock shown to refused users, or empty.
	Reason string `json:"reason,omitempty" yaml:"reason,omitempty"`
	// Email is the holder's contact address shown to refused users, or empty.
	Email string `json:"email,omitempty" yaml:"email,omitempty"`
	// Session is the logind session ID of the holder's login session, or empty if none was found.
	Session string `json:"session,omitempty" yaml:"session,omitempty"`
	// TTY is the holder's terminal relative to /dev, such as "pts/3", or empty.
	TTY string `json:"tty,omitempty" yaml:"tty,omitempty"`
	// UnlockTime is when the lock is released automatically, or the zero time for no time limit.
	UnlockTime time.Time `json:"unlock_time,omitempty" yaml:"unlock_time,omitempty"`
	// UnlockOnExit reports whether the lock is released when Session ends.
	UnlockOnExit bool `json:"unlock_on_exit" yaml:"unlock_on_exit"`
	// UnlockOnIdle is how long Session may be idle before the lock is released, or zero to disable it. It is
	// stored as a number of nanoseconds.
	UnlockOnIdle time.Duration `json:"unlock_on_idle,omitempty" yaml:"unlock_on_idle,omitempty"`
	// AllowedUsers may log in while the lock is held, in addition to the holder and the bypass users.
	AllowedUsers []string `json:"allowed_users,omitempty" yaml:"allowed_users,omitempty"`
	// AllowedGroups lists groups whose members may log in while the lock is held.
	AllowedGroups []string `json:"allowed_groups,omitempty" yaml:"allowed_groups,omitempty"`
	// LockedAt is when the lock was taken. It is zero in lockfiles written before it was recorded.
	LockedAt time.Time `json:"locked_at,omitempty" yaml:"locked_at,omitempty"`
	// BootID identifies the boot during which the lock was taken (see ReadBootID). logind session IDs restart at
	// every boot, so a session recorded during another boot is never the same session. It is empty in lockfiles
	// written before it was recorded.
	BootID string `json:"boot_id,omitempty" yaml:"boot_id,omitempty"`
}

// BootIDPath is the kernel file holding the random ID of the current boot.
const BootIDPath = "/proc/sys/kernel/random/boot_id"

// BootIDSource returns the ID of the current boot.
type BootIDSource func() (string, error)

// ReadBootID returns the ID of the current boot from BootIDPath.
func ReadBootID() (string, error) {
	data, err := os.ReadFile(BootIDPath)
	if err != nil {
		return "", fmt.Errorf("read boot id: %w", err)
	}
	id := strings.TrimSpace(string(data))
	if id == "" {
		return "", errors.New("read boot id: empty")
	}
	return id, nil
}

// ReadLockfile reads a lockfile from disk and parses it into a LockFile struct.
//
// The lockfile lives in a location other users may be able to reach, so it is opened without following symlinks
// and without blocking (a FIFO cannot stall the caller), and it is only trusted if it is a regular file owned by
// root or the current effective uid (see WithTrustedOwners), is not writable by group or others, and sits in a
// directory that passes CheckLockDir. Failing any of these returns an error wrapping ErrUntrustedLockfile. At most
// MaxLockfileSize bytes are read; a larger file is corrupt. Because of this, a call never blocks on the file and
// does a bounded amount of I/O.
//
// If the file does not exist the error from opening it is returned unwrapped, so callers can test it with
// os.IsNotExist. If the file exists but cannot be decoded, the returned error wraps ErrCorruptLockfile.
func ReadLockfile(path string, opts ...TrustOption) (*LockFile, error) {
	f, reason, err := newTrustPolicy(opts).openTrusted(path)
	if err != nil {
		return nil, err
	}
	if reason != "" {
		return nil, fmt.Errorf("%w: %s", ErrUntrustedLockfile, reason)
	}
	defer func() {
		_ = f.Close() // Read-only descriptor; a close error cannot lose data.
	}()

	if err := CheckLockDir(filepath.Dir(path), opts...); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUntrustedLockfile, err)
	}

	data, err := io.ReadAll(io.LimitReader(f, MaxLockfileSize+1))
	if err != nil {
		return nil, fmt.Errorf("read lockfile: %w", err)
	}
	if len(data) > MaxLockfileSize {
		return nil, fmt.Errorf("%w: %s exceeds %d bytes", ErrCorruptLockfile, path, MaxLockfileSize)
	}

	lockfile := &LockFile{}
	if err := json.Unmarshal(data, lockfile); err != nil {
		return nil, fmt.Errorf("%w: %s: %v", ErrCorruptLockfile, path, err)
	}

	return lockfile, nil
}

// WriteLockfile atomically writes the lockfile to path.
//
// The data is written to a temporary file in the same directory, synced, closed and then renamed over path, so a
// concurrent reader (such as the PAM module) sees either the previous lockfile or the complete new one, never a
// partially written file. The resulting file has mode 0644.
func (lf LockFile) WriteLockfile(path string) (err error) {
	data, err := json.MarshalIndent(lf, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal lockfile: %w", err)
	}

	dir, base := filepath.Split(path)
	if dir == "" {
		dir = "."
	}
	tmp, err := os.CreateTemp(dir, "."+base+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temporary lockfile: %w", err)
	}
	tmpName := tmp.Name()

	// Removes the temporary file on any failure; after a successful rename it no longer exists.
	defer func() {
		if err != nil {
			_ = tmp.Close()        // Already closed on most error paths; the second close error is irrelevant.
			_ = os.Remove(tmpName) // Best effort cleanup; the original error is more useful to the caller.
		}
	}()

	if err = tmp.Chmod(0o644); err != nil {
		return fmt.Errorf("chmod temporary lockfile: %w", err)
	}
	if _, err = tmp.Write(data); err != nil {
		return fmt.Errorf("write temporary lockfile: %w", err)
	}
	if err = tmp.Sync(); err != nil {
		return fmt.Errorf("sync temporary lockfile: %w", err)
	}
	if err = tmp.Close(); err != nil {
		return fmt.Errorf("close temporary lockfile: %w", err)
	}
	if err = os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("rename lockfile into place: %w", err)
	}
	return nil
}

// RemoveLockfile removes a lockfile from disk. It returns ErrNoLockfile if the lockfile does not exist.
func (lf LockFile) RemoveLockfile(lockfilePath string) error {
	if err := os.Remove(lockfilePath); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return ErrNoLockfile
		}
		return err
	}
	return nil
}

// String implements the fmt.Stringer interface to provide a pretty-printed output.
func (lf LockFile) String() string {
	var unlockTimeStr string
	if !lf.UnlockTime.IsZero() {
		// Format the unlock time using a readable layout.
		unlockTimeStr = lf.UnlockTime.Format("2006-01-02 15:04:05 MST")
	} else {
		unlockTimeStr = "N/A"
	}

	var email string
	if lf.Email == "" {
		email = "N/A"
	} else {
		email = lf.Email
	}

	// Join slices into comma-separated strings.
	allowedUsers := strings.Join(lf.AllowedUsers, ", ")
	allowedGroups := strings.Join(lf.AllowedGroups, ", ")
	if allowedUsers == "" {
		allowedUsers = "-"
	}
	if allowedGroups == "" {
		allowedGroups = "-"
	}

	return fmt.Sprintf(`LockFile:
  User:          %s
  UID:           %d
  Reason:        %s
  Email:         %s
  Session:       %s
  TTY:           %s
  UnlockTime:    %s
  UnlockOnExit:  %t
  UnlockOnIdle:  %s
  AllowedUsers:  %s
  AllowedGroups: %s`,
		lf.User,
		lf.UID,
		lf.Reason,
		email,
		lf.Session,
		lf.TTY,
		unlockTimeStr,
		lf.UnlockOnExit,
		lf.UnlockOnIdle,
		allowedUsers,
		allowedGroups,
	)
}
