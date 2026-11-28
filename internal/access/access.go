// Package access decides whether a user may log in while the system is
// locked and renders the notices shown to users at login.
//
// It is called from the PAM module, which runs inside sshd and login, so
// nothing in this package may panic or write to stdout.
package access

import (
	"errors"
	"fmt"
	"io/fs"
	"os/user"
	"time"

	"locker/internal/config"
	"locker/internal/lock"
)

// DefaultLockFileLocation is the lockfile path used when the configuration
// cannot be loaded or does not name one.
const DefaultLockFileLocation = config.DefaultLockFileLocation

// LockStateUnavailableMessage is shown to users who are denied access because
// the lock state could not be read. The underlying error is only logged.
const LockStateUnavailableMessage = "Access to this system is temporarily restricted because its lock " +
	"state could not be verified. Please contact your system administrator."

// ConfigLoader returns the locker configuration.
type ConfigLoader func() (*config.Configuration, error)

// LockfileReader reads and parses the lockfile at path. It returns an error
// matching fs.ErrNotExist (errors.Is) when there is no lockfile; every other
// error, such as a corrupt or untrusted lockfile, means the lock state is
// unreadable.
type LockfileReader func(path string) (*lock.LockFile, error)

// GroupChecker reports whether username is a member of group.
type GroupChecker func(username, group string) (bool, error)

// LogFunc records a diagnostic message. It must be safe to call from any
// goroutine and must not write to stdout.
type LogFunc func(format string, args ...any)

// Checker evaluates access rules against the lock state. Its zero value is
// not usable; create one with NewChecker.
type Checker struct {
	loadConfig   ConfigLoader
	readLockfile LockfileReader
	inGroup      GroupChecker
	now          func() time.Time
	logf         LogFunc
	debugf       LogFunc
}

// Option configures a Checker.
type Option func(*Checker)

// WithConfigLoader sets the function used to load the configuration. It
// defaults to config.ReadConfiguration.
func WithConfigLoader(f ConfigLoader) Option {
	return func(c *Checker) {
		if f != nil {
			c.loadConfig = f
		}
	}
}

// WithLockfileReader sets the function used to read the lockfile. It
// defaults to lock.ReadLockfile.
func WithLockfileReader(f LockfileReader) Option {
	return func(c *Checker) {
		if f != nil {
			c.readLockfile = f
		}
	}
}

// WithGroupChecker sets the function used to test group membership. It
// defaults to UserInGroup.
func WithGroupChecker(f GroupChecker) Option {
	return func(c *Checker) {
		if f != nil {
			c.inGroup = f
		}
	}
}

// WithClock sets the function used to get the current time. It defaults to
// time.Now.
func WithClock(now func() time.Time) Option {
	return func(c *Checker) {
		if now != nil {
			c.now = now
		}
	}
}

// WithDebugLogger sets the function that receives low-priority messages, such
// as configuration warnings that lockerd already reports prominently. By
// default they are discarded.
func WithDebugLogger(f LogFunc) Option {
	return func(c *Checker) {
		if f != nil {
			c.debugf = f
		}
	}
}

// WithLogger sets the function that receives diagnostic messages, such as the
// detail of an unreadable lockfile. By default messages are discarded.
func WithLogger(f LogFunc) Option {
	return func(c *Checker) {
		if f != nil {
			c.logf = f
		}
	}
}

// readTrustedLockfile reads the lockfile at path with the default trust
// checks of lock.ReadLockfile.
func readTrustedLockfile(path string) (*lock.LockFile, error) {
	return lock.ReadLockfile(path)
}

// NewChecker returns a Checker configured by opts.
func NewChecker(opts ...Option) *Checker {
	c := &Checker{
		loadConfig:   config.ReadConfiguration,
		readLockfile: readTrustedLockfile,
		inGroup:      UserInGroup,
		now:          time.Now,
		logf:         func(string, ...any) {},
		debugf:       func(string, ...any) {},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

// fallbackConfig returns the configuration used when the loader returns
// none: the secure defaults of config.Default, under which the lock is
// enforced from the default lockfile, only root and members of the default
// bypass groups bypass it, and an unreadable lockfile denies everyone else.
func fallbackConfig() *config.Configuration {
	return config.Default()
}

// configuration loads the configuration. A loader error is logged; the
// configuration returned alongside it (secure defaults for
// config.ReadConfiguration) is still used, and fallbackConfig is used when
// there is none. A warning about deprecated settings (config.IsWarning) goes
// to the debug logger, since it would otherwise be repeated on every login.
func (c *Checker) configuration() *config.Configuration {
	cfg, err := c.loadConfig()
	switch {
	case config.IsWarning(err):
		c.debugf("configuration warning: %v", err)
	case err != nil:
		c.logf("failed to load configuration, using built-in defaults: %v", err)
	}
	if cfg == nil {
		if err == nil {
			c.logf("configuration loader returned no configuration, using built-in defaults")
		}
		return fallbackConfig()
	}
	if cfg.LockFileLocation == "" {
		copied := *cfg
		copied.LockFileLocation = DefaultLockFileLocation
		cfg = &copied
	}
	return cfg
}

// RootUser is always allowed to log in, whatever the configuration says, so a
// configuration with an empty or null bypass_users can never lock root out.
const RootUser = "root"

// CheckAccess determines whether username may log in. When the system is not
// locked it returns true so that the normal authorisation process continues.
// When it is locked it applies the access rules and, if access is denied,
// returns a notice explaining why.
//
// RootUser is always approved, before the configuration is even loaded. Other
// bypass users are checked next and need no lookups. Group membership is
// only looked up once the lockfile shows an active lock or cannot be read, so
// logins on an unlocked system never wait on NSS. Bypass users and bypass
// group members are never denied by an unreadable lockfile; for everyone else
// it yields the configured FailOpen result together with
// LockStateUnavailableMessage. A lock whose UnlockTime has passed is treated
// as unlocked.
func (c *Checker) CheckAccess(username string) (approved bool, reason string) {
	defer func() {
		if r := recover(); r != nil {
			c.logf("recovered from panic while checking access for %q: %v", username, r)
			approved, reason = false, LockStateUnavailableMessage
		}
	}()

	// Root is checked before anything that can fail, block or be
	// misconfigured.
	if username == RootUser {
		return true, ""
	}

	cfg := c.configuration()

	// Bypass users need no lookups, so they are checked before anything
	// that can fail or block.
	if username != "" && contains(cfg.BypassUsers, username) {
		return true, ""
	}

	// Reads the lockfile before any group lookup so that logins on an
	// unlocked system never wait on NSS (LDAP, SSSD and the like).
	lf, err := c.readLockfile(cfg.LockFileLocation)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return true, ""
		}
		c.logf("failed to read lockfile %s (fail_open=%t): %v", cfg.LockFileLocation, cfg.FailOpen, err)
		if username != "" && c.inAnyGroup(username, cfg.BypassGroups) {
			return true, ""
		}
		if cfg.FailOpen {
			return true, ""
		}
		return false, LockStateUnavailableMessage
	}
	if lf == nil || c.expired(lf) {
		return true, ""
	}

	if username != "" {
		if lf.User == username || contains(lf.AllowedUsers, username) {
			return true, ""
		}
		if c.inAnyGroup(username, cfg.BypassGroups) || c.inAnyGroup(username, lf.AllowedGroups) {
			return true, ""
		}
	}

	return false, RenderDenyNotice(c.noticeData(lf))
}

// noticeData returns the notice data for lf, using the checker's clock as the
// reference for relative times.
func (c *Checker) noticeData(lf *lock.LockFile) LockNoticeData {
	data := LockNoticeData{
		LockedBy:      lf.User,
		AllowedUsers:  lf.AllowedUsers,
		AllowedGroups: lf.AllowedGroups,
		UnlockOnExit:  lf.UnlockOnExit,
		Now:           c.now(),
		Email:         lf.Email,
		Reason:        lf.Reason,
	}
	if !lf.UnlockTime.IsZero() {
		t := lf.UnlockTime
		data.UnlockTime = &t
	}
	if !lf.LockedAt.IsZero() {
		t := lf.LockedAt
		data.LockedAt = &t
	}
	return data
}

// CheckWarning returns the warning shown to users who are permitted to log in
// while the system is locked, or an empty string when it is not locked. An
// unreadable lockfile is logged and produces no warning.
func (c *Checker) CheckWarning() (warning string) {
	defer func() {
		if r := recover(); r != nil {
			c.logf("recovered from panic while building lock warning: %v", r)
			warning = ""
		}
	}()

	cfg := c.configuration()
	lf, err := c.readLockfile(cfg.LockFileLocation)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			c.logf("failed to read lockfile %s: %v", cfg.LockFileLocation, err)
		}
		return ""
	}
	if lf == nil || c.expired(lf) {
		return ""
	}
	return RenderWarning(c.noticeData(lf))
}

// expired reports whether lf has an UnlockTime that has already passed.
func (c *Checker) expired(lf *lock.LockFile) bool {
	return !lf.UnlockTime.IsZero() && !c.now().Before(lf.UnlockTime)
}

// inAnyGroup reports whether username belongs to any of groups. Lookup
// errors are logged and treated as "not a member".
func (c *Checker) inAnyGroup(username string, groups []string) bool {
	for _, group := range groups {
		present, err := c.inGroup(username, group)
		if err != nil {
			c.logf("failed to check whether %q is in group %q: %v", username, group, err)
			continue
		}
		if present {
			return true
		}
	}
	return false
}

// contains reports whether list holds s.
func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// CheckAccess determines whether username may log in using the default
// configuration, lockfile reader and group lookup. See Checker.CheckAccess.
func CheckAccess(username string) (approved bool, reason string) {
	return NewChecker().CheckAccess(username)
}

// CheckWarning returns the lock warning using the default configuration and
// lockfile reader. See Checker.CheckWarning.
func CheckWarning() string {
	return NewChecker().CheckWarning()
}

// UserInGroup reports whether userName is a member of groupName, through
// either its primary or a supplementary group. A group that does not exist
// has no members and is not an error; failing to look up the user or its
// groups is.
func UserInGroup(userName, groupName string) (bool, error) {
	u, err := user.Lookup(userName)
	if err != nil {
		return false, fmt.Errorf("look up user %q: %w", userName, err)
	}

	g, err := user.LookupGroup(groupName)
	if err != nil {
		var unknown user.UnknownGroupError
		if errors.As(err, &unknown) {
			return false, nil
		}
		return false, fmt.Errorf("look up group %q: %w", groupName, err)
	}

	if u.Gid == g.Gid {
		return true, nil
	}

	groupIDs, err := u.GroupIds()
	if err != nil {
		return false, fmt.Errorf("list groups of user %q: %w", userName, err)
	}
	for _, gid := range groupIDs {
		if gid == g.Gid {
			return true, nil
		}
	}
	return false, nil
}
