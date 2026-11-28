package controller

import (
	"errors"
	"os"
	"testing"

	"locker/internal/lock"
)

func TestUnlockIf(t *testing.T) {
	errDenied := errors.New("denied")
	allow := func(*lock.LockFile) error { return nil }
	deny := func(*lock.LockFile) error { return errDenied }
	tests := []struct {
		name       string
		corrupt    bool
		noLock     bool
		check      UnlockCheck
		wantErr    error
		wantHolder string // "" means the check must see nil
		wantLocked bool
	}{
		{name: "nil check", check: nil},
		{name: "allowed", check: allow, wantHolder: "alice"},
		{name: "denied", check: deny, wantErr: errDenied, wantHolder: "alice", wantLocked: true},
		{name: "corrupt allowed", corrupt: true, check: allow},
		{name: "corrupt denied", corrupt: true, check: deny, wantErr: errDenied, wantLocked: true},
		{name: "not locked", noLock: true, check: deny, wantErr: ErrNotLocked},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			switch {
			case tt.corrupt:
				if err := os.WriteFile(h.path, []byte("null"), 0o644); err != nil {
					t.Fatalf("WriteFile() error = %v", err)
				}
				if err := h.lc.Start(); err != nil {
					t.Fatalf("Start() error = %v", err)
				}
			case !tt.noLock:
				if err := h.lc.Lock(&lock.LockFile{User: "alice", UID: 1000}); err != nil {
					t.Fatalf("Lock() error = %v", err)
				}
			}

			called := false
			var check UnlockCheck
			if tt.check != nil {
				check = func(holder *lock.LockFile) error {
					called = true
					got := ""
					if holder != nil {
						got = holder.User
						holder.User = "mallory" // The holder is a copy; changing it must not matter.
					}
					if got != tt.wantHolder {
						t.Errorf("check saw holder %q, want %q", got, tt.wantHolder)
					}
					return tt.check(holder)
				}
			}
			err := h.lc.UnlockIf(check)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("UnlockIf() error = %v, want %v", err, tt.wantErr)
			}
			if tt.noLock && called {
				t.Error("check called although nothing was locked")
			}
			st, lf := h.status(t)
			if locked := st == lock.StatusLocked; locked != tt.wantLocked {
				t.Fatalf("locked after UnlockIf = %t, want %t", locked, tt.wantLocked)
			}
			if tt.wantLocked && !tt.corrupt && lf.User != "alice" {
				t.Errorf("holder after denied unlock = %q, want alice", lf.User)
			}
		})
	}
}
