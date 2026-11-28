package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"locker/internal/config"
)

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
		{name: "canceled context", ctx: canceled, user: "alice", wantErr: context.Canceled},
		{name: "expired context", ctx: expired, user: "alice", wantErr: context.DeadlineExceeded},
	}
	lc := newStandardLockController(&config.Configuration{}, nil)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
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
			if d := time.Since(start); d > time.Second {
				t.Errorf("GetUserEmail() took %v, want it to return at once", d)
			}
		})
	}
}
