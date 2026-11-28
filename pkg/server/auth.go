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

// callerSession returns the logind session of c's process and its terminal. The session must belong to c's uid
// according to logind and must not be closing.
func (s *LockerServiceServerImpl) callerSession(ctx context.Context, c caller) (id, tty string, err error) {
	id, err = s.sessionOf(ctx, c.creds.PID)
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
	if info.UID != int(c.creds.UID) {
		return "", "", fmt.Errorf("%w: session %s is owned by uid %d, not %d", errSessionNotOwned, id, info.UID, c.creds.UID)
	}
	if info.State == "closing" {
		return "", "", fmt.Errorf("%w: session %s", errSessionClosing, id)
	}
	return id, info.TTY, nil
}

// sessionError converts a failure to find the caller's session, for a lock that needs one, into a status error.
func (s *LockerServiceServerImpl) sessionError(c caller, err error) error {
	const hint = "lock with --no-auto-unlock and without --idle-time-unlock, or run locker from your login session"
	switch {
	case errors.Is(err, session.ErrNoSession), errors.Is(err, errSessionClosing):
		s.log.Info("Lock RPC refused: no login session", append(c.fields(), zap.Error(err))...)
		return status.Error(codes.FailedPrecondition, "unlocking on logout or when idle needs a login session, "+
			"but locker is not running in one (for example it runs from cron or a service); "+hint)
	case errors.Is(err, errSessionNotOwned):
		s.log.Warn("Lock RPC refused: the caller's session belongs to another user", append(c.fields(), zap.Error(err))...)
		return status.Error(codes.FailedPrecondition, "unlocking on logout or when idle needs a login session of "+
			"your own, but locker is running in another user's session (for example under sudo or su); "+hint)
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
