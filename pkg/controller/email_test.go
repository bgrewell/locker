package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"locker/internal/config"
	"locker/internal/safeexec"
)

func TestGetUserEmailClassifiesReplies(t *testing.T) {
	const serviceUnknown = "Error org.freedesktop.DBus.Error.ServiceUnknown: The name org.freedesktop.sssd.infopipe " +
		"was not provided by any .service files\n"
	errExit := errors.New("exit status 1")

	tests := []struct {
		name      string
		output    string
		err       error
		block     bool
		wantEmail string
		wantErr   bool
		wantDebug bool
	}{
		{
			name:      "address in the reply",
			output:    "method return time=1 sender=:1.5\n   array [\n      dict entry(\n         string \"mail\"\n         variant             array [\n               string \"alice@example.com\"\n            ]\n      )\n   ]\n",
			wantEmail: "alice@example.com",
		},
		{name: "service unknown", output: serviceUnknown, err: errExit, wantDebug: true},
		{name: "infopipe not provided message", output: "Error: sssd.infopipe was not provided\n", err: errExit,
			wantDebug: true},
		{name: "dbus-send not installed", err: fmt.Errorf("%w: dbus-send in /usr/bin", safeexec.ErrNotFound),
			wantDebug: true},
		{name: "user without a mail attribute", output: "method return time=1\n   array [\n   ]\n", wantDebug: true},
		{name: "mail attribute without a value", output: "   string \"mail\"\n", wantDebug: true},
		{name: "unexpected dbus error", output: "Error org.freedesktop.sssd.Error.NotFound: No such user\n",
			err: errExit, wantErr: true},
		{name: "access denied", output: "Error org.freedesktop.DBus.Error.AccessDenied: denied\n", err: errExit,
			wantErr: true},
		{name: "timeout", output: serviceUnknown, block: true, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			core, logs := observer.New(zapcore.DebugLevel)
			lc := newStandardLockController(&config.Configuration{}, zap.New(core))
			var gotName string
			lc.runCommand = func(ctx context.Context, name string, _ ...string) ([]byte, error) {
				gotName = name
				if tt.block {
					<-ctx.Done()
					return []byte(tt.output), errors.New("signal: killed")
				}
				return []byte(tt.output), tt.err
			}

			ctx := context.Background()
			if tt.block {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 10*time.Millisecond)
				defer cancel()
			}
			got, err := lc.GetUserEmail(ctx, "alice")
			if gotName != "dbus-send" {
				t.Errorf("ran %q, want dbus-send", gotName)
			}
			if got != tt.wantEmail {
				t.Errorf("GetUserEmail() = %q, want %q", got, tt.wantEmail)
			}
			if (err != nil) != tt.wantErr {
				t.Fatalf("GetUserEmail() error = %v, want error %v", err, tt.wantErr)
			}
			if tt.block && !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("GetUserEmail() error = %v, want DeadlineExceeded", err)
			}
			if n := logs.FilterLevelExact(zapcore.DebugLevel).Len(); (n > 0) != tt.wantDebug {
				t.Errorf("debug entries = %d, want some: %v", n, tt.wantDebug)
			}
			if n := logs.Filter(func(e observer.LoggedEntry) bool { return e.Level > zapcore.DebugLevel }).Len(); n != 0 {
				t.Errorf("logged %d entries above debug, want none: failures are reported by the caller", n)
			}
		})
	}
}

func TestGetUserEmailRejectsEarly(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, cancelExpired := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer cancelExpired()

	tests := []struct {
		name    string
		ctx     context.Context
		user    string
		wantErr error
		anyErr  bool
	}{
		{name: "invalid user", ctx: context.Background(), user: "a b", anyErr: true},
		{name: "option-like user", ctx: context.Background(), user: "--help", anyErr: true},
		{name: "empty user", ctx: context.Background(), user: "", anyErr: true},
		{name: "leading hyphen", ctx: context.Background(), user: "-x", anyErr: true},
		{name: "slash", ctx: context.Background(), user: "a/b", anyErr: true},
		{name: "quote", ctx: context.Background(), user: `a"b`, anyErr: true},
		{name: "canceled context", ctx: canceled, user: "alice", wantErr: context.Canceled},
		{name: "expired context", ctx: expired, user: "alice", wantErr: context.DeadlineExceeded},
	}
	lc := newStandardLockController(&config.Configuration{}, nil)
	ran := false
	lc.runCommand = func(context.Context, string, ...string) ([]byte, error) {
		ran = true
		return nil, errors.New("unexpected run")
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ran = false
			start := time.Now()
			got, err := lc.GetUserEmail(tt.ctx, tt.user)
			if got != "" {
				t.Errorf("GetUserEmail() = %q, want empty", got)
			}
			switch {
			case tt.wantErr != nil:
				if !errors.Is(err, tt.wantErr) {
					t.Errorf("GetUserEmail() error = %v, want %v", err, tt.wantErr)
				}
			case tt.anyErr && err == nil:
				t.Error("GetUserEmail() error = nil, want an error")
			}
			if ran {
				t.Error("GetUserEmail() ran dbus-send, want it to reject the request first")
			}
			if d := time.Since(start); d > time.Second {
				t.Errorf("GetUserEmail() took %v, want it to return at once", d)
			}
		})
	}
}

// TestGetUserEmailAcceptsSSSDNames checks that dotted and domain-qualified names reach dbus-send, always as a
// "string:" argument.
func TestGetUserEmailAcceptsSSSDNames(t *testing.T) {
	tests := []struct {
		name string
		user string
	}{
		{name: "plain", user: "alice"},
		{name: "dotted", user: "john.doe"},
		{name: "domain qualified", user: "john.doe@example.com"},
		{name: "hyphen inside", user: "a-b_c"},
		{name: "leading dot", user: ".svc"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lc := newStandardLockController(&config.Configuration{}, nil)
			var gotArgs []string
			lc.runCommand = func(_ context.Context, _ string, args ...string) ([]byte, error) {
				gotArgs = args
				return []byte(`   string "someone@example.com"` + "\n"), nil
			}
			got, err := lc.GetUserEmail(context.Background(), tt.user)
			if err != nil || got != "someone@example.com" {
				t.Fatalf("GetUserEmail(%q) = %q, %v; want the address", tt.user, got, err)
			}
			if !slices.Contains(gotArgs, "string:"+tt.user) {
				t.Errorf("dbus-send args = %q, want %q", gotArgs, "string:"+tt.user)
			}
		})
	}
}
