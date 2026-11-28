package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	api "locker/api/go"
)

// testNow is the fixed clock used by the CLI tests.
var testNow = time.Date(2026, 5, 1, 13, 0, 0, 0, time.UTC)

// fakeClient is an api.LockerServiceClient with canned results. It records the last lock request.
type fakeClient struct {
	api.LockerServiceClient

	lockErr   error
	unlockErr error
	status    *api.StatusResponse
	statusErr error
	email     *api.EmailResponse
	emailErr  error

	lockReq  *api.LockRequest
	emailReq *api.EmailRequest
	calls    []string
}

func (f *fakeClient) Lock(_ context.Context, req *api.LockRequest, _ ...grpc.CallOption) (*api.LockResponse, error) {
	f.calls = append(f.calls, "Lock")
	f.lockReq = req
	if f.lockErr != nil {
		return nil, f.lockErr
	}
	return &api.LockResponse{Success: true, Message: "Lock acquired"}, nil
}

func (f *fakeClient) Unlock(context.Context, *api.UnlockRequest, ...grpc.CallOption) (*api.UnlockResponse, error) {
	f.calls = append(f.calls, "Unlock")
	if f.unlockErr != nil {
		return nil, f.unlockErr
	}
	return &api.UnlockResponse{Success: true}, nil
}

func (f *fakeClient) Status(context.Context, *api.StatusRequest, ...grpc.CallOption) (*api.StatusResponse, error) {
	f.calls = append(f.calls, "Status")
	if f.statusErr != nil {
		return nil, f.statusErr
	}
	if f.status == nil {
		return &api.StatusResponse{State: api.StatusResponse_UNLOCKED}, nil
	}
	return f.status, nil
}

func (f *fakeClient) Email(_ context.Context, req *api.EmailRequest, _ ...grpc.CallOption) (*api.EmailResponse, error) {
	f.calls = append(f.calls, "Email")
	f.emailReq = req
	if f.emailErr != nil {
		return nil, f.emailErr
	}
	if f.email == nil {
		return &api.EmailResponse{}, nil
	}
	return f.email, nil
}

// harness runs the CLI against a fake client and captures its output.
type harness struct {
	client     *fakeClient
	connectErr error
	connected  bool
	closed     bool
	stdout     bytes.Buffer
	stderr     bytes.Buffer
}

func newHarness(client *fakeClient) *harness {
	return &harness{client: client}
}

func (h *harness) run(args ...string) int {
	c := newCLI(
		withOutput(&h.stdout, &h.stderr),
		withClock(func() time.Time { return testNow }),
		withConnector(func(context.Context) (api.LockerServiceClient, func() error, error) {
			if h.connectErr != nil {
				return nil, nil, h.connectErr
			}
			h.connected = true
			return h.client, func() error { h.closed = true; return nil }, nil
		}),
	)
	return c.run(args)
}

func TestRunLockFlagOrder(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		wantReason string
		wantUnlock time.Duration
		wantIdle   time.Duration
		wantExit   bool
		wantUsers  []string
		wantGroups []string
	}{
		{name: "no flags", args: []string{"lock"}, wantExit: true},
		{name: "short flags after command", args: []string{"lock", "-t", "1h", "-r", "x"},
			wantReason: "x", wantUnlock: time.Hour, wantExit: true},
		{name: "long flags after command", args: []string{"lock", "--time-unlock", "90m", "--reason", "kernel tests"},
			wantReason: "kernel tests", wantUnlock: 90 * time.Minute, wantExit: true},
		{name: "equals form", args: []string{"lock", "--time-unlock=2h", "-r=x"},
			wantReason: "x", wantUnlock: 2 * time.Hour, wantExit: true},
		{name: "global flag after command", args: []string{"lock", "-v", "-r", "x"}, wantReason: "x", wantExit: true},
		{name: "no auto unlock", args: []string{"lock", "--no-auto-unlock"}},
		{name: "auto unlock false", args: []string{"lock", "-a=false"}},
		{name: "idle", args: []string{"lock", "-i", "30m"}, wantIdle: 30 * time.Minute, wantExit: true},
		{name: "until clock time", args: []string{"lock", "--until", "15:30"}, wantUnlock: 150 * time.Minute, wantExit: true},
		{name: "until clock time tomorrow", args: []string{"lock", "--until", "09:00"}, wantUnlock: 20 * time.Hour, wantExit: true},
		{name: "allowed lists", args: []string{"lock", "-u", "tom, jerry", "-u", "bob", "-g", "devs,", "-g", " ops "},
			wantUsers: []string{"tom", "jerry", "bob"}, wantGroups: []string{"devs", "ops"}, wantExit: true},
		{name: "empty allowed list", args: []string{"lock", "-u", "", "-g", ","}, wantExit: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(&fakeClient{})
			if got := h.run(tt.args...); got != exitOK {
				t.Fatalf("exit = %d, want 0; stderr:\n%s", got, h.stderr.String())
			}
			req := h.client.lockReq
			if req == nil {
				t.Fatal("Lock was not called")
			}
			if req.GetUser() != "" || req.GetUid() != 0 || req.GetTty() != "" || req.GetSessionId() != "" {
				t.Errorf("deprecated identity fields sent: %q/%d/%q/%q", req.GetUser(), req.GetUid(), req.GetTty(), req.GetSessionId())
			}
			if req.GetReason() != tt.wantReason {
				t.Errorf("reason = %q, want %q", req.GetReason(), tt.wantReason)
			}
			if got := req.GetUnlockTime().AsDuration(); got != tt.wantUnlock {
				t.Errorf("unlock time = %v, want %v", got, tt.wantUnlock)
			}
			if (req.GetUnlockTime() != nil) != (tt.wantUnlock > 0) {
				t.Errorf("unlock time set = %t, want %t", req.GetUnlockTime() != nil, tt.wantUnlock > 0)
			}
			if got := req.GetUnlockAfterIdle().AsDuration(); got != tt.wantIdle {
				t.Errorf("idle = %v, want %v", got, tt.wantIdle)
			}
			if req.GetUnlockOnExit() != tt.wantExit {
				t.Errorf("unlock on exit = %t, want %t", req.GetUnlockOnExit(), tt.wantExit)
			}
			if !slices.Equal(req.GetAllowedUsers(), tt.wantUsers) || !slices.Equal(req.GetAllowedGroups(), tt.wantGroups) {
				t.Errorf("allowed = %q/%q, want %q/%q", req.GetAllowedUsers(), req.GetAllowedGroups(), tt.wantUsers, tt.wantGroups)
			}
			if !strings.HasPrefix(h.stdout.String(), "System locked.") {
				t.Errorf("stdout = %q, want a lock confirmation", h.stdout.String())
			}
			if strings.Contains(h.stdout.String(), "RPC") {
				t.Errorf("stdout contains debug text: %q", h.stdout.String())
			}
			if !h.closed {
				t.Error("connection was not closed")
			}
		})
	}
}

func TestRunUsageErrors(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		wantStderr string
	}{
		{name: "bare", args: nil, wantStderr: "a command is required"},
		{name: "unknown command", args: []string{"frobnicate"}, wantStderr: `unknown command "frobnicate"`},
		{name: "flags before command", args: []string{"-t", "1h", "lock"}, wantStderr: "unknown flag: -t"},
		{name: "unknown flag", args: []string{"lock", "--bogus"}, wantStderr: "unknown flag: --bogus"},
		{name: "missing value", args: []string{"lock", "-t"}, wantStderr: "requires a value"},
		{name: "invalid duration", args: []string{"lock", "-t", "1 hour"}, wantStderr: `invalid --time-unlock value "1 hour"`},
		{name: "zero duration", args: []string{"lock", "-t", "0s"}, wantStderr: "must be positive"},
		{name: "negative duration", args: []string{"lock", "-t", "-5m"}, wantStderr: "must be positive"},
		{name: "invalid idle", args: []string{"lock", "-i", "soon"}, wantStderr: `invalid --idle-time-unlock value "soon"`},
		{name: "negative idle", args: []string{"lock", "--idle-time-unlock=-1h"}, wantStderr: "must be positive"},
		{name: "invalid until", args: []string{"lock", "--until", "25:00"}, wantStderr: `invalid --until value "25:00"`},
		{name: "past until", args: []string{"lock", "--until", "2026-05-01T12:00:00Z"}, wantStderr: "in the past"},
		{name: "until with time unlock", args: []string{"lock", "-t", "1h", "--until", "15:00"}, wantStderr: "cannot be used together"},
		{name: "extra argument", args: []string{"lock", "now"}, wantStderr: `unexpected argument "now"`},
		{name: "unlock extra argument", args: []string{"unlock", "now"}, wantStderr: `unexpected argument "now"`},
		{name: "status unknown flag", args: []string{"status", "--yaml"}, wantStderr: "unknown flag: --yaml"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(&fakeClient{})
			if got := h.run(tt.args...); got != exitUsage {
				t.Fatalf("exit = %d, want %d; stderr:\n%s", got, exitUsage, h.stderr.String())
			}
			if !strings.Contains(h.stderr.String(), tt.wantStderr) {
				t.Errorf("stderr = %q, want it to contain %q", h.stderr.String(), tt.wantStderr)
			}
			if !strings.Contains(h.stderr.String(), "Usage:") && !strings.Contains(h.stderr.String(), "--help' for usage") {
				t.Errorf("stderr has no usage hint: %q", h.stderr.String())
			}
			if h.stdout.Len() != 0 {
				t.Errorf("stdout = %q, want nothing", h.stdout.String())
			}
			if h.connected {
				t.Error("connected to lockerd for a usage error")
			}
		})
	}
}

func TestRunHelpAndVersion(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want []string
	}{
		{name: "root help", args: []string{"--help"}, want: []string{"locker: Lock a shared system", "lock ", "status ", "unlock ", "Exit codes:"}},
		{name: "lock help", args: []string{"lock", "--help"}, want: []string{"--time-unlock", "--until", "--no-auto-unlock",
			"Users allowed to log in while locked", "Groups whose members may log in while locked"}},
		{name: "lock help short", args: []string{"lock", "-h"}, want: []string{"--idle-time-unlock"}},
		{name: "status help", args: []string{"status", "--help"}, want: []string{"--json", "1  status only: the system is locked",
			"5  permission denied"}},
		{name: "help command", args: []string{"help", "unlock"}, want: []string{"Release your lock"}},
		{name: "version", args: []string{"--version"}, want: []string{"locker dev"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(&fakeClient{})
			if got := h.run(tt.args...); got != exitOK {
				t.Fatalf("exit = %d, want 0; stderr:\n%s", got, h.stderr.String())
			}
			for _, w := range tt.want {
				if !strings.Contains(h.stdout.String(), w) {
					t.Errorf("stdout does not contain %q:\n%s", w, h.stdout.String())
				}
			}
			for _, gone := range []string{"--enable", "--disable", "--debug", "api:"} {
				if strings.Contains(h.stdout.String(), gone) {
					t.Errorf("help still mentions %q", gone)
				}
			}
		})
	}
}

func TestRunLockEmail(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		client     *fakeClient
		wantEmail  string
		wantLookup bool
		wantNote   bool
	}{
		{name: "flag wins", args: []string{"lock", "-m", "me@example.com"}, client: &fakeClient{},
			wantEmail: "me@example.com"},
		{name: "looked up", args: []string{"lock"},
			client:    &fakeClient{email: &api.EmailResponse{Found: true, Email: "alice@example.com"}},
			wantEmail: "alice@example.com", wantLookup: true},
		{name: "not found", args: []string{"lock"}, client: &fakeClient{email: &api.EmailResponse{}}, wantLookup: true},
		{name: "lookup fails silently", args: []string{"lock"},
			client: &fakeClient{emailErr: status.Error(codes.Internal, "internal error")}, wantLookup: true},
		{name: "lookup fails with note", args: []string{"lock", "-v"},
			client: &fakeClient{emailErr: status.Error(codes.Internal, "internal error")}, wantLookup: true, wantNote: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(tt.client)
			if got := h.run(tt.args...); got != exitOK {
				t.Fatalf("exit = %d, want 0; stderr:\n%s", got, h.stderr.String())
			}
			if got := h.client.lockReq.GetEmail(); got != tt.wantEmail {
				t.Errorf("email = %q, want %q", got, tt.wantEmail)
			}
			if got := slices.Contains(h.client.calls, "Email"); got != tt.wantLookup {
				t.Errorf("email looked up = %t, want %t", got, tt.wantLookup)
			}
			if tt.wantLookup && h.client.emailReq.GetUsername() != "" {
				t.Errorf("email lookup named %q, want the caller (empty)", h.client.emailReq.GetUsername())
			}
			if got := strings.Contains(h.stderr.String(), "continuing without a contact email"); got != tt.wantNote {
				t.Errorf("note printed = %t, want %t; stderr = %q", got, tt.wantNote, h.stderr.String())
			}
		})
	}
}

func TestRunFailures(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		client     *fakeClient
		connectErr error
		wantExit   int
		wantStderr string
	}{
		{name: "lock daemon down", args: []string{"lock"}, connectErr: fmt.Errorf("%w at x", errUnavailable),
			wantExit: exitUnavailable, wantStderr: "cannot reach lockerd"},
		{name: "unlock daemon down", args: []string{"unlock"}, connectErr: fmt.Errorf("%w at x", errUnavailable),
			wantExit: exitUnavailable, wantStderr: "cannot reach lockerd"},
		{name: "status daemon down", args: []string{"status"}, connectErr: fmt.Errorf("%w at x", errUnavailable),
			wantExit: exitUnavailable, wantStderr: "cannot reach lockerd"},
		{name: "already locked", args: []string{"lock"},
			client:   &fakeClient{lockErr: status.Error(codes.FailedPrecondition, "already locked by bob (uid 1001)")},
			wantExit: exitFailed, wantStderr: "locker: cannot lock the system: already locked by bob (uid 1001)"},
		{name: "not locked", args: []string{"unlock"},
			client:   &fakeClient{unlockErr: status.Error(codes.FailedPrecondition, "system is not locked")},
			wantExit: exitFailed, wantStderr: "cannot unlock the system: system is not locked"},
		{name: "rpc unavailable", args: []string{"status"},
			client:   &fakeClient{statusErr: status.Error(codes.Unavailable, "connection reset")},
			wantExit: exitUnavailable, wantStderr: "cannot get the lock status"},
		{name: "lock not permitted to connect", args: []string{"lock"}, connectErr: dialError("/x.sock", syscall.EACCES),
			wantExit: exitPermission, wantStderr: "you must be root or in the 'locker' group"},
		{name: "status not permitted to connect", args: []string{"status"}, connectErr: dialError("/x.sock", syscall.EACCES),
			wantExit: exitPermission, wantStderr: "usermod -aG locker $USER, then log in again"},
		{name: "lock not in group", args: []string{"lock"},
			client:   &fakeClient{lockErr: status.Error(codes.PermissionDenied, "only root and members of the 'locker' group may lock the system")},
			wantExit: exitPermission, wantStderr: "cannot lock the system: permission denied: only root and members"},
		{name: "unlock not holder", args: []string{"unlock"},
			client:   &fakeClient{unlockErr: status.Error(codes.PermissionDenied, "the lock is held by bob (uid 1001); only they or root can unlock it")},
			wantExit: exitPermission, wantStderr: "the lock is held by bob (uid 1001)"},
		{name: "unauthenticated", args: []string{"status"},
			client:   &fakeClient{statusErr: status.Error(codes.Unauthenticated, "no peer information")},
			wantExit: exitPermission, wantStderr: "lockerd could not identify you"},
		{name: "lock without session", args: []string{"lock"},
			client: &fakeClient{lockErr: status.Error(codes.FailedPrecondition, "no login session could be determined for this lock; "+
				"lock with --no-auto-unlock (optionally with --time-unlock or --until)")},
			wantExit: exitFailed, wantStderr: "cannot lock the system: no login session could be determined for this lock; " +
				"lock with --no-auto-unlock (optionally with --time-unlock or --until)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := tt.client
			if client == nil {
				client = &fakeClient{}
			}
			h := newHarness(client)
			h.connectErr = tt.connectErr
			if got := h.run(tt.args...); got != tt.wantExit {
				t.Fatalf("exit = %d, want %d; stderr:\n%s", got, tt.wantExit, h.stderr.String())
			}
			if !strings.Contains(h.stderr.String(), tt.wantStderr) {
				t.Errorf("stderr = %q, want it to contain %q", h.stderr.String(), tt.wantStderr)
			}
			if strings.Contains(h.stderr.String(), "rpc error") {
				t.Errorf("stderr contains raw gRPC error: %q", h.stderr.String())
			}
			if h.stdout.Len() != 0 {
				t.Errorf("stdout = %q, want nothing", h.stdout.String())
			}
		})
	}
}

func TestRunUnlock(t *testing.T) {
	h := newHarness(&fakeClient{})
	if got := h.run("unlock"); got != exitOK {
		t.Fatalf("exit = %d, want 0; stderr:\n%s", got, h.stderr.String())
	}
	if got := h.stdout.String(); got != "System unlocked. Everyone can log in again.\n" {
		t.Errorf("stdout = %q", got)
	}
}

func TestRunStatusExitCodes(t *testing.T) {
	tests := []struct {
		name     string
		resp     *api.StatusResponse
		args     []string
		wantExit int
		wantOut  string
	}{
		{name: "unlocked", resp: &api.StatusResponse{State: api.StatusResponse_UNLOCKED}, args: []string{"status"},
			wantExit: exitOK, wantOut: "The system is not locked."},
		{name: "locked", resp: &api.StatusResponse{State: api.StatusResponse_LOCKED, User: "bob"}, args: []string{"status"},
			wantExit: exitLocked, wantOut: "The system is locked."},
		{name: "locked json", resp: &api.StatusResponse{State: api.StatusResponse_LOCKED, User: "bob"}, args: []string{"status", "--json"},
			wantExit: exitLocked, wantOut: `"state": "locked"`},
		{name: "unknown", resp: &api.StatusResponse{State: api.StatusResponse_UNKNOWN}, args: []string{"status"},
			wantExit: exitFailed, wantOut: "unknown"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(&fakeClient{status: tt.resp})
			if got := h.run(tt.args...); got != tt.wantExit {
				t.Fatalf("exit = %d, want %d; stderr:\n%s", got, tt.wantExit, h.stderr.String())
			}
			if !strings.Contains(h.stdout.String(), tt.wantOut) {
				t.Errorf("stdout = %q, want it to contain %q", h.stdout.String(), tt.wantOut)
			}
		})
	}
}

func TestExitCodeFor(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want int
	}{
		{name: "nil", err: nil, want: exitOK},
		{name: "usage", err: usagef("bad"), want: exitUsage},
		{name: "wrapped usage", err: fmt.Errorf("x: %w", usagef("bad")), want: exitUsage},
		{name: "unavailable", err: fmt.Errorf("%w at here", errUnavailable), want: exitUnavailable},
		{name: "rpc unavailable", err: rpcError("op", status.Error(codes.Unavailable, "down")), want: exitUnavailable},
		{name: "rpc precondition", err: rpcError("op", status.Error(codes.FailedPrecondition, "locked")), want: exitFailed},
		{name: "rpc deadline", err: rpcError("op", status.Error(codes.DeadlineExceeded, "slow")), want: exitFailed},
		{name: "permission", err: fmt.Errorf("%w: x", errPermission), want: exitPermission},
		{name: "rpc permission denied", err: rpcError("op", status.Error(codes.PermissionDenied, "no")), want: exitPermission},
		{name: "rpc unauthenticated", err: rpcError("op", status.Error(codes.Unauthenticated, "who")), want: exitPermission},
		{name: "dial eacces", err: dialError("/s", syscall.EACCES), want: exitPermission},
		{name: "dial refused", err: dialError("/s", syscall.ECONNREFUSED), want: exitUnavailable},
		{name: "plain", err: errors.New("boom"), want: exitFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := exitCodeFor(tt.err); got != tt.want {
				t.Errorf("exitCodeFor(%v) = %d, want %d", tt.err, got, tt.want)
			}
		})
	}
}

func TestRPCError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{name: "status message", err: status.Error(codes.FailedPrecondition, "already locked by bob"), want: "op: already locked by bob"},
		{name: "deadline", err: status.Error(codes.DeadlineExceeded, "x"), want: "op: lockerd did not answer in time"},
		{name: "unavailable", err: status.Error(codes.Unavailable, "refused"), want: "op: cannot reach lockerd: refused"},
		{name: "permission denied", err: status.Error(codes.PermissionDenied, "held by bob"), want: "op: permission denied: held by bob"},
		{name: "unauthenticated", err: status.Error(codes.Unauthenticated, "no peer"),
			want: "op: permission denied: lockerd could not identify you (no peer); connect through /run/locker/lockerd.sock"},
		{name: "plain error", err: errors.New("boom"), want: "op: boom"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := rpcError("op", tt.err).Error(); got != tt.want {
				t.Errorf("rpcError() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestGetUserEmail(t *testing.T) {
	tests := []struct {
		name    string
		client  *fakeClient
		want    string
		wantErr bool
	}{
		{name: "found", client: &fakeClient{email: &api.EmailResponse{Found: true, Email: " a@b.c "}}, want: "a@b.c"},
		{name: "not found", client: &fakeClient{email: &api.EmailResponse{Found: false, Email: "ignored"}}},
		{name: "error", client: &fakeClient{emailErr: status.Error(codes.Internal, "x")}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := getUserEmail(context.Background(), tt.client)
			if (err != nil) != tt.wantErr {
				t.Fatalf("getUserEmail() error = %v, wantErr %t", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("getUserEmail() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestLockMessage(t *testing.T) {
	tests := []struct {
		name string
		opts lockOptions
		want string
	}{
		{name: "defaults", opts: lockOptions{autoUnlock: true},
			want: "System locked. Only you can log in. Auto-unlocks when you log out."},
		{name: "everything", opts: lockOptions{allowedUsers: []string{"tom"}, allowedGroups: []string{"devs"},
			autoUnlock: true, unlockAfter: 150 * time.Minute},
			want: "System locked. Only you, tom and members of devs can log in. Auto-unlocks at 15:30 (in 2h 30m) or when you log out."},
		{name: "idle and time", opts: lockOptions{allowedUsers: []string{"tom", "jerry"}, unlockAfter: 30 * time.Minute, idleAfter: 10 * time.Minute},
			want: "System locked. Only you, tom and jerry can log in. Auto-unlocks at 13:30 (in 30m) or after 10m of inactivity."},
		{name: "three conditions", opts: lockOptions{unlockAfter: time.Hour, idleAfter: time.Minute, autoUnlock: true},
			want: "System locked. Only you can log in. Auto-unlocks at 14:00 (in 1h), after 1m of inactivity or when you log out."},
		{name: "next day", opts: lockOptions{unlockAfter: 20 * time.Hour},
			want: "System locked. Only you can log in. Auto-unlocks at Sat 2 May 09:00 (in 20h)."},
		{name: "manual", opts: lockOptions{},
			want: "System locked. Only you can log in. It stays locked until you run 'locker unlock'."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := lockMessage(tt.opts, testNow); got != tt.want {
				t.Errorf("lockMessage() =\n%q\nwant\n%q", got, tt.want)
			}
		})
	}
}

func TestStatusExitCode(t *testing.T) {
	tests := []struct {
		state api.StatusResponse_LockState
		want  int
	}{
		{api.StatusResponse_UNLOCKED, exitOK},
		{api.StatusResponse_LOCKED, exitLocked},
		{api.StatusResponse_UNKNOWN, exitFailed},
		{api.StatusResponse_LockState(99), exitFailed},
	}
	for _, tt := range tests {
		t.Run(tt.state.String(), func(t *testing.T) {
			if got := statusExitCode(tt.state); got != tt.want {
				t.Errorf("statusExitCode(%v) = %d, want %d", tt.state, got, tt.want)
			}
		})
	}
}
