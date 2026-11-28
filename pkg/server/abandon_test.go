package server

import (
	"context"
	"testing"

	"google.golang.org/grpc/codes"

	locker "locker/api/go"
	"locker/internal/peercred"
	"locker/internal/session"
)

// TestLockAbandonedByClient checks that a lock request whose client has given up by the time the server is ready
// to lock never reaches the controller.
func TestLockAbandonedByClient(t *testing.T) {
	tests := []struct {
		name     string
		end      func(cancel context.CancelFunc) // ends the context while the session is looked up
		deadline bool
		wantCode codes.Code
	}{
		{name: "still waiting", end: func(context.CancelFunc) {}, wantCode: codes.OK},
		{name: "canceled", end: func(cancel context.CancelFunc) { cancel() }, wantCode: codes.Canceled},
		{name: "deadline passed", deadline: true, wantCode: codes.DeadlineExceeded},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := peercred.NewContext(context.Background(), peercred.Creds{UID: uidAlice, GID: uidAlice, PID: pidAlice})
			ctx, cancel := context.WithCancel(base)
			defer cancel()
			var expire context.CancelFunc = func() {}
			if tt.deadline {
				var dctx context.Context
				dctx, expire = context.WithTimeoutCause(base, 0, context.DeadlineExceeded)
				ctx = dctx
			}
			defer expire()

			ctrl := &fakeController{}
			srv := newTestServer(ctrl, WithSessionQuery(func(context.Context, string) (session.Info, error) {
				// The client gives up while lockerd is still asking logind about its session.
				if tt.end != nil {
					tt.end(cancel)
				}
				return session.Info{State: "active", UID: uidAlice, TTY: "pts/1"}, nil
			}))
			_, err := srv.Lock(ctx, &locker.LockRequest{UnlockOnExit: true})
			checkCode(t, "Lock", err, tt.wantCode, "")
			if (ctrl.locked != nil) != (tt.wantCode == codes.OK) {
				t.Errorf("controller Lock called = %t, want %t", ctrl.locked != nil, tt.wantCode == codes.OK)
			}
		})
	}
}
