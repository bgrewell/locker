// Package server implements the LockerService gRPC API on top of a controller.LockController.
//
// Every RPC must arrive over a connection authenticated by peercred.TransportCredentials; the caller's identity is
// taken from the kernel-reported peer credentials, never from the request. The authorization rules are:
//
//   - Lock: root or a member of the locker group (DefaultLockerGroup). The holder is the caller's user, and the
//     session and terminal are those of the caller's process.
//   - Unlock: the lock holder or root. Only root may clear an unreadable lockfile.
//   - Status and Authorize: any authenticated caller.
//   - Email: the caller's own address, or anyone's for root.
//
// RPCs without peer credentials fail with codes.Unauthenticated and refused RPCs with codes.PermissionDenied.
package server

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	locker "locker/api/go"
	"locker/internal/lock"
	"locker/internal/termtext"
	"locker/pkg/controller"
)

// LockerServiceServerImpl implements the generated LockerServiceServer interface.
type LockerServiceServerImpl struct {
	// Embed the generated UnimplementedLockerServiceServer for forward compatibility.
	locker.UnimplementedLockerServiceServer

	ctrl controller.LockController
	log  *zap.Logger
	now  func() time.Time

	userName     UserNameFunc
	groups       GroupsFunc
	sessionOf    SessionOfFunc
	querySession SessionQueryFunc
	userSession  UserSessionFunc
	managerUID   ManagerUIDFunc
	lockerGroup  string
}

// Option configures optional dependencies of a LockerServiceServerImpl.
type Option func(*LockerServiceServerImpl)

// WithClock sets the clock used to stamp LockedAt and compute unlock times. A nil clock is ignored.
func WithClock(now func() time.Time) Option {
	return func(s *LockerServiceServerImpl) {
		if now != nil {
			s.now = now
		}
	}
}

// NewLockerServiceServer creates a new gRPC server implementation backed by ctrl. The controller's lifecycle
// (Start/Stop) is owned by the caller. By default users and groups are resolved through NSS, a caller's session
// is read from its cgroup and checked with logind, and the locker group is DefaultLockerGroup; opts replace these.
func NewLockerServiceServer(ctrl controller.LockController, log *zap.Logger, opts ...Option) locker.LockerServiceServer {
	if log == nil {
		log = zap.NewNop()
	}
	s := &LockerServiceServerImpl{
		ctrl: ctrl,
		log:  log,
		now:  time.Now,
	}
	defaultIdentity(s)
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// toStatus converts a controller error into a gRPC status error. Precondition failures (already locked, not
// locked) map to codes.FailedPrecondition, invalid requests to codes.InvalidArgument and everything else to
// codes.Internal. Internal errors are logged in full and returned with a generic message so that file paths and
// other daemon internals are not exposed to clients.
func (s *LockerServiceServerImpl) toStatus(rpc string, err error) error {
	if err == nil {
		return nil
	}
	if _, ok := status.FromError(err); ok {
		return err
	}
	switch {
	case errors.Is(err, controller.ErrAlreadyLocked), errors.Is(err, controller.ErrNotLocked):
		return status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, controller.ErrInvalidLock):
		return status.Error(codes.InvalidArgument, err.Error())
	default:
		s.log.Error("RPC failed", zap.String("rpc", rpc), zap.Error(err))
		return status.Error(codes.Internal, "internal error; see the lockerd log for details")
	}
}

// maxListEntries caps how many allowed users or allowed groups a lock request may name. It keeps the lockfile
// well under lock.MaxLockfileSize even when every entry is at its maximum length.
const maxListEntries = 64

// validateLockRequest checks the client-supplied fields that a lock cannot work without.
func validateLockRequest(req *locker.LockRequest) error {
	if req == nil {
		return status.Error(codes.InvalidArgument, "missing lock request")
	}
	if req.UnlockTime.AsDuration() < 0 {
		return status.Error(codes.InvalidArgument, "unlock time must not be negative")
	}
	if req.UnlockAfterIdle.AsDuration() < 0 {
		return status.Error(codes.InvalidArgument, "idle unlock time must not be negative")
	}
	return nil
}

// sanitizedLock holds the text fields of a lock request after sanitising.
type sanitizedLock struct {
	user          string
	reason        string
	email         string
	allowedUsers  []string
	allowedGroups []string
}

// sanitizeLockRequest strips control characters from every text field of req, caps the free-text fields and
// validates the names. holder is the caller's user name, which replaces the deprecated User field of req. The
// reason and email are truncated to termtext.MaxReasonRunes and termtext.MaxEmailRunes. The holder and every
// allowed user or group must be a non-empty name of at most termtext.MaxUserRunes runes once sanitised; otherwise
// an InvalidArgument error is returned. Blank list entries are dropped.
func sanitizeLockRequest(req *locker.LockRequest, holder string) (sanitizedLock, error) {
	user, err := sanitizeName("user", holder)
	if err != nil {
		return sanitizedLock{}, err
	}
	if user == "" {
		return sanitizedLock{}, status.Error(codes.InvalidArgument, "user is required")
	}
	users, err := sanitizeNames("allowed user", req.AllowedUsers)
	if err != nil {
		return sanitizedLock{}, err
	}
	groups, err := sanitizeNames("allowed group", req.AllowedGroups)
	if err != nil {
		return sanitizedLock{}, err
	}
	return sanitizedLock{
		user:          user,
		reason:        strings.TrimSpace(termtext.Sanitize(req.Reason, termtext.MaxReasonRunes)),
		email:         strings.TrimSpace(termtext.Sanitize(req.Email, termtext.MaxEmailRunes)),
		allowedUsers:  users,
		allowedGroups: groups,
	}, nil
}

// sanitizeName sanitises a single user or group name. A blank input yields an empty name and no error. Input that
// is not blank but sanitises to nothing, or that is longer than termtext.MaxUserRunes, is rejected with
// InvalidArgument; kind names the field in the error message.
func sanitizeName(kind, name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", nil
	}
	clean := strings.TrimSpace(termtext.Sanitize(name, 0))
	if clean == "" {
		return "", status.Errorf(codes.InvalidArgument, "%s name contains only control characters", kind)
	}
	if n := utf8.RuneCountInString(clean); n > termtext.MaxUserRunes {
		return "", status.Errorf(codes.InvalidArgument, "%s name is %d characters long, the limit is %d",
			kind, n, termtext.MaxUserRunes)
	}
	return clean, nil
}

// sanitizeNames sanitises each entry of names with sanitizeName, dropping blank entries. It returns nil when no
// entries remain and rejects lists longer than maxListEntries.
func sanitizeNames(kind string, names []string) ([]string, error) {
	if len(names) > maxListEntries {
		return nil, status.Errorf(codes.InvalidArgument, "too many %ss: %d, the limit is %d",
			kind, len(names), maxListEntries)
	}
	var out []string
	for _, n := range names {
		clean, err := sanitizeName(kind, n)
		if err != nil {
			return nil, err
		}
		if clean != "" {
			out = append(out, clean)
		}
	}
	return out, nil
}

// Lock takes the lock for the caller. The holder's name and uid come from the peer credentials, and the session
// and terminal from the caller's process, so the deprecated User, Uid, SessionId and Tty fields of req are
// ignored. Only root and members of the locker group may lock. A lock that unlocks on logout or when idle needs
// the caller to run in a login session of its own; otherwise FailedPrecondition is returned. Every text field is
// stripped of control characters and capped in length before it is stored, because it is later shown to other
// users at login. Malformed requests are rejected with InvalidArgument.
func (s *LockerServiceServerImpl) Lock(ctx context.Context, req *locker.LockRequest) (*locker.LockResponse, error) {
	c, err := s.identify(ctx, "Lock")
	if err != nil {
		return nil, err
	}
	if err := s.requireLocker(ctx, c); err != nil {
		return nil, err
	}
	if err := validateLockRequest(req); err != nil {
		s.log.Info("Lock RPC rejected", append(c.fields(), zap.Error(err))...)
		return nil, err
	}
	clean, err := sanitizeLockRequest(req, c.user)
	if err != nil {
		s.log.Info("Lock RPC rejected", append(c.fields(), zap.Error(err))...)
		return nil, err
	}

	needSession := req.UnlockOnExit || req.UnlockAfterIdle.AsDuration() > 0
	sessionID, tty, err := s.callerSession(ctx, c)
	if err != nil {
		if needSession {
			return nil, s.sessionError(c, err)
		}
		s.log.Debug("Lock RPC: no session recorded", append(c.fields(), zap.Error(err))...)
		sessionID, tty = "", ""
	}

	s.log.Info("Lock RPC called", append(c.fields(),
		zap.String("session", sessionID),
		zap.String("tty", tty),
		zap.Int("allowed_users", len(clean.allowedUsers)),
		zap.Int("allowed_groups", len(clean.allowedGroups)),
		zap.Bool("unlock_on_exit", req.UnlockOnExit),
		zap.Duration("unlock_time", req.UnlockTime.AsDuration()),
		zap.Duration("unlock_after_idle", req.UnlockAfterIdle.AsDuration()),
		zap.Int("reason_len", utf8.RuneCountInString(clean.reason)),
	)...)

	now := s.now()
	unlockTime := time.Time{}
	if d := req.UnlockTime.AsDuration(); d > 0 {
		unlockTime = now.Add(d)
	}

	lf := &lock.LockFile{
		User:          clean.user,
		UID:           int(c.creds.UID),
		Reason:        clean.reason,
		Email:         clean.email,
		Session:       sessionID,
		TTY:           termtext.Sanitize(tty, termtext.MaxUserRunes),
		UnlockTime:    unlockTime,
		UnlockOnExit:  req.UnlockOnExit,
		UnlockOnIdle:  req.UnlockAfterIdle.AsDuration(),
		AllowedUsers:  clean.allowedUsers,
		AllowedGroups: clean.allowedGroups,
		LockedAt:      now,
	}

	// A client that gave up waiting must not end up holding a lock it was told it did not get.
	if err := ctx.Err(); err != nil {
		s.log.Info("Lock RPC abandoned by the client before locking", append(c.fields(), zap.Error(err))...)
		return nil, status.FromContextError(err).Err()
	}
	if err := s.ctrl.Lock(lf); err != nil {
		s.log.Info("Lock RPC refused", append(c.fields(), zap.Error(err))...)
		return nil, s.toStatus("Lock", err)
	}

	return &locker.LockResponse{
		Success: true,
		Message: "Lock acquired",
	}, nil
}

// Unlock releases the lock. The lock holder and root may unlock; anyone else gets PermissionDenied naming the
// holder. Only root may clear an unreadable lockfile. The holder is checked while the controller holds the lock
// state, so a lock taken by someone else in the meantime is never released by mistake.
func (s *LockerServiceServerImpl) Unlock(ctx context.Context, req *locker.UnlockRequest) (*locker.UnlockResponse, error) {
	creds, err := s.authenticate(ctx, "Unlock")
	if err != nil {
		return nil, err
	}
	c := caller{creds: creds}
	if name, err := s.userName(ctx, creds.UID); err == nil {
		c.user = name
	} else {
		s.log.Debug("Unlock RPC: cannot resolve the caller's user name", append(c.fields(), zap.Error(err))...)
	}
	s.log.Info("Unlock RPC called", c.fields()...)

	if err := s.ctrl.UnlockIf(unlockCheck(c)); err != nil {
		if status.Code(err) == codes.PermissionDenied {
			s.log.Warn("Unlock RPC refused", append(c.fields(), zap.Error(err))...)
		} else {
			s.log.Info("Unlock RPC refused", append(c.fields(), zap.Error(err))...)
		}
		return nil, s.toStatus("Unlock", err)
	}
	s.log.Info("Unlock RPC succeeded", c.fields()...)

	return &locker.UnlockResponse{
		Success: true,
		Message: "Lock released",
	}, nil
}

// Status reports whether the system is locked and, if it is, every detail of the lock. UnlockTime is the time
// remaining until the automatic unlock (never negative) and is unset when no unlock time was requested;
// UnlockAfterIdle is unset when idle unlocking is disabled.
func (s *LockerServiceServerImpl) Status(ctx context.Context, req *locker.StatusRequest) (*locker.StatusResponse, error) {
	if _, err := s.authenticate(ctx, "Status"); err != nil {
		return nil, err
	}
	lockStatus, lockfile, err := s.ctrl.Status()
	if err != nil {
		return nil, s.toStatus("Status", err)
	}

	switch lockStatus {
	case lock.StatusUnlocked:
		return &locker.StatusResponse{State: locker.StatusResponse_UNLOCKED}, nil
	case lock.StatusLocked:
		if lockfile == nil {
			return nil, status.Error(codes.Internal, "controller reported locked without a lockfile")
		}
		return s.lockedStatus(lockfile), nil
	default:
		return &locker.StatusResponse{State: locker.StatusResponse_UNKNOWN}, nil
	}
}

// lockedStatus converts lf into a LOCKED status response, computing the remaining unlock time from the server
// clock.
func (s *LockerServiceServerImpl) lockedStatus(lf *lock.LockFile) *locker.StatusResponse {
	resp := &locker.StatusResponse{
		State:         locker.StatusResponse_LOCKED,
		User:          lf.User,
		Uid:           int32(lf.UID),
		Tty:           lf.TTY,
		SessionId:     lf.Session,
		AllowedUsers:  lf.AllowedUsers,
		AllowedGroups: lf.AllowedGroups,
		Reason:        lf.Reason,
		Email:         lf.Email,
		UnlockOnExit:  lf.UnlockOnExit,
	}
	if !lf.UnlockTime.IsZero() {
		resp.UnlockTime = durationpb.New(max(lf.UnlockTime.Sub(s.now()), 0))
	}
	if lf.UnlockOnIdle > 0 {
		resp.UnlockAfterIdle = durationpb.New(lf.UnlockOnIdle)
	}
	if !lf.LockedAt.IsZero() {
		resp.LockedAt = timestamppb.New(lf.LockedAt)
	}
	return resp
}

// Authorize is a placeholder that reports every user as authorized; the PAM module reads the lockfile directly.
// Any authenticated caller may use it.
func (s *LockerServiceServerImpl) Authorize(ctx context.Context, req *locker.AuthorizeRequest) (*locker.AuthorizeResponse, error) {
	if _, err := s.authenticate(ctx, "Authorize"); err != nil {
		return nil, err
	}
	s.log.Info("Authorize RPC called", zap.String("username", req.GetUsername()))

	// TODO: This shouldn't be needed as the PAM module is the only thing that checks authorization and it does so
	//       by accessing the lockfile directly in order to improve responsiveness. This is just a placeholder for now.
	authorized := true
	reason := ""
	if !authorized {
		reason = "User not allowed"
	}
	return &locker.AuthorizeResponse{
		Authorized: authorized,
		Reason:     reason,
	}, nil
}

// Email returns the contact email address the controller knows for the requested user, or for the caller when
// no username is given. Only root may look up another user's address; anyone else gets PermissionDenied. Found is
// false when the user has no address.
func (s *LockerServiceServerImpl) Email(ctx context.Context, req *locker.EmailRequest) (*locker.EmailResponse, error) {
	c, err := s.identify(ctx, "Email")
	if err != nil {
		return nil, err
	}
	target := req.GetUsername()
	if target == "" {
		target = c.user
	}
	if target != c.user && !c.creds.IsRoot() {
		s.log.Warn("Email RPC refused: another user's address", append(c.fields(), zap.String("username", target))...)
		return nil, status.Error(codes.PermissionDenied, "you may only look up your own email address")
	}
	s.log.Debug("Email RPC called", append(c.fields(), zap.String("username", target))...)

	email, err := s.ctrl.GetUserEmail(ctx, target)
	if err != nil {
		// A failed lookup only costs the lock its contact address, so it is a warning rather than an error.
		s.log.Warn("email lookup failed", append(c.fields(), zap.String("username", target), zap.Error(err))...)
		return nil, status.Error(codes.Internal, "internal error; see the lockerd log for details")
	}

	return &locker.EmailResponse{
		Email: email,
		Found: email != "",
	}, nil
}
