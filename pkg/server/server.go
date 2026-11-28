// Package server implements the LockerService gRPC API on top of a controller.LockController.
package server

import (
	"context"
	"errors"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	locker "locker/api/go"
	"locker/internal/lock"
	"locker/pkg/controller"
)

// LockerServiceServerImpl implements the generated LockerServiceServer interface.
type LockerServiceServerImpl struct {
	// Embed the generated UnimplementedLockerServiceServer for forward compatibility.
	locker.UnimplementedLockerServiceServer

	// Use your LockController to handle operations.
	ctrl controller.LockController
	log  *zap.Logger
	now  func() time.Time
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
// (Start/Stop) is owned by the caller.
func NewLockerServiceServer(ctrl controller.LockController, log *zap.Logger, opts ...Option) locker.LockerServiceServer {
	if log == nil {
		log = zap.NewNop()
	}
	s := &LockerServiceServerImpl{
		ctrl: ctrl,
		log:  log,
		now:  time.Now,
	}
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

// validateLockRequest checks the client-supplied fields that a lock cannot work without.
func validateLockRequest(req *locker.LockRequest) error {
	if req == nil {
		return status.Error(codes.InvalidArgument, "missing lock request")
	}
	if req.User == "" {
		return status.Error(codes.InvalidArgument, "user is required")
	}
	if req.Uid < 0 {
		return status.Errorf(codes.InvalidArgument, "uid must not be negative, got %d", req.Uid)
	}
	return nil
}

// Implement the Lock RPC. You can access fields from req to perform the actual lock.
func (s *LockerServiceServerImpl) Lock(ctx context.Context, req *locker.LockRequest) (*locker.LockResponse, error) {
	s.log.Info("Lock RPC called", zap.Any("request", req))
	if err := validateLockRequest(req); err != nil {
		return nil, err
	}

	now := s.now()
	unlockTime := time.Time{}
	if req.UnlockTime != nil && req.UnlockTime.AsDuration() > 0 {
		unlockTime = now.Add(req.UnlockTime.AsDuration())
	}

	lf := &lock.LockFile{
		User:          req.User,
		UID:           int(req.Uid),
		Reason:        req.Reason,
		Email:         req.Email,
		Session:       req.SessionId,
		TTY:           req.Tty,
		UnlockTime:    unlockTime,
		UnlockOnExit:  req.UnlockOnExit,
		UnlockOnIdle:  req.UnlockAfterIdle.AsDuration(),
		AllowedUsers:  req.AllowedUsers,
		AllowedGroups: req.AllowedGroups,
		LockedAt:      now,
	}

	err := s.ctrl.Lock(lf)
	if err != nil {
		s.log.Info("Lock RPC refused", zap.Error(err))
		return nil, s.toStatus("Lock", err)
	}

	return &locker.LockResponse{
		Success: true,
		Message: "Lock acquired",
	}, nil
}

// Implement Unlock. No parameters, so simply forward the call.
func (s *LockerServiceServerImpl) Unlock(ctx context.Context, req *locker.UnlockRequest) (*locker.UnlockResponse, error) {
	s.log.Info("Unlock RPC called")

	err := s.ctrl.Unlock()
	if err != nil {
		s.log.Info("Unlock RPC refused", zap.Error(err))
		return nil, s.toStatus("Unlock", err)
	}

	return &locker.UnlockResponse{
		Success: true,
		Message: "Lock released",
	}, nil
}

// Implement Status. Return current status and details.
func (s *LockerServiceServerImpl) Status(ctx context.Context, req *locker.StatusRequest) (*locker.StatusResponse, error) {
	s.log.Info("Status RPC called")

	lockStatus, lockfile, err := s.ctrl.Status()
	if err != nil {
		return nil, s.toStatus("Status", err)
	}

	s.log.Info("Status RPC called", zap.Any("lockStatus", lockStatus), zap.Any("lockfile", lockfile))
	switch lockStatus {
	case lock.StatusUnlocked:
		return &locker.StatusResponse{
			State: locker.StatusResponse_LockState(lockStatus),
		}, nil
	case lock.StatusLocked:
		if lockfile == nil {
			return nil, status.Error(codes.Internal, "controller reported locked without a lockfile")
		}
		return &locker.StatusResponse{
			State:           locker.StatusResponse_LockState(lockStatus),
			User:            lockfile.User,
			Uid:             int32(lockfile.UID),
			Tty:             lockfile.TTY,
			SessionId:       lockfile.Session,
			AllowedUsers:    lockfile.AllowedUsers,
			AllowedGroups:   lockfile.AllowedGroups,
			Reason:          lockfile.Reason,
			UnlockOnExit:    lockfile.UnlockOnExit,
			UnlockTime:      nil, //TODO: convert unlock time to a duration based on the time from now till unlock
			UnlockAfterIdle: nil, // TODO: Populate with the UnlockAFterIdle value
		}, nil
	default:
		return &locker.StatusResponse{State: locker.StatusResponse_UNKNOWN}, nil
	}
}

// Implement Authorize. Check if a given username is authorized.
func (s *LockerServiceServerImpl) Authorize(ctx context.Context, req *locker.AuthorizeRequest) (*locker.AuthorizeResponse, error) {
	s.log.Info("Authorize RPC called", zap.String("username", req.Username))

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

func (s *LockerServiceServerImpl) Email(ctx context.Context, req *locker.EmailRequest) (*locker.EmailResponse, error) {
	s.log.Info("Email RPC called", zap.String("username", req.Username))

	email, err := s.ctrl.GetUserEmail(req.Username)
	if err != nil {
		return nil, s.toStatus("Email", err)
	}

	return &locker.EmailResponse{
		Email: email,
		Found: true,
	}, nil
}
