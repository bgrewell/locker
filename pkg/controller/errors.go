package controller

import (
	"errors"
	"fmt"
	"time"
)

var (
	// ErrNotLocked is returned by Unlock when the system is not locked.
	ErrNotLocked = errors.New("system is not locked")
	// ErrAlreadyLocked is matched (via errors.Is) by the error Lock returns when a lock is already held.
	ErrAlreadyLocked = errors.New("system is already locked")
	// ErrInvalidLock is returned by Lock when the lock request is unusable.
	ErrInvalidLock = errors.New("invalid lock request")
)

// AlreadyLockedError is returned by Lock when another lock is already held. It identifies the current holder
// and matches ErrAlreadyLocked with errors.Is.
type AlreadyLockedError struct {
	// User is the name of the user holding the lock.
	User string
	// UID is the user ID of the user holding the lock.
	UID int
	// LockedAt is when the current lock was taken; it is zero for lockfiles written before it was recorded.
	LockedAt time.Time
	// Corrupt is true when the system is held by an unreadable lockfile whose holder is unknown.
	Corrupt bool
}

// Error returns a message naming the current lock holder.
func (e *AlreadyLockedError) Error() string {
	if e.Corrupt {
		return "system is locked by an unreadable lockfile; unlock to clear it"
	}
	msg := fmt.Sprintf("system is already locked by %s (uid %d)", e.User, e.UID)
	if !e.LockedAt.IsZero() {
		msg += " since " + e.LockedAt.Format(time.RFC3339)
	}
	return msg
}

// Is reports whether target is ErrAlreadyLocked.
func (e *AlreadyLockedError) Is(target error) bool {
	return target == ErrAlreadyLocked
}
