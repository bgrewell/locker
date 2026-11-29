package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	locker "locker/api/go"
	"locker/internal/lock"
	"locker/internal/nss"
	"locker/internal/peercred"
	"locker/internal/session"
	"locker/internal/termtext"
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
	corrupt   bool
	email     string

	locked     *lock.LockFile
	unlocked   bool
	emailedFor string
}

var _ controller.LockController = (*fakeController)(nil)

func (f *fakeController) Start() error { return nil }
func (f *fakeController) Stop() error  { return nil }
func (f *fakeController) Lock(lf *lock.LockFile) error {
	f.locked = lf
	return f.lockErr
}
func (f *fakeController) Unlock() error { return f.UnlockIf(nil) }

// UnlockIf mimics the controller: it fails with ErrNotLocked when neither a lockfile nor a corrupt lock is set,
// and otherwise runs check against a copy of the lockfile (nil for a corrupt lock).
func (f *fakeController) UnlockIf(check controller.UnlockCheck) error {
	if f.lockfile == nil && !f.corrupt {
		return controller.ErrNotLocked
	}
	if check != nil {
		var cur *lock.LockFile
		if f.lockfile != nil {
			cp := *f.lockfile
			cur = &cp
		}
		if err := check(cur); err != nil {
			return err
		}
	}
	if f.unlockErr != nil {
		return f.unlockErr
	}
	f.unlocked = true
	return nil
}
func (f *fakeController) Status() (lock.LockStatus, *lock.LockFile, error) {
	return f.status, f.lockfile, f.statusErr
}
func (f *fakeController) Authorize() error { return nil }
func (f *fakeController) GetUserEmail(_ context.Context, user string) (string, error) {
	f.emailedFor = user
	return f.email, f.emailErr
}

// Test identities. alice and bob are in the locker group, eve is not, and uid 4242 has no account.
const (
	uidRoot    = 0
	uidAlice   = 1000
	uidBob     = 1001
	uidEve     = 1002
	uidUnknown = 4242
	uidBroken  = 4343 // user lookup fails
	uidDup     = 4444 // user name resolves back to another uid

	pidRoot      = 50
	pidAlice     = 100
	pidBob       = 101
	pidEve       = 102
	pidCron      = 200 // not in a session
	pidBobInA    = 300 // bob's process in alice's session (su)
	pidClosing   = 400 // alice's process in a closing session
	pidGone      = 500 // session no longer known to logind
	pidBrokenSes = 600 // session lookup fails
	pidAliceC    = 700 // alice on a console session "c2"
	pidRootInA   = 900 // root (sudo) in alice's session "3"
	pidRootClose = 901 // root (sudo) in alice's closing session "6"
	pidRootGone  = 902 // root (sudo) in a session logind no longer knows
	pidRootDeskA = 903 // root (sudo) in alice's desktop terminal, under user@1000.service
	pidRootMgr0  = 904 // root under its own user manager, user@0.service
	pidRootBadMg = 905 // root whose user manager lookup fails
)

// errLookup is the infrastructure failure returned by the broken fakes.
var errLookup = errors.New("lookup failed: secret detail")

// testIdentity returns server options that resolve the test identities without NSS, /proc or logind.
func testIdentity() []Option {
	users := map[uint32]string{uidRoot: "root", uidAlice: "alice", uidBob: "bob", uidEve: "eve"}
	groups := map[uint32][]string{
		uidRoot: {"root"}, uidAlice: {"alice", "locker"}, uidBob: {"bob", "sudo", "locker"}, uidEve: {"eve", "users"},
	}
	sessions := map[int32]string{
		pidRoot: "c1", pidAlice: "3", pidBob: "4", pidEve: "5", pidBobInA: "3", pidClosing: "6", pidGone: "7",
		pidAliceC: "c2", pidRootInA: "3", pidRootClose: "6", pidRootGone: "7",
	}
	infos := map[string]session.Info{
		"c1": {State: "active", UID: uidRoot, TTY: "tty1"},
		"3":  {State: "active", UID: uidAlice, TTY: "pts/1"},
		"4":  {State: "active", UID: uidBob, TTY: "pts/2"},
		"5":  {State: "online", UID: uidEve, TTY: "pts/3"},
		"6":  {State: "closing", UID: uidAlice, TTY: "pts/4"},
		"c2": {State: "active", UID: uidAlice},
	}
	return []Option{
		WithUserName(func(_ context.Context, uid uint32) (string, error) {
			if uid == uidBroken {
				return "", errLookup
			}
			if uid == uidDup {
				return "", fmt.Errorf("%w: secret detail", nss.ErrIdentityMismatch)
			}
			if name, ok := users[uid]; ok {
				return name, nil
			}
			return "", fmt.Errorf("passwd %d: %w", uid, nss.ErrNotFound)
		}),
		WithGroups(func(_ context.Context, uid uint32) ([]string, error) {
			if g, ok := groups[uid]; ok {
				return g, nil
			}
			return nil, errLookup
		}),
		WithSessionOf(func(_ context.Context, pid int32) (string, error) {
			if pid == pidBrokenSes {
				return "", errLookup
			}
			if id, ok := sessions[pid]; ok {
				return id, nil
			}
			return "", session.ErrNoSession
		}),
		WithManagerUID(func(_ context.Context, pid int32) (uint32, error) {
			switch pid {
			case pidRootDeskA:
				return uidAlice, nil
			case pidRootMgr0:
				return uidRoot, nil
			case pidRootBadMg:
				return 0, errLookup
			}
			return 0, session.ErrNoSession
		}),
		// By default nobody has a session to fall back on; TestLockSession overrides this.
		WithUserSession(func(_ context.Context, uid uint32) (string, error) {
			return "", fmt.Errorf("%w: uid %d", session.ErrNoSession, uid)
		}),
		WithSessionQuery(func(_ context.Context, id string) (session.Info, error) {
			if info, ok := infos[id]; ok {
				return info, nil
			}
			return session.Info{}, fmt.Errorf("%w: %s", session.ErrSessionNotFound, id)
		}),
	}
}

// newTestServer returns a server over ctrl that resolves the test identities, adjusted by opts.
func newTestServer(ctrl controller.LockController, opts ...Option) *LockerServiceServerImpl {
	all := append(testIdentity(), opts...)
	return NewLockerServiceServer(ctrl, nil, all...).(*LockerServiceServerImpl)
}

// as returns a context for an RPC from the process pid running as uid.
func as(uid uint32, pid int32) context.Context {
	return peercred.NewContext(context.Background(), peercred.Creds{UID: uid, GID: uid, PID: pid})
}

// foreignPeer returns a context whose peer was authenticated by other transport credentials.
func foreignPeer() context.Context {
	return peer.NewContext(context.Background(), &peer.Peer{AuthInfo: credentials.TLSInfo{}})
}

// callers used by the authorization matrices.
var (
	ctxRoot    = as(uidRoot, pidRoot)
	ctxAlice   = as(uidAlice, pidAlice)
	ctxBob     = as(uidBob, pidBob)
	ctxEve     = as(uidEve, pidEve)
	ctxUnknown = as(uidUnknown, pidCron)
	ctxBroken  = as(uidBroken, pidCron)
)

func checkCode(t *testing.T, rpc string, err error, want codes.Code, wantMsg string) {
	t.Helper()
	if got := status.Code(err); got != want {
		t.Fatalf("%s() code = %v, want %v (err = %v)", rpc, got, want, err)
	}
	msg := status.Convert(err).Message()
	if wantMsg != "" && !strings.Contains(msg, wantMsg) {
		t.Errorf("%s() message = %q, want it to contain %q", rpc, msg, wantMsg)
	}
	if strings.Contains(msg, "secret detail") {
		t.Errorf("%s() leaked internal detail: %q", rpc, msg)
	}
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
			srv := newTestServer(&fakeController{})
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

func TestNewLockerServiceServerDefaults(t *testing.T) {
	srv := NewLockerServiceServer(&fakeController{}, nil,
		WithUserName(nil), WithGroups(nil), WithSessionOf(nil), WithSessionQuery(nil), WithUserSession(nil), WithManagerUID(nil), WithLockerGroup(""),
		WithClock(nil)).(*LockerServiceServerImpl)
	if srv.userName == nil || srv.groups == nil || srv.sessionOf == nil || srv.querySession == nil || srv.userSession == nil || srv.managerUID == nil || srv.now == nil {
		t.Fatal("nil options must not clear the defaults")
	}
	if srv.lockerGroup != DefaultLockerGroup {
		t.Errorf("lockerGroup = %q, want %q", srv.lockerGroup, DefaultLockerGroup)
	}
}

func TestLock(t *testing.T) {
	now := time.Date(2026, 5, 1, 9, 30, 0, 0, time.UTC)

	tests := []struct {
		name           string
		ctx            context.Context
		req            *locker.LockRequest
		lockErr        error
		wantCode       codes.Code
		wantMsg        string
		wantUser       string
		wantUID        int
		wantSession    string
		wantTTY        string
		wantUnlockTime time.Time
		wantIdle       time.Duration
	}{
		{
			name: "success without timers", ctx: ctxAlice, req: &locker.LockRequest{},
			wantUser: "alice", wantUID: uidAlice, wantSession: "3", wantTTY: "pts/1",
		},
		{
			name: "success with timers", ctx: ctxAlice,
			req: &locker.LockRequest{
				UnlockTime:      durationpb.New(time.Hour),
				UnlockAfterIdle: durationpb.New(10 * time.Minute),
			},
			wantUser: "alice", wantUID: uidAlice, wantSession: "3", wantTTY: "pts/1",
			wantUnlockTime: now.Add(time.Hour), wantIdle: 10 * time.Minute,
		},
		{
			name: "request identity is ignored", ctx: ctxAlice,
			req:      &locker.LockRequest{User: "root", Uid: 0, SessionId: "99", Tty: "pts/9", UnlockOnExit: true},
			wantUser: "alice", wantUID: uidAlice, wantSession: "3", wantTTY: "pts/1",
		},
		{
			name: "negative request uid is ignored", ctx: ctxAlice, req: &locker.LockRequest{Uid: -1},
			wantUser: "alice", wantUID: uidAlice, wantSession: "3", wantTTY: "pts/1",
		},
		{
			name: "zero unlock time ignored", ctx: ctxAlice, req: &locker.LockRequest{UnlockTime: durationpb.New(0)},
			wantUser: "alice", wantUID: uidAlice, wantSession: "3", wantTTY: "pts/1",
		},
		{
			name: "session without tty", ctx: as(uidAlice, pidAliceC), req: &locker.LockRequest{UnlockOnExit: true},
			wantUser: "alice", wantUID: uidAlice, wantSession: "c2",
		},
		{
			name: "root", ctx: ctxRoot, req: &locker.LockRequest{UnlockOnExit: true},
			wantUser: "root", wantUID: uidRoot, wantSession: "c1", wantTTY: "tty1",
		},
		{
			name: "already locked", ctx: ctxBob, req: &locker.LockRequest{},
			lockErr:  &controller.AlreadyLockedError{User: "alice", UID: 1000},
			wantCode: codes.FailedPrecondition, wantMsg: "already locked by alice (uid 1000)",
		},
		{
			name: "corrupt lockfile", ctx: ctxBob, req: &locker.LockRequest{},
			lockErr:  &controller.AlreadyLockedError{Corrupt: true},
			wantCode: codes.FailedPrecondition, wantMsg: "unreadable lockfile",
		},
		{
			name: "write failure is not leaked", ctx: ctxAlice, req: &locker.LockRequest{},
			lockErr:  errors.New("write lockfile: /var/lock/locker.lock: read-only file system"),
			wantCode: codes.Internal, wantMsg: "internal error",
		},
		{name: "nil request", ctx: ctxAlice, req: nil, wantCode: codes.InvalidArgument},
		{
			name: "negative unlock time", ctx: ctxAlice, req: &locker.LockRequest{UnlockTime: durationpb.New(-time.Minute)},
			wantCode: codes.InvalidArgument, wantMsg: "unlock time must not be negative",
		},
		{
			name: "negative idle time", ctx: ctxAlice, req: &locker.LockRequest{UnlockAfterIdle: durationpb.New(-time.Minute)},
			wantCode: codes.InvalidArgument, wantMsg: "idle unlock time must not be negative",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := &fakeController{lockErr: tt.lockErr}
			srv := newTestServer(ctrl, WithClock(func() time.Time { return now }))

			resp, err := srv.Lock(tt.ctx, tt.req)
			checkCode(t, "Lock", err, tt.wantCode, tt.wantMsg)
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
			if lf.User != tt.wantUser || lf.UID != tt.wantUID {
				t.Errorf("lockfile holder = %q/%d, want %q/%d", lf.User, lf.UID, tt.wantUser, tt.wantUID)
			}
			if lf.Session != tt.wantSession || lf.TTY != tt.wantTTY {
				t.Errorf("lockfile session = %q/%q, want %q/%q", lf.Session, lf.TTY, tt.wantSession, tt.wantTTY)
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

// TestLockAuthorization covers who may lock: root and members of the locker group.
func TestLockAuthorization(t *testing.T) {
	tests := []struct {
		name     string
		ctx      context.Context
		opts     []Option
		wantCode codes.Code
		wantMsg  string
	}{
		{name: "root", ctx: ctxRoot},
		{name: "member", ctx: ctxAlice},
		{name: "other member", ctx: ctxBob},
		{name: "non-member", ctx: ctxEve, wantCode: codes.PermissionDenied,
			wantMsg: "only root and members of the 'locker' group may lock"},
		{name: "custom group admits", ctx: ctxEve, opts: []Option{WithLockerGroup("users")}},
		{name: "custom group refuses", ctx: ctxAlice, opts: []Option{WithLockerGroup("users")},
			wantCode: codes.PermissionDenied, wantMsg: "'users' group"},
		{name: "uid without account", ctx: ctxUnknown, wantCode: codes.PermissionDenied, wantMsg: "uid 4242 has no user account"},
		{name: "user lookup failure", ctx: ctxBroken, wantCode: codes.Internal},
		{name: "ambiguous account", ctx: as(uidDup, pidCron), wantCode: codes.PermissionDenied, wantMsg: "ambiguous"},
		{name: "ambiguous account at group lookup", ctx: ctxAlice, opts: []Option{WithGroups(func(context.Context, uint32) ([]string, error) {
			return nil, fmt.Errorf("%w: secret detail", nss.ErrIdentityMismatch)
		})}, wantCode: codes.PermissionDenied, wantMsg: "ambiguous"},
		{name: "group lookup failure", ctx: ctxAlice, opts: []Option{WithGroups(func(context.Context, uint32) ([]string, error) {
			return nil, errLookup
		})}, wantCode: codes.Internal},
		{name: "unauthenticated", ctx: context.Background(), wantCode: codes.Unauthenticated},
		{name: "not a unix socket peer", ctx: foreignPeer(), wantCode: codes.Unauthenticated},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := &fakeController{}
			srv := newTestServer(ctrl, tt.opts...)
			_, err := srv.Lock(tt.ctx, &locker.LockRequest{UnlockOnExit: true})
			checkCode(t, "Lock", err, tt.wantCode, tt.wantMsg)
			if (ctrl.locked != nil) != (tt.wantCode == codes.OK) {
				t.Errorf("controller Lock called = %t, want %t", ctrl.locked != nil, tt.wantCode == codes.OK)
			}
		})
	}
}

// TestLockSession covers how the caller's session decides whether a lock may unlock on logout or when idle.
func TestLockSession(t *testing.T) {
	onExit := &locker.LockRequest{UnlockOnExit: true}
	idle := &locker.LockRequest{UnlockAfterIdle: durationpb.New(time.Minute)}
	timed := &locker.LockRequest{UnlockTime: durationpb.New(time.Hour)}
	manual := &locker.LockRequest{}

	fallback := func(id string, err error) []Option {
		return []Option{WithUserSession(func(context.Context, uint32) (string, error) { return id, err })}
	}
	ambiguous := fmt.Errorf("%w: %w", session.ErrNoSession, session.ErrAmbiguousSession)
	// fallbackFor answers the fallback lookup per uid; uids without an entry have no session.
	fallbackFor := func(byUID map[uint32]string) []Option {
		return []Option{WithUserSession(func(_ context.Context, uid uint32) (string, error) {
			if id, ok := byUID[uid]; ok {
				return id, nil
			}
			return "", fmt.Errorf("%w: uid %d", session.ErrNoSession, uid)
		})}
	}

	tests := []struct {
		name        string
		pid         int32
		uid         uint32
		req         *locker.LockRequest
		opts        []Option
		wantCode    codes.Code
		wantMsg     string
		wantSession string
		wantTTY     string
	}{
		{name: "own session", pid: pidAlice, uid: uidAlice, req: onExit, wantSession: "3", wantTTY: "pts/1"},
		{name: "no session, unlock on exit", pid: pidCron, uid: uidAlice, req: onExit,
			wantCode: codes.FailedPrecondition, wantMsg: "no login session could be determined"},
		{name: "no session hint", pid: pidCron, uid: uidAlice, req: onExit,
			wantCode: codes.FailedPrecondition, wantMsg: "--no-auto-unlock (optionally with --time-unlock or --until)"},
		{name: "outside a session scope falls back to logind's choice", pid: pidCron, uid: uidAlice, req: onExit,
			opts: fallback("3", nil), wantSession: "3", wantTTY: "pts/1"},
		{name: "fallback to a console session", pid: pidCron, uid: uidAlice, req: idle,
			opts: fallback("c2", nil), wantSession: "c2"},
		{name: "fallback with several sessions", pid: pidCron, uid: uidAlice, req: onExit,
			opts: fallback("", ambiguous), wantCode: codes.FailedPrecondition, wantMsg: "you have several open"},
		{name: "fallback lookup failure", pid: pidCron, uid: uidAlice, req: onExit,
			opts: fallback("", errLookup), wantCode: codes.Internal},
		{name: "fallback session owned by another user", pid: pidCron, uid: uidAlice, req: onExit,
			opts: fallback("4", nil), wantCode: codes.FailedPrecondition, wantMsg: "another user's session"},
		{name: "fallback to a closing session", pid: pidCron, uid: uidAlice, req: onExit,
			opts: fallback("6", nil), wantCode: codes.FailedPrecondition, wantMsg: "your login session is closing"},
		{name: "fallback not needed for a manual lock", pid: pidCron, uid: uidAlice, req: manual,
			opts: fallback("", errLookup)},
		{name: "root in a user's session", pid: pidRootInA, uid: uidRoot, req: onExit,
			wantSession: "3", wantTTY: "pts/1"},
		{name: "root in a user's closing session", pid: pidRootClose, uid: uidRoot, req: onExit,
			wantCode: codes.FailedPrecondition, wantMsg: "your login session is closing"},
		{name: "root in a vanished session", pid: pidRootGone, uid: uidRoot, req: onExit,
			wantCode: codes.FailedPrecondition, wantMsg: "no login session could be determined"},
		{name: "root fallback to another user's session", pid: pidCron, uid: uidRoot, req: onExit,
			opts: fallback("3", nil), wantCode: codes.FailedPrecondition, wantMsg: "another user's session"},
		{name: "sudo from a user's desktop terminal", pid: pidRootDeskA, uid: uidRoot, req: onExit,
			opts: fallbackFor(map[uint32]string{uidAlice: "3"}), wantSession: "3", wantTTY: "pts/1"},
		{name: "sudo from a desktop terminal uses that user, not root", pid: pidRootDeskA, uid: uidRoot, req: onExit,
			opts: fallbackFor(map[uint32]string{uidRoot: "c1"}), wantCode: codes.FailedPrecondition,
			wantMsg: "no login session could be determined"},
		{name: "sudo from a desktop terminal, closing session", pid: pidRootDeskA, uid: uidRoot, req: onExit,
			opts: fallbackFor(map[uint32]string{uidAlice: "6"}), wantCode: codes.FailedPrecondition,
			wantMsg: "your login session is closing"},
		{name: "sudo from a desktop terminal, vanished session", pid: pidRootDeskA, uid: uidRoot, req: onExit,
			opts: fallbackFor(map[uint32]string{uidAlice: "7"}), wantCode: codes.FailedPrecondition,
			wantMsg: "no login session could be determined"},
		{name: "sudo from a desktop terminal, session of a third user", pid: pidRootDeskA, uid: uidRoot, req: onExit,
			opts: fallbackFor(map[uint32]string{uidAlice: "4"}), wantCode: codes.FailedPrecondition,
			wantMsg: "another user's session"},
		{name: "sudo from a desktop terminal, several sessions", pid: pidRootDeskA, uid: uidRoot, req: onExit,
			opts: fallback("", ambiguous), wantCode: codes.FailedPrecondition, wantMsg: "you have several open"},
		{name: "root under its own user manager", pid: pidRootMgr0, uid: uidRoot, req: onExit,
			opts: fallbackFor(map[uint32]string{uidRoot: "c1"}), wantSession: "c1", wantTTY: "tty1"},
		{name: "root user manager lookup failure", pid: pidRootBadMg, uid: uidRoot, req: onExit, wantCode: codes.Internal},
		{name: "non-root under another user's manager keeps its own fallback", pid: pidRootDeskA, uid: uidBob, req: onExit,
			opts: fallbackFor(map[uint32]string{uidAlice: "3", uidBob: "4"}), wantSession: "4", wantTTY: "pts/2"},
		{name: "no session, idle unlock", pid: pidCron, uid: uidAlice, req: idle,
			wantCode: codes.FailedPrecondition, wantMsg: "--no-auto-unlock"},
		{name: "no session, time unlock", pid: pidCron, uid: uidAlice, req: timed},
		{name: "no session, manual unlock", pid: pidCron, uid: uidAlice, req: manual},
		{name: "another user's session, unlock on exit", pid: pidBobInA, uid: uidBob, req: onExit,
			wantCode: codes.FailedPrecondition, wantMsg: "another user's session"},
		{name: "another user's session, time unlock", pid: pidBobInA, uid: uidBob, req: timed},
		{name: "closing session", pid: pidClosing, uid: uidAlice, req: onExit,
			wantCode: codes.FailedPrecondition, wantMsg: "your login session is closing (you are logging out)"},
		{name: "session unknown to logind", pid: pidGone, uid: uidAlice, req: idle,
			wantCode: codes.FailedPrecondition, wantMsg: "no login session could be determined"},
		{name: "session lookup failure", pid: pidBrokenSes, uid: uidAlice, req: onExit, wantCode: codes.Internal},
		{name: "session lookup failure, manual unlock", pid: pidBrokenSes, uid: uidAlice, req: manual},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := &fakeController{}
			srv := newTestServer(ctrl, tt.opts...)
			_, err := srv.Lock(as(tt.uid, tt.pid), tt.req)
			checkCode(t, "Lock", err, tt.wantCode, tt.wantMsg)
			if tt.wantCode != codes.OK {
				if ctrl.locked != nil {
					t.Error("controller Lock was called")
				}
				return
			}
			if ctrl.locked.Session != tt.wantSession || ctrl.locked.TTY != tt.wantTTY {
				t.Errorf("lockfile session = %q/%q, want %q/%q", ctrl.locked.Session, ctrl.locked.TTY, tt.wantSession, tt.wantTTY)
			}
			if ctrl.locked.UID != int(tt.uid) {
				t.Errorf("lockfile uid = %d, want the caller %d", ctrl.locked.UID, tt.uid)
			}
			if tt.wantSession == "" && ctrl.locked.TTY != "" {
				t.Errorf("lockfile tty = %q without a session", ctrl.locked.TTY)
			}
		})
	}
}

func TestLockSanitizes(t *testing.T) {
	tests := []struct {
		name       string
		holder     string
		req        *locker.LockRequest
		wantCode   codes.Code
		wantMsg    string
		wantUser   string
		wantReason string
		wantEmail  string
		wantUsers  []string
		wantGroups []string
	}{
		{
			name:     "clean values kept",
			req:      &locker.LockRequest{Reason: "kernel tests", Email: "alice@example.com", AllowedUsers: []string{"tom"}, AllowedGroups: []string{"devs"}},
			wantUser: "alice", wantReason: "kernel tests", wantEmail: "alice@example.com",
			wantUsers: []string{"tom"}, wantGroups: []string{"devs"},
		},
		{
			name:       "control characters stripped",
			holder:     "alice\x1b[31m",
			req:        &locker.LockRequest{Reason: "\x1b[2Jred\r\nLocked by: root\x07", Email: "a@b.c\u202e"},
			wantUser:   "alice",
			wantReason: "red  Locked by: root",
			wantEmail:  "a@b.c",
		},
		{
			name:       "reason and email capped",
			req:        &locker.LockRequest{Reason: strings.Repeat("r", 1000), Email: strings.Repeat("e", 1000)},
			wantUser:   "alice",
			wantReason: strings.Repeat("r", termtext.MaxReasonRunes),
			wantEmail:  strings.Repeat("e", termtext.MaxEmailRunes),
		},
		{
			name:      "blank entries dropped and names trimmed",
			req:       &locker.LockRequest{AllowedUsers: []string{"", " tom ", "  "}, AllowedGroups: []string{""}},
			wantUser:  "alice",
			wantUsers: []string{"tom"},
		},
		{
			name:      "name at limit accepted",
			req:       &locker.LockRequest{AllowedUsers: []string{strings.Repeat("u", termtext.MaxUserRunes)}},
			wantUser:  "alice",
			wantUsers: []string{strings.Repeat("u", termtext.MaxUserRunes)},
		},
		{
			name:     "control-only holder rejected",
			holder:   "\x1b[2J\x07",
			req:      &locker.LockRequest{},
			wantCode: codes.InvalidArgument,
			wantMsg:  "only control characters",
		},
		{
			name:     "over-long holder rejected",
			holder:   strings.Repeat("u", termtext.MaxUserRunes+1),
			req:      &locker.LockRequest{},
			wantCode: codes.InvalidArgument,
			wantMsg:  "the limit is 64",
		},
		{
			name:     "over-long allowed user rejected",
			req:      &locker.LockRequest{AllowedUsers: []string{strings.Repeat("u", termtext.MaxUserRunes+1)}},
			wantCode: codes.InvalidArgument,
			wantMsg:  "allowed user name is 65 characters long",
		},
		{
			name:     "control-only allowed group rejected",
			req:      &locker.LockRequest{AllowedGroups: []string{"devs", "\x1b[0m"}},
			wantCode: codes.InvalidArgument,
			wantMsg:  "allowed group name contains only control characters",
		},
		{
			name:     "too many allowed users rejected",
			req:      &locker.LockRequest{AllowedUsers: make([]string, maxListEntries+1)},
			wantCode: codes.InvalidArgument,
			wantMsg:  "too many allowed users",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := &fakeController{}
			var opts []Option
			if tt.holder != "" {
				opts = append(opts, WithUserName(func(context.Context, uint32) (string, error) { return tt.holder, nil }),
					WithGroups(func(context.Context, uint32) ([]string, error) { return []string{"locker"}, nil }))
			}
			srv := newTestServer(ctrl, opts...)
			_, err := srv.Lock(ctxAlice, tt.req)
			checkCode(t, "Lock", err, tt.wantCode, tt.wantMsg)
			if tt.wantCode != codes.OK {
				if ctrl.locked != nil {
					t.Error("controller Lock was called for an invalid request")
				}
				return
			}
			lf := ctrl.locked
			if lf.User != tt.wantUser || lf.Reason != tt.wantReason || lf.Email != tt.wantEmail {
				t.Errorf("lockfile = %q/%q/%q, want %q/%q/%q", lf.User, lf.Reason, lf.Email, tt.wantUser, tt.wantReason, tt.wantEmail)
			}
			if !slices.Equal(lf.AllowedUsers, tt.wantUsers) || !slices.Equal(lf.AllowedGroups, tt.wantGroups) {
				t.Errorf("allowed = %q/%q, want %q/%q", lf.AllowedUsers, lf.AllowedGroups, tt.wantUsers, tt.wantGroups)
			}
		})
	}
}

// TestUnlockAuthorization covers who may unlock: the holder and root, and only root for an unreadable lockfile.
func TestUnlockAuthorization(t *testing.T) {
	held := func() *fakeController {
		return &fakeController{lockfile: &lock.LockFile{User: "alice", UID: uidAlice}}
	}
	tests := []struct {
		name     string
		ctx      context.Context
		ctrl     *fakeController
		wantCode codes.Code
		wantMsg  string
	}{
		{name: "root", ctx: ctxRoot, ctrl: held()},
		{name: "holder", ctx: ctxAlice, ctrl: held()},
		{name: "holder from another session", ctx: as(uidAlice, pidCron), ctrl: held()},
		{name: "non-holder member", ctx: ctxBob, ctrl: held(), wantCode: codes.PermissionDenied,
			wantMsg: "the lock is held by alice (uid 1000); only they or root can unlock it"},
		{name: "non-member", ctx: ctxEve, ctrl: held(), wantCode: codes.PermissionDenied, wantMsg: "held by alice"},
		{name: "uid without account", ctx: ctxUnknown, ctrl: held(), wantCode: codes.PermissionDenied},
		{name: "holder whose account vanished", ctx: ctxUnknown,
			ctrl: &fakeController{lockfile: &lock.LockFile{User: "ghost", UID: uidUnknown}}},
		{name: "unauthenticated", ctx: context.Background(), ctrl: held(), wantCode: codes.Unauthenticated},
		{name: "not a unix socket peer", ctx: foreignPeer(), ctrl: held(), wantCode: codes.Unauthenticated},
		{name: "corrupt lock, root", ctx: ctxRoot, ctrl: &fakeController{corrupt: true}},
		{name: "corrupt lock, member", ctx: ctxAlice, ctrl: &fakeController{corrupt: true},
			wantCode: codes.PermissionDenied, wantMsg: "only root can clear it"},
		{name: "not locked", ctx: ctxAlice, ctrl: &fakeController{}, wantCode: codes.FailedPrecondition,
			wantMsg: "not locked"},
		{name: "remove failure", ctx: ctxAlice,
			ctrl:     &fakeController{lockfile: &lock.LockFile{User: "alice", UID: uidAlice}, unlockErr: errors.New("remove: secret detail")},
			wantCode: codes.Internal},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newTestServer(tt.ctrl)
			resp, err := srv.Unlock(tt.ctx, &locker.UnlockRequest{})
			checkCode(t, "Unlock", err, tt.wantCode, tt.wantMsg)
			if tt.wantCode == codes.OK && !resp.GetSuccess() {
				t.Error("Unlock() success = false, want true")
			}
			if tt.ctrl.unlocked != (tt.wantCode == codes.OK) {
				t.Errorf("unlocked = %t, want %t", tt.ctrl.unlocked, tt.wantCode == codes.OK)
			}
		})
	}
}

func TestStatus(t *testing.T) {
	tests := []struct {
		name      string
		ctx       context.Context
		ctrl      *fakeController
		wantCode  codes.Code
		wantState locker.StatusResponse_LockState
		wantUser  string
	}{
		{
			name:      "unlocked",
			ctx:       ctxAlice,
			ctrl:      &fakeController{status: lock.StatusUnlocked},
			wantState: locker.StatusResponse_UNLOCKED,
		},
		{
			name:      "locked",
			ctx:       ctxAlice,
			ctrl:      &fakeController{status: lock.StatusLocked, lockfile: &lock.LockFile{User: "alice", UID: 1000}},
			wantState: locker.StatusResponse_LOCKED,
			wantUser:  "alice",
		},
		{
			name:      "unknown",
			ctx:       ctxAlice,
			ctrl:      &fakeController{status: lock.StatusUnknown},
			wantState: locker.StatusResponse_UNKNOWN,
		},
		{
			name:     "locked without lockfile",
			ctx:      ctxAlice,
			ctrl:     &fakeController{status: lock.StatusLocked},
			wantCode: codes.Internal,
		},
		{
			name:     "error",
			ctx:      ctxAlice,
			ctrl:     &fakeController{statusErr: errors.New("boom")},
			wantCode: codes.Internal,
		},
		{name: "root", ctx: ctxRoot, ctrl: &fakeController{status: lock.StatusUnlocked}, wantState: locker.StatusResponse_UNLOCKED},
		{name: "non-member", ctx: ctxEve, ctrl: &fakeController{status: lock.StatusUnlocked}, wantState: locker.StatusResponse_UNLOCKED},
		{name: "uid without account", ctx: ctxUnknown, ctrl: &fakeController{status: lock.StatusUnlocked},
			wantState: locker.StatusResponse_UNLOCKED},
		{name: "unauthenticated", ctx: context.Background(), ctrl: &fakeController{status: lock.StatusUnlocked},
			wantCode: codes.Unauthenticated},
		{name: "not a unix socket peer", ctx: foreignPeer(), ctrl: &fakeController{status: lock.StatusUnlocked},
			wantCode: codes.Unauthenticated},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newTestServer(tt.ctrl)
			resp, err := srv.Status(tt.ctx, &locker.StatusRequest{})
			checkCode(t, "Status", err, tt.wantCode, "")
			if err != nil {
				return
			}
			if resp.GetState() != tt.wantState || resp.GetUser() != tt.wantUser {
				t.Errorf("Status() = %v/%q, want %v/%q", resp.GetState(), resp.GetUser(), tt.wantState, tt.wantUser)
			}
		})
	}
}

func TestStatusPopulatesFields(t *testing.T) {
	now := time.Date(2026, 5, 1, 9, 30, 0, 0, time.UTC)
	lockedAt := now.Add(-2 * time.Hour)

	tests := []struct {
		name string
		lf   *lock.LockFile
		want *locker.StatusResponse
	}{
		{
			name: "every field",
			lf: &lock.LockFile{
				User: "alice", UID: 1000, TTY: "pts/1", Session: "42",
				AllowedUsers: []string{"tom"}, AllowedGroups: []string{"devs"},
				Reason: "kernel tests", Email: "alice@example.com", UnlockOnExit: true,
				UnlockTime: now.Add(90 * time.Minute), UnlockOnIdle: 15 * time.Minute, LockedAt: lockedAt,
			},
			want: &locker.StatusResponse{
				State: locker.StatusResponse_LOCKED, User: "alice", Uid: 1000, Tty: "pts/1", SessionId: "42",
				AllowedUsers: []string{"tom"}, AllowedGroups: []string{"devs"},
				Reason: "kernel tests", Email: "alice@example.com", UnlockOnExit: true,
				UnlockTime:      durationpb.New(90 * time.Minute),
				UnlockAfterIdle: durationpb.New(15 * time.Minute),
				LockedAt:        timestamppb.New(lockedAt),
			},
		},
		{
			name: "optional fields unset",
			lf:   &lock.LockFile{User: "alice", UID: 1000},
			want: &locker.StatusResponse{State: locker.StatusResponse_LOCKED, User: "alice", Uid: 1000},
		},
		{
			name: "past unlock time clamps to zero",
			lf:   &lock.LockFile{User: "alice", UnlockTime: now.Add(-time.Minute)},
			want: &locker.StatusResponse{State: locker.StatusResponse_LOCKED, User: "alice", UnlockTime: durationpb.New(0)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := &fakeController{status: lock.StatusLocked, lockfile: tt.lf}
			srv := newTestServer(ctrl, WithClock(func() time.Time { return now }))
			got, err := srv.Status(ctxEve, &locker.StatusRequest{})
			if err != nil {
				t.Fatalf("Status() error = %v", err)
			}
			if !proto.Equal(got, tt.want) {
				t.Errorf("Status() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestEmail covers whose address a caller may look up: their own, or anyone's for root.
func TestEmail(t *testing.T) {
	tests := []struct {
		name      string
		ctx       context.Context
		username  string
		ctrl      *fakeController
		wantCode  codes.Code
		wantMsg   string
		wantFor   string
		wantEmail string
	}{
		{name: "own address implied", ctx: ctxAlice, ctrl: &fakeController{email: "alice@example.com"},
			wantFor: "alice", wantEmail: "alice@example.com"},
		{name: "own address named", ctx: ctxAlice, username: "alice", ctrl: &fakeController{email: "alice@example.com"},
			wantFor: "alice", wantEmail: "alice@example.com"},
		{name: "non-member own address", ctx: ctxEve, ctrl: &fakeController{email: "eve@example.com"},
			wantFor: "eve", wantEmail: "eve@example.com"},
		{name: "no address", ctx: ctxAlice, ctrl: &fakeController{}, wantFor: "alice"},
		{name: "root looks up another user", ctx: ctxRoot, username: "bob", ctrl: &fakeController{email: "bob@example.com"},
			wantFor: "bob", wantEmail: "bob@example.com"},
		{name: "member looks up another user", ctx: ctxAlice, username: "bob", ctrl: &fakeController{email: "bob@example.com"},
			wantCode: codes.PermissionDenied, wantMsg: "only look up your own email address"},
		{name: "non-member looks up another user", ctx: ctxEve, username: "alice", ctrl: &fakeController{},
			wantCode: codes.PermissionDenied},
		{name: "uid without account", ctx: ctxUnknown, ctrl: &fakeController{}, wantCode: codes.PermissionDenied},
		{name: "unauthenticated", ctx: context.Background(), username: "alice", ctrl: &fakeController{},
			wantCode: codes.Unauthenticated},
		{name: "not a unix socket peer", ctx: foreignPeer(), username: "alice", ctrl: &fakeController{},
			wantCode: codes.Unauthenticated},
		{name: "lookup failure", ctx: ctxAlice,
			ctrl:     &fakeController{emailErr: errors.New("failed to run dbus-send: secret detail")},
			wantCode: codes.Internal, wantFor: "alice"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newTestServer(tt.ctrl)
			resp, err := srv.Email(tt.ctx, &locker.EmailRequest{Username: tt.username})
			checkCode(t, "Email", err, tt.wantCode, tt.wantMsg)
			if tt.ctrl.emailedFor != tt.wantFor {
				t.Errorf("looked up %q, want %q", tt.ctrl.emailedFor, tt.wantFor)
			}
			if resp.GetEmail() != tt.wantEmail || resp.GetFound() != (tt.wantEmail != "") {
				t.Errorf("Email() = %q/%v, want %q", resp.GetEmail(), resp.GetFound(), tt.wantEmail)
			}
		})
	}
}

// TestEmailLookupFailureLogsWarning checks that a failed email lookup is logged as a warning, not an error: it only
// costs the lock its contact address.
func TestEmailLookupFailureLogsWarning(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	ctrl := &fakeController{emailErr: errors.New("dbus-send timed out")}
	srv := NewLockerServiceServer(ctrl, zap.New(core), testIdentity()...).(*LockerServiceServerImpl)

	_, err := srv.Email(ctxAlice, &locker.EmailRequest{})
	checkCode(t, "Email", err, codes.Internal, "")
	if n := logs.FilterLevelExact(zapcore.ErrorLevel).Len(); n != 0 {
		t.Errorf("logged %d errors, want none", n)
	}
	warns := logs.FilterLevelExact(zapcore.WarnLevel).FilterMessage("email lookup failed")
	if warns.Len() != 1 {
		t.Fatalf("logged %d \"email lookup failed\" warnings, want 1", warns.Len())
	}
	if got := warns.All()[0].ContextMap()["error"]; got != "dbus-send timed out" {
		t.Errorf("warning error field = %v, want the lookup error", got)
	}
}

func TestAuthorize(t *testing.T) {
	tests := []struct {
		name     string
		ctx      context.Context
		wantCode codes.Code
	}{
		{name: "member", ctx: ctxAlice},
		{name: "non-member", ctx: ctxEve},
		{name: "unauthenticated", ctx: context.Background(), wantCode: codes.Unauthenticated},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := newTestServer(&fakeController{}).Authorize(tt.ctx, &locker.AuthorizeRequest{Username: "x"})
			checkCode(t, "Authorize", err, tt.wantCode, "")
		})
	}
}
