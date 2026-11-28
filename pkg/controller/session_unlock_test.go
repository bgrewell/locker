package controller

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"locker/internal/config"
	"locker/internal/lock"
)

// testBootID is the boot ID source used by the test harnesses.
func testBootID() (string, error) { return "test-boot", nil }

// newObservedHarness is newHarness with a logger whose entries the test can inspect.
func newObservedHarness(t *testing.T, opts ...Option) (*harness, *observer.ObservedLogs) {
	t.Helper()
	core, logs := observer.New(zapcore.DebugLevel)
	clock := newFakeClock()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatalf("Chmod() error = %v", err)
	}
	path := filepath.Join(dir, "locker.lock")
	cfg := &config.Configuration{LockFileLocation: path}
	all := append([]Option{WithClock(clock.Now), WithPollInterval(time.Millisecond), WithBootIDSource(testBootID)}, opts...)
	lc := newStandardLockController(cfg, zap.New(core), all...)
	t.Cleanup(func() {
		if err := lc.Stop(); err != nil {
			t.Errorf("Stop() error = %v", err)
		}
	})
	return &harness{lc: lc, cfg: cfg, clock: clock, path: path}, logs
}

// holdsFor fails the test if the system is unlocked at any point during d.
func (h *harness) holdsFor(t *testing.T, d time.Duration) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if st, _ := h.status(t); st != lock.StatusLocked {
			t.Fatal("system unlocked, want it to stay locked")
		}
		time.Sleep(time.Millisecond)
	}
}

func (f *fakeSessions) set(ended bool, idleSince time.Time, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ended, f.idleSince, f.err = ended, idleSince, err
}

func TestSessionAutoUnlock(t *testing.T) {
	tests := []struct {
		name string
		lf   lock.LockFile
		// before is applied after locking; the lock must then hold for several polls.
		before func(h *harness, s *fakeSessions)
		// trigger is applied next; the lock must then be released with cause.
		trigger func(h *harness, s *fakeSessions)
		cause   string
	}{
		{
			name:    "session exit",
			lf:      lock.LockFile{User: "alice", Session: "3", UnlockOnExit: true},
			before:  func(*harness, *fakeSessions) {},
			trigger: func(_ *harness, s *fakeSessions) { s.set(true, time.Time{}, nil) },
			cause:   "session exited",
		},
		{
			name: "idle past threshold",
			lf:   lock.LockFile{User: "alice", Session: "3", UnlockOnIdle: 10 * time.Minute},
			before: func(h *harness, s *fakeSessions) {
				s.set(false, h.clock.Now(), nil)
				h.clock.Advance(10*time.Minute - time.Second)
			},
			trigger: func(h *harness, _ *fakeSessions) { h.clock.Advance(time.Second) },
			cause:   "idle time exceeded",
		},
		{
			name: "activity resets idle",
			lf:   lock.LockFile{User: "alice", Session: "3", UnlockOnIdle: 10 * time.Minute},
			before: func(h *harness, s *fakeSessions) {
				s.set(false, h.clock.Now(), nil)
				h.clock.Advance(9 * time.Minute)
				// The user types; the checker now reports a later last activity.
				s.set(false, h.clock.Now(), nil)
				h.clock.Advance(9 * time.Minute)
			},
			trigger: func(h *harness, _ *fakeSessions) { h.clock.Advance(time.Minute) },
			cause:   "idle time exceeded",
		},
		{
			name: "exit check error fails closed",
			lf:   lock.LockFile{User: "alice", Session: "3", UnlockOnExit: true},
			before: func(_ *harness, s *fakeSessions) {
				s.set(true, time.Time{}, errors.New("loginctl unavailable"))
			},
			trigger: func(_ *harness, s *fakeSessions) { s.set(true, time.Time{}, nil) },
			cause:   "session exited",
		},
		{
			name: "idle check error fails closed",
			lf:   lock.LockFile{User: "alice", Session: "3", UnlockOnIdle: time.Minute},
			before: func(h *harness, s *fakeSessions) {
				s.set(false, h.clock.Now().Add(-time.Hour), errors.New("stat tty: no such file"))
			},
			trigger: func(h *harness, s *fakeSessions) { s.set(false, h.clock.Now().Add(-time.Hour), nil) },
			cause:   "idle time exceeded",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sessions := &fakeSessions{}
			h, logs := newObservedHarness(t, WithSessionChecker(sessions))
			lf := tt.lf
			if err := h.lc.Lock(&lf); err != nil {
				t.Fatalf("Lock() error = %v", err)
			}
			tt.before(h, sessions)
			h.holdsFor(t, 20*time.Millisecond)
			if !fileExists(h.path) {
				t.Fatal("lockfile removed while the lock should hold")
			}

			tt.trigger(h, sessions)
			waitFor(t, "auto unlock", func() bool {
				st, _ := h.status(t)
				return st == lock.StatusUnlocked
			})
			if fileExists(h.path) {
				t.Error("lockfile still exists after auto unlock")
			}

			released := logs.FilterMessage("lock released").FilterField(zap.String("event", "auto_unlock"))
			if released.Len() != 1 {
				t.Fatalf("auto unlock log lines = %d, want 1 (all: %v)", released.Len(), logs.All())
			}
			fields := released.All()[0].ContextMap()
			if fields["cause"] != tt.cause || fields["holder"] != "alice" {
				t.Errorf("auto unlock log fields = %v, want cause %q and holder alice", fields, tt.cause)
			}
		})
	}
}

func TestSessionCheckErrorLoggedOnce(t *testing.T) {
	sessions := &fakeSessions{}
	sessions.set(true, time.Time{}, errors.New("loginctl unavailable"))
	h, logs := newObservedHarness(t, WithSessionChecker(sessions))
	if err := h.lc.Lock(&lock.LockFile{User: "alice", Session: "3", UnlockOnExit: true}); err != nil {
		t.Fatalf("Lock() error = %v", err)
	}
	waitFor(t, "repeated session checks", func() bool {
		return logs.FilterMessage("session check still failing; keeping the lock").Len() >= 3
	})
	if n := logs.FilterMessage("session check failed; keeping the lock").Len(); n != 1 {
		t.Errorf("warnings = %d, want 1", n)
	}

	sessions.set(false, time.Time{}, nil)
	waitFor(t, "recovery", func() bool { return logs.FilterMessage("session check recovered").Len() == 1 })
	sessions.set(false, time.Time{}, errors.New("loginctl unavailable"))
	waitFor(t, "second warning", func() bool {
		return logs.FilterMessage("session check failed; keeping the lock").Len() == 2
	})
}

func TestLockUnlockLogLines(t *testing.T) {
	h, logs := newObservedHarness(t)
	unlockAt := h.clock.Now().Add(time.Hour)
	if err := h.lc.Lock(&lock.LockFile{
		User: "alice", UID: 1000, Reason: "kernel testing", Session: "3", TTY: "pts/3",
		UnlockTime: unlockAt, AllowedUsers: []string{"bob"},
	}); err != nil {
		t.Fatalf("Lock() error = %v", err)
	}
	if err := h.lc.Unlock(); err != nil {
		t.Fatalf("Unlock() error = %v", err)
	}

	tests := []struct {
		name   string
		msg    string
		event  string
		fields map[string]any
	}{
		{
			name: "lock", msg: "lock acquired", event: "lock",
			fields: map[string]any{"holder": "alice", "uid": int64(1000), "reason": "kernel testing", "session": "3"},
		},
		{
			name: "unlock", msg: "lock released", event: "unlock",
			fields: map[string]any{"holder": "alice", "cause": "requested"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			entries := logs.FilterMessage(tt.msg).FilterField(zap.String("event", tt.event)).All()
			if len(entries) != 1 {
				t.Fatalf("%q entries = %d, want 1 (all: %v)", tt.msg, len(entries), logs.All())
			}
			if entries[0].Level != zapcore.InfoLevel {
				t.Errorf("level = %v, want info", entries[0].Level)
			}
			got := entries[0].ContextMap()
			for k, want := range tt.fields {
				if got[k] != want {
					t.Errorf("field %s = %v (%T), want %v", k, got[k], got[k], want)
				}
			}
		})
	}
}

func TestLockRecordsBootID(t *testing.T) {
	tests := []struct {
		name   string
		source func() (string, error)
		given  string
		want   string
	}{
		{name: "recorded", source: func() (string, error) { return "boot-a", nil }, want: "boot-a"},
		{name: "caller value overridden", source: func() (string, error) { return "boot-a", nil }, given: "forged", want: "boot-a"},
		{name: "unreadable boot id left empty", source: func() (string, error) { return "", errors.New("no proc") },
			given: "forged", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, logs := newObservedHarness(t, WithBootIDSource(tt.source))
			if err := h.lc.Lock(&lock.LockFile{User: "alice", BootID: tt.given}); err != nil {
				t.Fatalf("Lock() error = %v", err)
			}
			_, lf := h.status(t)
			if lf.BootID != tt.want {
				t.Errorf("Status() BootID = %q, want %q", lf.BootID, tt.want)
			}
			onDisk, err := lock.ReadLockfile(h.path)
			if err != nil {
				t.Fatalf("ReadLockfile() error = %v", err)
			}
			if onDisk.BootID != tt.want {
				t.Errorf("lockfile BootID = %q, want %q", onDisk.BootID, tt.want)
			}
			if warned := logs.FilterMessage("failed to read boot id; the lock will not be tied to this boot").Len() == 1; warned != (tt.want == "") {
				t.Errorf("boot id warning logged = %v, want %v", warned, tt.want == "")
			}
		})
	}
}

func TestWithBootIDSourceNilIgnored(t *testing.T) {
	lc := newStandardLockController(&config.Configuration{}, nil, WithBootIDSource(nil))
	if lc.bootID == nil {
		t.Error("WithBootIDSource(nil) cleared the boot ID source")
	}
}

func TestCheckErrsResetBetweenLocks(t *testing.T) {
	const warning = "session check failed; keeping the lock"
	tests := []struct {
		name    string
		release func(t *testing.T, h *harness)
	}{
		{name: "manual unlock", release: func(t *testing.T, h *harness) {
			if err := h.lc.Unlock(); err != nil {
				t.Fatalf("Unlock() error = %v", err)
			}
		}},
		{name: "external removal", release: func(t *testing.T, h *harness) {
			if err := os.Remove(h.path); err != nil {
				t.Fatalf("Remove() error = %v", err)
			}
			waitFor(t, "external unlock", func() bool {
				st, _ := h.status(t)
				return st == lock.StatusUnlocked
			})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sessions := &fakeSessions{}
			sessions.set(false, time.Time{}, errors.New("loginctl unavailable"))
			h, logs := newObservedHarness(t, WithSessionChecker(sessions))
			if err := h.lc.Start(); err != nil {
				t.Fatalf("Start() error = %v", err)
			}
			if err := h.lc.Lock(&lock.LockFile{User: "alice", Session: "3", UnlockOnExit: true}); err != nil {
				t.Fatalf("Lock() error = %v", err)
			}
			waitFor(t, "first warning", func() bool { return logs.FilterMessage(warning).Len() == 1 })

			tt.release(t, h)
			if err := h.lc.Lock(&lock.LockFile{User: "bob", Session: "4", UnlockOnExit: true}); err != nil {
				t.Fatalf("Lock() error = %v", err)
			}
			// The same error for the new lock is a fresh failure and is warned about again.
			waitFor(t, "warning for the new lock", func() bool { return logs.FilterMessage(warning).Len() == 2 })
		})
	}
}
