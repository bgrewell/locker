package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"

	locker "locker/api/go"
	"locker/internal/lock"
	"locker/pkg/controller"
)

// fakeController is a controller.LockController with canned results.
type fakeController struct {
	lockErr   error
	unlockErr error
	statusErr error
	emailErr  error
	status    lock.LockStatus
	lockfile  *lock.LockFile
	email     string

	locked *lock.LockFile
}

var _ controller.LockController = (*fakeController)(nil)

func (f *fakeController) Start() error { return nil }
func (f *fakeController) Stop() error  { return nil }
func (f *fakeController) Lock(lf *lock.LockFile) error {
	f.locked = lf
	return f.lockErr
}
func (f *fakeController) Unlock() error { return f.unlockErr }
func (f *fakeController) Status() (lock.LockStatus, *lock.LockFile, error) {
	return f.status, f.lockfile, f.statusErr
}
func (f *fakeController) Authorize() error { return nil }
func (f *fakeController) GetUserEmail(string) (string, error) {
	return f.email, f.emailErr
}

func TestToStatus(t *testing.T) {
	already := &controller.AlreadyLockedError{User: "alice", UID: 1000}
	tests := []struct {
		name     string
		err      error
		wantCode codes.Code
	}{
		{name: "nil", err: nil, wantCode: codes.OK},
		{name: "already locked", err: already, wantCode: codes.FailedPrecondition},
		{name: "wrapped already locked", err: fmt.Errorf("lock: %w", already), wantCode: codes.FailedPrecondition},
		{name: "not locked", err: controller.ErrNotLocked, wantCode: codes.FailedPrecondition},
		{name: "invalid", err: fmt.Errorf("%w: missing", controller.ErrInvalidLock), wantCode: codes.InvalidArgument},
		{name: "other", err: errors.New("disk on fire"), wantCode: codes.Internal},
		{name: "existing status kept", err: status.Error(codes.PermissionDenied, "no"), wantCode: codes.PermissionDenied},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := NewLockerServiceServer(&fakeController{}, nil).(*LockerServiceServerImpl)
			got := srv.toStatus("Test", tt.err)
			if code := status.Code(got); code != tt.wantCode {
				t.Errorf("toStatus() code = %v, want %v", code, tt.wantCode)
			}
			if tt.wantCode == codes.Internal && strings.Contains(status.Convert(got).Message(), tt.err.Error()) {
				t.Errorf("toStatus() leaked internal detail: %q", status.Convert(got).Message())
			}
		})
	}
}

func TestLock(t *testing.T) {
	now := time.Date(2026, 5, 1, 9, 30, 0, 0, time.UTC)

	tests := []struct {
		name           string
		req            *locker.LockRequest
		lockErr        error
		wantCode       codes.Code
		wantMsg        string
		wantUnlockTime time.Time
		wantIdle       time.Duration
	}{
		{
			name:     "success without timers",
			req:      &locker.LockRequest{User: "alice", Uid: 1000},
			wantCode: codes.OK,
		},
		{
			name: "success with timers",
			req: &locker.LockRequest{
				User:            "alice",
				Uid:             1000,
				UnlockTime:      durationpb.New(time.Hour),
				UnlockAfterIdle: durationpb.New(10 * time.Minute),
			},
			wantCode:       codes.OK,
			wantUnlockTime: now.Add(time.Hour),
			wantIdle:       10 * time.Minute,
		},
		{
			name:     "zero unlock time ignored",
			req:      &locker.LockRequest{User: "alice", UnlockTime: durationpb.New(0)},
			wantCode: codes.OK,
		},
		{
			name:     "already locked",
			req:      &locker.LockRequest{User: "bob", Uid: 1001},
			lockErr:  &controller.AlreadyLockedError{User: "alice", UID: 1000},
			wantCode: codes.FailedPrecondition,
			wantMsg:  "already locked by alice (uid 1000)",
		},
		{
			name:     "corrupt lockfile",
			req:      &locker.LockRequest{User: "bob", Uid: 1001},
			lockErr:  &controller.AlreadyLockedError{Corrupt: true},
			wantCode: codes.FailedPrecondition,
			wantMsg:  "unreadable lockfile",
		},
		{
			name:     "write failure is not leaked",
			req:      &locker.LockRequest{User: "alice"},
			lockErr:  errors.New("write lockfile: /var/lock/locker.lock: read-only file system"),
			wantCode: codes.Internal,
			wantMsg:  "internal error",
		},
		{
			name:     "nil request",
			req:      nil,
			wantCode: codes.InvalidArgument,
		},
		{
			name:     "empty user",
			req:      &locker.LockRequest{Uid: 1000},
			wantCode: codes.InvalidArgument,
			wantMsg:  "user is required",
		},
		{
			name:     "negative uid",
			req:      &locker.LockRequest{User: "alice", Uid: -1},
			wantCode: codes.InvalidArgument,
			wantMsg:  "uid must not be negative",
		},
		{
			name:     "uid zero allowed",
			req:      &locker.LockRequest{User: "root", Uid: 0},
			wantCode: codes.OK,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := &fakeController{lockErr: tt.lockErr}
			srv := NewLockerServiceServer(ctrl, nil, WithClock(func() time.Time { return now }))

			resp, err := srv.Lock(context.Background(), tt.req)
			if got := status.Code(err); got != tt.wantCode {
				t.Fatalf("Lock() code = %v, want %v (err = %v)", got, tt.wantCode, err)
			}
			if tt.wantMsg != "" && !strings.Contains(status.Convert(err).Message(), tt.wantMsg) {
				t.Errorf("Lock() message = %q, want it to contain %q", status.Convert(err).Message(), tt.wantMsg)
			}
			if tt.wantCode != codes.OK {
				if resp != nil {
					t.Errorf("Lock() response = %v, want nil on error", resp)
				}
				if tt.wantCode == codes.InvalidArgument && ctrl.locked != nil {
					t.Error("controller Lock was called for an invalid request")
				}
				return
			}

			if !resp.GetSuccess() {
				t.Errorf("Lock() success = false, want true")
			}
			lf := ctrl.locked
			if lf == nil {
				t.Fatal("controller Lock was not called")
			}
			if lf.User != tt.req.User || lf.UID != int(tt.req.Uid) {
				t.Errorf("lockfile user = %q/%d, want %q/%d", lf.User, lf.UID, tt.req.User, tt.req.Uid)
			}
			if !lf.LockedAt.Equal(now) {
				t.Errorf("LockedAt = %v, want %v", lf.LockedAt, now)
			}
			if !lf.UnlockTime.Equal(tt.wantUnlockTime) {
				t.Errorf("UnlockTime = %v, want %v", lf.UnlockTime, tt.wantUnlockTime)
			}
			if lf.UnlockOnIdle != tt.wantIdle {
				t.Errorf("UnlockOnIdle = %v, want %v", lf.UnlockOnIdle, tt.wantIdle)
			}
		})
	}
}

func TestUnlock(t *testing.T) {
	tests := []struct {
		name      string
		unlockErr error
		wantCode  codes.Code
	}{
		{name: "success", wantCode: codes.OK},
		{name: "not locked", unlockErr: controller.ErrNotLocked, wantCode: codes.FailedPrecondition},
		{name: "remove failure", unlockErr: errors.New("remove lockfile: permission denied"), wantCode: codes.Internal},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := NewLockerServiceServer(&fakeController{unlockErr: tt.unlockErr}, nil)
			resp, err := srv.Unlock(context.Background(), &locker.UnlockRequest{})
			if got := status.Code(err); got != tt.wantCode {
				t.Fatalf("Unlock() code = %v, want %v (err = %v)", got, tt.wantCode, err)
			}
			if tt.wantCode == codes.OK && !resp.GetSuccess() {
				t.Error("Unlock() success = false, want true")
			}
		})
	}
}

func TestStatus(t *testing.T) {
	tests := []struct {
		name      string
		ctrl      *fakeController
		wantCode  codes.Code
		wantState locker.StatusResponse_LockState
		wantUser  string
	}{
		{
			name:      "unlocked",
			ctrl:      &fakeController{status: lock.StatusUnlocked},
			wantState: locker.StatusResponse_UNLOCKED,
		},
		{
			name:      "locked",
			ctrl:      &fakeController{status: lock.StatusLocked, lockfile: &lock.LockFile{User: "alice", UID: 1000}},
			wantState: locker.StatusResponse_LOCKED,
			wantUser:  "alice",
		},
		{
			name:      "unknown",
			ctrl:      &fakeController{status: lock.StatusUnknown},
			wantState: locker.StatusResponse_UNKNOWN,
		},
		{
			name:     "locked without lockfile",
			ctrl:     &fakeController{status: lock.StatusLocked},
			wantCode: codes.Internal,
		},
		{
			name:     "error",
			ctrl:     &fakeController{statusErr: errors.New("boom")},
			wantCode: codes.Internal,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := NewLockerServiceServer(tt.ctrl, nil)
			resp, err := srv.Status(context.Background(), &locker.StatusRequest{})
			if got := status.Code(err); got != tt.wantCode {
				t.Fatalf("Status() code = %v, want %v (err = %v)", got, tt.wantCode, err)
			}
			if err != nil {
				return
			}
			if resp.GetState() != tt.wantState || resp.GetUser() != tt.wantUser {
				t.Errorf("Status() = %v/%q, want %v/%q", resp.GetState(), resp.GetUser(), tt.wantState, tt.wantUser)
			}
		})
	}
}

func TestEmail(t *testing.T) {
	tests := []struct {
		name      string
		ctrl      *fakeController
		wantCode  codes.Code
		wantEmail string
	}{
		{name: "found", ctrl: &fakeController{email: "alice@example.com"}, wantEmail: "alice@example.com"},
		{name: "lookup failure", ctrl: &fakeController{emailErr: errors.New("failed to run dbus-send: secret detail")}, wantCode: codes.Internal},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := NewLockerServiceServer(tt.ctrl, nil)
			resp, err := srv.Email(context.Background(), &locker.EmailRequest{Username: "alice"})
			if got := status.Code(err); got != tt.wantCode {
				t.Fatalf("Email() code = %v, want %v (err = %v)", got, tt.wantCode, err)
			}
			if err != nil && strings.Contains(status.Convert(err).Message(), "secret detail") {
				t.Errorf("Email() leaked internal detail: %q", status.Convert(err).Message())
			}
			if resp.GetEmail() != tt.wantEmail || resp.GetFound() != (tt.wantEmail != "") {
				t.Errorf("Email() = %q/%v, want %q", resp.GetEmail(), resp.GetFound(), tt.wantEmail)
			}
		})
	}
}
