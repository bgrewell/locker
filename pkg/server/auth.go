package server

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"locker/internal/lock"
	"locker/internal/nss"
	"locker/internal/peercred"
	"locker/internal/session"
)

// DefaultLockerGroup is the group whose members may take the lock. lockerd also gives this group access to its
// socket.
const DefaultLockerGroup = "locker"

// UserNameFunc returns the name of the user with ID uid. It returns an error wrapping nss.ErrNotFound when the
// user does not exist.
type UserNameFunc func(ctx context.Context, uid uint32) (string, error)

// GroupsFunc returns the names of every group the user with ID uid belongs to.
type GroupsFunc func(ctx context.Context, uid uint32) ([]string, error)

// SessionOfFunc returns the logind session ID of process pid. It returns an error wrapping session.ErrNoSession
// when the process is not in a login session.
type SessionOfFunc func(ctx context.Context, pid int32) (string, error)

// SessionQueryFunc returns logind's view of session id, including its owner and terminal.
type SessionQueryFunc func(ctx context.Context, id string) (session.Info, error)

// UserSessionFunc returns the login session that stands for user uid when the caller's process is not in one. It
// returns an error wrapping session.ErrNoSession when there is none to choose.
type UserSessionFunc func(ctx context.Context, uid uint32) (string, error)

// ManagerUIDFunc returns the uid of the user service manager (user@<uid>.service) that process pid runs under. It
// returns an error wrapping session.ErrNoSession when the process is not under one.
type ManagerUIDFunc func(ctx context.Context, pid int32) (uint32, error)

// WithManagerUID sets the function that finds the user manager a root caller's process runs under, used to pick
// the session of "sudo locker lock" from a desktop terminal or tmux. A nil function is ignored. The default reads
// the process's cgroup under /proc.
func WithManagerUID(f ManagerUIDFunc) Option {
	return func(s *LockerServiceServerImpl) {
		if f != nil {
			s.managerUID = f
		}
	}
}

// WithUserSession sets the function that picks a user's session when the caller's process is not in one. A nil
// function is ignored. The default asks logind through session.New.
func WithUserSession(f UserSessionFunc) Option {
	return func(s *LockerServiceServerImpl) {
		if f != nil {
			s.userSession = f
		}
	}
}

// WithUserName sets the function that resolves a peer's uid to the user name recorded as the lock holder. A nil
// function is ignored. The default looks the uid up through NSS.
func WithUserName(f UserNameFunc) Option {
	return func(s *LockerServiceServerImpl) {
		if f != nil {
			s.userName = f
		}
	}
}

// WithGroups sets the function that lists a peer's groups, used to check membership of the locker group. A nil
// function is ignored. The default asks NSS.
func WithGroups(f GroupsFunc) Option {
	return func(s *LockerServiceServerImpl) {
		if f != nil {
			s.groups = f
		}
	}
}

// WithSessionOf sets the function that finds the login session of a peer's process. A nil function is ignored.
// The default reads the process's cgroup under /proc.
func WithSessionOf(f SessionOfFunc) Option {
	return func(s *LockerServiceServerImpl) {
		if f != nil {
			s.sessionOf = f
		}
	}
}

// WithSessionQuery sets the function that asks logind about a session. A nil function is ignored. The default
// runs loginctl through session.New.
func WithSessionQuery(f SessionQueryFunc) Option {
	return func(s *LockerServiceServerImpl) {
		if f != nil {
			s.querySession = f
		}
	}
}

// WithLockerGroup sets the group whose members may take the lock. An empty name is ignored. The default is
// DefaultLockerGroup.
func WithLockerGroup(name string) Option {
	return func(s *LockerServiceServerImpl) {
		if name != "" {
			s.lockerGroup = name
		}
	}
}

// defaultIdentity installs the production lookups on s.
func defaultIdentity(s *LockerServiceServerImpl) {
	res := nss.New()
	sessions := session.New()
	s.userName = res.UserName
	s.groups = res.GroupNames
	s.sessionOf = func(_ context.Context, pid int32) (string, error) {
		return session.ForPID(session.DefaultProcDir, int(pid))
	}
	s.querySession = sessions.Query
	s.userSession = sessions.UserSession
	s.managerUID = func(_ context.Context, pid int32) (uint32, error) {
		return session.ManagerUIDForPID(session.DefaultProcDir, int(pid))
	}
	s.lockerGroup = DefaultLockerGroup
}

// caller describes the authenticated peer of an RPC.
type caller struct {
	creds peercred.Creds
	// user is the peer's user name, or "" if it could not be resolved.
	user string
}

// fields returns the structured log fields identifying c.
func (c caller) fields() []zap.Field {
	return []zap.Field{
		zap.Uint32("requester_uid", c.creds.UID),
		zap.String("requester", c.user),
		zap.Int32("requester_pid", c.creds.PID),
	}
}

// authenticate returns the peer credentials of the RPC, or an Unauthenticated status error.
func (s *LockerServiceServerImpl) authenticate(ctx context.Context, rpc string) (peercred.Creds, error) {
	creds, err := peercred.FromContext(ctx)
	if err != nil {
		s.log.Warn("unauthenticated RPC rejected", zap.String("rpc", rpc))
		return peercred.Creds{}, err
	}
	return creds, nil
}

// identify authenticates the RPC and resolves the peer's user name. A peer whose uid has no user account is
// refused with PermissionDenied; a failed lookup is an Internal error.
func (s *LockerServiceServerImpl) identify(ctx context.Context, rpc string) (caller, error) {
	creds, err := s.authenticate(ctx, rpc)
	if err != nil {
		return caller{}, err
	}
	c := caller{creds: creds}
	name, err := s.userName(ctx, creds.UID)
	switch {
	case err == nil && name != "":
		c.user = name
		return c, nil
	case err == nil, errors.Is(err, nss.ErrNotFound):
		s.log.Warn(rpc+" RPC refused: the caller has no user account", c.fields()...)
		return c, status.Errorf(codes.PermissionDenied, "uid %d has no user account", creds.UID)
	case errors.Is(err, nss.ErrIdentityMismatch):
		s.log.Warn(rpc+" RPC refused: the caller's user name does not resolve back to its uid",
			append(c.fields(), zap.Error(err))...)
		return c, status.Errorf(codes.PermissionDenied,
			"the account of uid %d is ambiguous in the user database; ask an administrator to check it", creds.UID)
	default:
		return c, s.toStatus(rpc, fmt.Errorf("look up user of uid %d: %w", creds.UID, err))
	}
}

// requireLocker returns PermissionDenied unless c is root or a member of the locker group.
func (s *LockerServiceServerImpl) requireLocker(ctx context.Context, c caller) error {
	if c.creds.IsRoot() {
		return nil
	}
	groups, err := s.groups(ctx, c.creds.UID)
	if errors.Is(err, nss.ErrIdentityMismatch) {
		s.log.Warn("Lock RPC refused: the caller's user name does not resolve back to its uid",
			append(c.fields(), zap.Error(err))...)
		return status.Errorf(codes.PermissionDenied,
			"the account of uid %d is ambiguous in the user database; ask an administrator to check it", c.creds.UID)
	}
	if err != nil {
		return s.toStatus("Lock", fmt.Errorf("look up groups of %s (uid %d): %w", c.user, c.creds.UID, err))
	}
	if slices.Contains(groups, s.lockerGroup) {
		return nil
	}
	s.log.Warn("Lock RPC refused: the caller is not in the locker group",
		append(c.fields(), zap.String("group", s.lockerGroup))...)
	return status.Errorf(codes.PermissionDenied,
		"only root and members of the '%s' group may lock the system; ask an administrator to run "+
			"'usermod -aG %s %s', then log in again", s.lockerGroup, s.lockerGroup, c.user)
}

// errSessionNotOwned marks a session that belongs to a user other than the caller.
var errSessionNotOwned = errors.New("session belongs to another user")

// errSessionClosing marks a session that is being closed.
var errSessionClosing = errors.New("session is closing")

// callerSession returns the logind session for c and its terminal.
//
// The session is the one named by the cgroup of c's process. When that names none (GNOME or KDE terminals, tmux or
// screen under the user manager, systemd-run --user), it falls back to logind's choice for c's uid: the display
// session, or the only open session (see session.Checker.UserSession).
//
// The session must exist and must not be closing. It must belong to c's uid according to logind, with exceptions
// for root, so that "sudo locker lock" can unlock when the invoking user's session ends:
//
//   - root may use the session named by its own cgroup whoever owns it;
//   - when root's cgroup names no session but runs under a user's service manager (user@<uid>.service, as in a
//     desktop terminal or tmux), root gets the fallback session of that user, which must belong to that user.
//
// The owner is logged on those paths but not stored. Non-root callers always need a session of their own.
func (s *LockerServiceServerImpl) callerSession(ctx context.Context, c caller) (id, tty string, err error) {
	fromCgroup := true
	owner := int(c.creds.UID) // the uid the session must belong to
	id, err = s.sessionOf(ctx, c.creds.PID)
	if errors.Is(err, session.ErrNoSession) {
		fromCgroup = false
		target := c.creds.UID
		if c.creds.IsRoot() {
			if uid, merr := s.managerUID(ctx, c.creds.PID); merr == nil {
				target = uid
			} else if !errors.Is(merr, session.ErrNoSession) {
				return "", "", merr
			}
		}
		owner = int(target)
		id, err = s.userSession(ctx, target)
	}
	if err != nil {
		return "", "", err
	}
	if err := session.ValidateSessionID(id); err != nil {
		return "", "", err
	}
	info, err := s.querySession(ctx, id)
	if err != nil {
		if errors.Is(err, session.ErrSessionNotFound) {
			return "", "", fmt.Errorf("%w: %w", session.ErrNoSession, err)
		}
		return "", "", err
	}
	if info.State == "closing" {
		return "", "", fmt.Errorf("%w: session %s", errSessionClosing, id)
	}
	switch {
	case info.UID == int(c.creds.UID):
	case c.creds.IsRoot() && fromCgroup:
		s.log.Info("Lock RPC: root uses the session it runs in, owned by another user",
			append(c.fields(), zap.String("session", id), zap.Int("session_owner_uid", info.UID))...)
	case c.creds.IsRoot() && info.UID == owner:
		s.log.Info("Lock RPC: root uses the session of the user whose service manager it runs under",
			append(c.fields(), zap.String("session", id), zap.Int("session_owner_uid", info.UID))...)
	default:
		return "", "", fmt.Errorf("%w: session %s is owned by uid %d, not %d", errSessionNotOwned, id, info.UID, owner)
	}
	return id, info.TTY, nil
}

// sessionHint tells the user how to lock without a login session.
const sessionHint = "lock with --no-auto-unlock (optionally with --time-unlock or --until) and without " +
	"--idle-time-unlock, or run locker from your login session"

// sessionError converts a failure to find the caller's session, for a lock that needs one, into a status error.
func (s *LockerServiceServerImpl) sessionError(c caller, err error) error {
	switch {
	case errors.Is(err, errSessionClosing):
		s.log.Info("Lock RPC refused: the login session is closing", append(c.fields(), zap.Error(err))...)
		return status.Error(codes.FailedPrecondition, "your login session is closing (you are logging out), so it "+
			"cannot hold a lock that unlocks on logout or when idle; "+sessionHint)
	case errors.Is(err, session.ErrAmbiguousSession):
		s.log.Info("Lock RPC refused: several login sessions", append(c.fields(), zap.Error(err))...)
		return status.Error(codes.FailedPrecondition, "no login session could be determined for this lock: "+
			"locker is not running inside a login session and you have several open, none of them primary; "+sessionHint)
	case errors.Is(err, session.ErrNoSession):
		s.log.Info("Lock RPC refused: no login session", append(c.fields(), zap.Error(err))...)
		return status.Error(codes.FailedPrecondition, "no login session could be determined for this lock, which "+
			"unlocks on logout or when idle (for example locker runs from cron or a service); "+sessionHint)
	case errors.Is(err, errSessionNotOwned):
		s.log.Warn("Lock RPC refused: the caller's session belongs to another user", append(c.fields(), zap.Error(err))...)
		return status.Error(codes.FailedPrecondition, "unlocking on logout or when idle needs a login session of "+
			"your own, but locker is running in another user's session (for example under su); "+sessionHint)
	default:
		return s.toStatus("Lock", fmt.Errorf("find the caller's login session: %w", err))
	}
}

// unlockCheck returns the controller check that lets c release the lock: root may release any lock, including
// an unreadable one, and anyone else only a lock they hold.
func unlockCheck(c caller) func(holder *lock.LockFile) error {
	return func(holder *lock.LockFile) error {
		if c.creds.IsRoot() {
			return nil
		}
		if holder == nil {
			return status.Error(codes.PermissionDenied,
				"the system is held by an unreadable lockfile; only root can clear it")
		}
		if holder.UID == int(c.creds.UID) {
			return nil
		}
		return status.Errorf(codes.PermissionDenied,
			"the lock is held by %s (uid %d); only they or root can unlock it", holder.User, holder.UID)
	}
}
