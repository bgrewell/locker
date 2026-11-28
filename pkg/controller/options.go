package controller

import (
	"context"
	"time"

	"locker/internal/lock"
)

// DefaultPollInterval is how often the controller evaluates the unlock conditions of an active lock.
const DefaultPollInterval = time.Second

// Clock returns the current time. It is injectable so tests can control time.
type Clock func() time.Time

// SessionChecker reports on the login session that holds a lock. The controller consults it when a lock has
// UnlockOnExit or UnlockOnIdle set. Implementations must be safe for concurrent use and should honour ctx.
type SessionChecker interface {
	// SessionEnded reports whether the session recorded in lf has ended.
	SessionEnded(ctx context.Context, lf lock.LockFile) (bool, error)
	// IdleSince returns the time at which the session recorded in lf became idle, or the zero time if the
	// session is currently active.
	IdleSince(ctx context.Context, lf lock.LockFile) (time.Time, error)
}

// NopSessionChecker is a SessionChecker that never reports a session as ended or idle.
type NopSessionChecker struct{}

// SessionEnded always returns false.
func (NopSessionChecker) SessionEnded(context.Context, lock.LockFile) (bool, error) {
	return false, nil
}

// IdleSince always returns the zero time, meaning the session is not idle.
func (NopSessionChecker) IdleSince(context.Context, lock.LockFile) (time.Time, error) {
	return time.Time{}, nil
}

// Option configures optional dependencies of a StandardLockController.
type Option func(*StandardLockController)

// WithClock sets the clock used to evaluate unlock times and idle durations. A nil clock is ignored.
func WithClock(now Clock) Option {
	return func(lc *StandardLockController) {
		if now != nil {
			lc.now = now
		}
	}
}

// WithSessionChecker sets the checker used for the unlock-on-exit and unlock-on-idle conditions. A nil checker
// is ignored.
func WithSessionChecker(sc SessionChecker) Option {
	return func(lc *StandardLockController) {
		if sc != nil {
			lc.sessions = sc
		}
	}
}

// WithPollInterval sets how often unlock conditions are evaluated. Non-positive values are ignored.
func WithPollInterval(d time.Duration) Option {
	return func(lc *StandardLockController) {
		if d > 0 {
			lc.pollInterval = d
		}
	}
}

// WithBootIDSource sets the function that returns the current boot ID, which Lock records in the lockfile. A nil
// function is ignored.
func WithBootIDSource(f lock.BootIDSource) Option {
	return func(lc *StandardLockController) {
		if f != nil {
			lc.bootID = f
		}
	}
}
