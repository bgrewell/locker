package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"locker/internal/config"
	"locker/internal/lock"
)

// fakeClock is a Clock whose time only moves when Advance is called.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// fakeSessions is a SessionChecker with settable results.
type fakeSessions struct {
	mu        sync.Mutex
	ended     bool
	idleSince time.Time
	err       error
}

func (f *fakeSessions) SessionEnded(context.Context, lock.LockFile) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ended, f.err
}

func (f *fakeSessions) IdleSince(context.Context, lock.LockFile) (time.Time, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.idleSince, f.err
}

type harness struct {
	lc    *StandardLockController
	cfg   *config.Configuration
	clock *fakeClock
	path  string
}

func newHarness(t *testing.T, opts ...Option) *harness {
	t.Helper()
	clock := newFakeClock()
	dir := t.TempDir()
	// Makes the directory pass the lockfile directory checks regardless of the umask.
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatalf("Chmod() error = %v", err)
	}
	path := filepath.Join(dir, "locker.lock")
	cfg := &config.Configuration{LockFileLocation: path}
	all := append([]Option{WithClock(clock.Now), WithPollInterval(time.Millisecond), WithBootIDSource(testBootID)}, opts...)
	lc := newStandardLockController(cfg, nil, all...)
	t.Cleanup(func() {
		if err := lc.Stop(); err != nil {
			t.Errorf("Stop() error = %v", err)
		}
	})
	return &harness{lc: lc, cfg: cfg, clock: clock, path: path}
}

// waitFor polls cond every millisecond until it returns true or the deadline passes.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func (h *harness) status(t *testing.T) (lock.LockStatus, *lock.LockFile) {
	t.Helper()
	st, lf, err := h.lc.Status()
	if err != nil {
		t.Fatalf("Status() error = %v", err)
	}
	return st, lf
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func TestNewLockControllerDefaults(t *testing.T) {
	lc := newStandardLockController(&config.Configuration{}, nil,
		WithClock(nil), WithSessionChecker(nil), WithPollInterval(0), WithPollInterval(-time.Second))
	if lc.now == nil || lc.sessions == nil || lc.log == nil {
		t.Fatal("nil options must not clear defaults")
	}
	if lc.pollInterval != DefaultPollInterval {
		t.Errorf("pollInterval = %v, want %v", lc.pollInterval, DefaultPollInterval)
	}
	if _, ok := NewLockController(&config.Configuration{}, nil).(*StandardLockController); !ok {
		t.Error("NewLockController() did not return a *StandardLockController")
	}
}

func TestLockUnlock(t *testing.T) {
	h := newHarness(t)

	if st, lf := h.status(t); st != lock.StatusUnlocked || lf != nil {
		t.Fatalf("initial Status() = %v, %+v; want unlocked, nil", st, lf)
	}

	in := &lock.LockFile{User: "alice", UID: 1000, AllowedUsers: []string{"bob"}}
	if err := h.lc.Lock(in); err != nil {
		t.Fatalf("Lock() error = %v", err)
	}
	if !fileExists(h.path) {
		t.Fatal("lockfile not written")
	}

	st, lf := h.status(t)
	if st != lock.StatusLocked || lf == nil || lf.User != "alice" {
		t.Fatalf("Status() = %v, %+v; want locked by alice", st, lf)
	}

	// Status returns a copy; mutating it or the input must not change controller state.
	lf.User = "mallory"
	lf.AllowedUsers[0] = "mallory"
	in.User = "mallory"
	if _, again := h.status(t); again.User != "alice" || again.AllowedUsers[0] != "bob" {
		t.Errorf("controller state was mutated through a returned or supplied lockfile: %+v", again)
	}

	if err := h.lc.Unlock(); err != nil {
		t.Fatalf("Unlock() error = %v", err)
	}
	if fileExists(h.path) {
		t.Error("lockfile still present after Unlock")
	}
	if st, _ := h.status(t); st != lock.StatusUnlocked {
		t.Errorf("Status() after Unlock = %v, want unlocked", st)
	}
}

func TestLockErrors(t *testing.T) {
	tests := []struct {
		name      string
		existing  *lock.LockFile
		req       *lock.LockFile
		wantIs    error
		wantInMsg string
	}{
		{
			name:      "already locked names holder",
			existing:  &lock.LockFile{User: "alice", UID: 1000},
			req:       &lock.LockFile{User: "bob", UID: 1001},
			wantIs:    ErrAlreadyLocked,
			wantInMsg: "alice (uid 1000)",
		},
		{
			name:      "already locked includes locked_at",
			existing:  &lock.LockFile{User: "alice", UID: 1000, LockedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)},
			req:       &lock.LockFile{User: "alice", UID: 1000},
			wantIs:    ErrAlreadyLocked,
			wantInMsg: "since 2026-01-01T00:00:00Z",
		},
		{
			name:   "nil request",
			req:    nil,
			wantIs: ErrInvalidLock,
		},
		{
			name:      "empty user",
			req:       &lock.LockFile{UID: 1000},
			wantIs:    ErrInvalidLock,
			wantInMsg: "missing user",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			if tt.existing != nil {
				if err := h.lc.Lock(tt.existing); err != nil {
					t.Fatalf("first Lock() error = %v", err)
				}
			}

			err := h.lc.Lock(tt.req)
			if !errors.Is(err, tt.wantIs) {
				t.Fatalf("Lock() error = %v, want %v", err, tt.wantIs)
			}
			if !strings.Contains(err.Error(), tt.wantInMsg) {
				t.Errorf("Lock() error = %q, want it to contain %q", err, tt.wantInMsg)
			}

			if tt.existing != nil {
				// The original holder and lockfile must be untouched.
				if _, lf := h.status(t); lf == nil || lf.User != tt.existing.User {
					t.Errorf("Status() = %+v, want holder %q", lf, tt.existing.User)
				}
				onDisk, rerr := lock.ReadLockfile(h.path)
				if rerr != nil || onDisk.User != tt.existing.User {
					t.Errorf("lockfile on disk = %+v (err %v), want holder %q", onDisk, rerr, tt.existing.User)
				}
			}
		})
	}
}

func TestLockWriteFailure(t *testing.T) {
	cfg := &config.Configuration{LockFileLocation: filepath.Join(t.TempDir(), "missing", "locker.lock")}
	lc := newStandardLockController(cfg, nil)
	t.Cleanup(func() { _ = lc.Stop() }) // Stop never fails.

	if err := lc.Lock(&lock.LockFile{User: "alice"}); err == nil {
		t.Fatal("Lock() error = nil, want write error")
	}
	if st, _, _ := lc.Status(); st != lock.StatusUnlocked {
		t.Errorf("Status() after failed Lock = %v, want unlocked", st)
	}
}

func TestUnlockNotLocked(t *testing.T) {
	h := newHarness(t)
	if err := h.lc.Unlock(); !errors.Is(err, ErrNotLocked) {
		t.Fatalf("Unlock() error = %v, want ErrNotLocked", err)
	}
}

func TestUnlockLockfileAlreadyGone(t *testing.T) {
	h := newHarness(t)
	if err := h.lc.Lock(&lock.LockFile{User: "alice"}); err != nil {
		t.Fatalf("Lock() error = %v", err)
	}
	if err := os.Remove(h.path); err != nil {
		t.Fatalf("Remove() error = %v", err)
	}
	// Either the watcher already cleared the lock or Unlock tolerates the missing file.
	if err := h.lc.Unlock(); err != nil && !errors.Is(err, ErrNotLocked) {
		t.Fatalf("Unlock() error = %v", err)
	}
	if st, _ := h.status(t); st != lock.StatusUnlocked {
		t.Errorf("Status() = %v, want unlocked", st)
	}
}

func TestUnlockReason(t *testing.T) {
	clock := newFakeClock()
	now := clock.Now()

	tests := []struct {
		name     string
		lf       lock.LockFile
		sessions *fakeSessions
		want     string
	}{
		{name: "no conditions", lf: lock.LockFile{}, sessions: &fakeSessions{ended: true, idleSince: now.Add(-time.Hour)}},
		{name: "unlock time in future", lf: lock.LockFile{UnlockTime: now.Add(time.Second)}, sessions: &fakeSessions{}},
		{name: "unlock time exactly now", lf: lock.LockFile{UnlockTime: now}, sessions: &fakeSessions{}, want: "unlock time reached"},
		{name: "unlock time passed", lf: lock.LockFile{UnlockTime: now.Add(-time.Second)}, sessions: &fakeSessions{}, want: "unlock time reached"},
		{name: "idle not idle", lf: lock.LockFile{UnlockOnIdle: time.Minute}, sessions: &fakeSessions{}},
		{name: "idle below limit", lf: lock.LockFile{UnlockOnIdle: time.Minute}, sessions: &fakeSessions{idleSince: now.Add(-59 * time.Second)}},
		{name: "idle at limit", lf: lock.LockFile{UnlockOnIdle: time.Minute}, sessions: &fakeSessions{idleSince: now.Add(-time.Minute)}, want: "idle time exceeded"},
		{name: "idle checker error", lf: lock.LockFile{UnlockOnIdle: time.Minute}, sessions: &fakeSessions{idleSince: now.Add(-time.Hour), err: errors.New("boom")}},
		{name: "exit session active", lf: lock.LockFile{UnlockOnExit: true}, sessions: &fakeSessions{}},
		{name: "exit session ended", lf: lock.LockFile{UnlockOnExit: true}, sessions: &fakeSessions{ended: true}, want: "session exited"},
		{name: "exit checker error", lf: lock.LockFile{UnlockOnExit: true}, sessions: &fakeSessions{ended: true, err: errors.New("boom")}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lc := newStandardLockController(&config.Configuration{}, nil, WithClock(clock.Now), WithSessionChecker(tt.sessions))
			if got := lc.unlockReason(context.Background(), tt.lf); got != tt.want {
				t.Errorf("unlockReason() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestNopSessionCheckerPreservesBehaviour(t *testing.T) {
	clock := newFakeClock()
	lc := newStandardLockController(&config.Configuration{}, nil, WithClock(clock.Now))
	lf := lock.LockFile{UnlockOnExit: true, UnlockOnIdle: time.Nanosecond}
	if got := lc.unlockReason(context.Background(), lf); got != "" {
		t.Errorf("unlockReason() with default checker = %q, want no unlock", got)
	}
}

// TestTimedUnlock is the regression test for the nil dereference after a timed unlock (#5).
func TestTimedUnlock(t *testing.T) {
	tests := []struct {
		name string
		lf   lock.LockFile
	}{
		{name: "time only", lf: lock.LockFile{User: "alice"}},
		{name: "time with idle and exit", lf: lock.LockFile{User: "alice", UnlockOnIdle: time.Minute, UnlockOnExit: true}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, WithSessionChecker(&fakeSessions{}))
			lf := tt.lf
			lf.UnlockTime = h.clock.Now().Add(time.Minute)
			if err := h.lc.Lock(&lf); err != nil {
				t.Fatalf("Lock() error = %v", err)
			}

			// Several ticks pass without the fake clock moving; the lock must hold.
			gen := h.lc.currentGen()
			for i := 0; i < 3; i++ {
				if done := h.lc.evaluate(context.Background(), gen); done {
					t.Fatal("evaluate() unlocked before the unlock time")
				}
			}

			h.clock.Advance(time.Minute)
			waitFor(t, "timed unlock", func() bool {
				st, _ := h.status(t)
				return st == lock.StatusUnlocked
			})
			if fileExists(h.path) {
				t.Error("lockfile still present after timed unlock")
			}

			// The controller must remain usable after the timed unlock.
			if err := h.lc.Lock(&lock.LockFile{User: "bob"}); err != nil {
				t.Fatalf("Lock() after timed unlock error = %v", err)
			}
		})
	}
}

func TestSessionConditionUnlock(t *testing.T) {
	sessions := &fakeSessions{}
	h := newHarness(t, WithSessionChecker(sessions))
	if err := h.lc.Lock(&lock.LockFile{User: "alice", UnlockOnExit: true}); err != nil {
		t.Fatalf("Lock() error = %v", err)
	}
	sessions.mu.Lock()
	sessions.ended = true
	sessions.mu.Unlock()

	waitFor(t, "unlock on session exit", func() bool {
		st, _ := h.status(t)
		return st == lock.StatusUnlocked
	})
}

func TestEvaluateStaleGeneration(t *testing.T) {
	h := newHarness(t)
	if err := h.lc.Lock(&lock.LockFile{User: "alice"}); err != nil {
		t.Fatalf("Lock() error = %v", err)
	}
	stale := h.lc.currentGen()
	if err := h.lc.Unlock(); err != nil {
		t.Fatalf("Unlock() error = %v", err)
	}
	if err := h.lc.Lock(&lock.LockFile{User: "bob"}); err != nil {
		t.Fatalf("Lock() error = %v", err)
	}
	// A loop from the earlier lock must exit without touching the new lock.
	if done := h.lc.evaluate(context.Background(), stale); !done {
		t.Error("evaluate() with stale generation = false, want true")
	}
	if st, lf := h.status(t); st != lock.StatusLocked || lf.User != "bob" {
		t.Errorf("Status() = %v, %+v; want locked by bob", st, lf)
	}
}

func TestStartRestore(t *testing.T) {
	validNoExpiry := func(time.Time) string { return `{"user":"alice","uid":1000,"unlock_on_exit":false}` }
	validFuture := func(now time.Time) string {
		return fmt.Sprintf(`{"user":"alice","uid":1000,"unlock_time":%q,"unlock_on_exit":false}`,
			now.Add(time.Hour).Format(time.RFC3339Nano))
	}
	expired := func(now time.Time) string {
		return fmt.Sprintf(`{"user":"alice","uid":1000,"unlock_time":%q,"unlock_on_exit":false}`,
			now.Add(-time.Second).Format(time.RFC3339Nano))
	}
	corruptContents := map[string]string{
		"truncated":  `{"user": "ali`,
		"empty":      "",
		"json null":  "null",
		"empty user": `{"user":"","uid":1000}`,
		"no user":    `{"uid":1000}`,
	}

	type tc struct {
		name        string
		failOpen    bool
		content     func(now time.Time) string
		wantStatus  lock.LockStatus
		wantUser    string
		wantFile    bool
		wantAside   bool
		wantCorrupt bool
	}
	tests := []tc{
		{name: "no lockfile", wantStatus: lock.StatusUnlocked},
		{name: "valid lock without expiry", content: validNoExpiry, wantStatus: lock.StatusLocked, wantUser: "alice", wantFile: true},
		{name: "valid lock with future expiry", content: validFuture, wantStatus: lock.StatusLocked, wantUser: "alice", wantFile: true},
		{name: "expired lock", content: expired, wantStatus: lock.StatusUnlocked},
		{name: "expired lock fail open", failOpen: true, content: expired, wantStatus: lock.StatusUnlocked},
	}
	for name, body := range corruptContents {
		body := body
		tests = append(tests,
			tc{
				name:        name + " fail closed",
				content:     func(time.Time) string { return body },
				wantStatus:  lock.StatusLocked,
				wantUser:    UnknownHolder,
				wantFile:    true,
				wantCorrupt: true,
			},
			tc{
				name:       name + " fail open",
				failOpen:   true,
				content:    func(time.Time) string { return body },
				wantStatus: lock.StatusUnlocked,
				wantAside:  true,
			},
		)
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			h.cfg.FailOpen = tt.failOpen
			if tt.content != nil {
				if err := os.WriteFile(h.path, []byte(tt.content(h.clock.Now())), 0o644); err != nil {
					t.Fatalf("WriteFile() error = %v", err)
				}
			}

			if err := h.lc.Start(); err != nil {
				t.Fatalf("Start() error = %v", err)
			}
			// Start is idempotent.
			if err := h.lc.Start(); err != nil {
				t.Fatalf("second Start() error = %v", err)
			}

			st, lf := h.status(t)
			if st != tt.wantStatus {
				t.Fatalf("Status() = %v, want %v", st, tt.wantStatus)
			}
			if st == lock.StatusLocked && lf.User != tt.wantUser {
				t.Errorf("Status() user = %q, want %q", lf.User, tt.wantUser)
			}
			if tt.wantCorrupt && !strings.Contains(lf.Reason, "unreadable") {
				t.Errorf("Status() reason = %q, want it to mention the unreadable lockfile", lf.Reason)
			}
			if got := fileExists(h.path); got != tt.wantFile {
				t.Errorf("lockfile exists = %v, want %v", got, tt.wantFile)
			}
			if got := len(corruptCopies(t, h.path)) == 1; got != tt.wantAside {
				t.Errorf("corrupt copy present = %v, want %v", got, tt.wantAside)
			}

			if st == lock.StatusLocked {
				// The restored lock must be fully functional: it refuses new locks and can be unlocked.
				if err := h.lc.Lock(&lock.LockFile{User: "bob"}); !errors.Is(err, ErrAlreadyLocked) {
					t.Errorf("Lock() over restored lock error = %v, want ErrAlreadyLocked", err)
				}
				if tt.wantCorrupt && lf.Reason != CorruptLockReason {
					t.Errorf("Status() reason = %q, want %q", lf.Reason, CorruptLockReason)
				}
				if err := h.lc.Unlock(); err != nil {
					t.Fatalf("Unlock() of restored lock error = %v", err)
				}
				if fileExists(h.path) {
					t.Error("lockfile still present after Unlock")
				}
				if got := len(corruptCopies(t, h.path)) == 1; got != tt.wantCorrupt {
					t.Errorf("corrupt copy after Unlock = %v, want %v", got, tt.wantCorrupt)
				}
				if err := h.lc.Lock(&lock.LockFile{User: "bob"}); err != nil {
					t.Errorf("Lock() after Unlock error = %v", err)
				}
			}
		})
	}
}

func corruptCopies(t *testing.T, path string) []string {
	t.Helper()
	matches, err := filepath.Glob(path + ".corrupt-*")
	if err != nil {
		t.Fatalf("Glob() error = %v", err)
	}
	return matches
}

func TestCorruptLockErrorMessage(t *testing.T) {
	h := newHarness(t)
	if err := os.WriteFile(h.path, []byte("null"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	if err := h.lc.Start(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	err := h.lc.Lock(&lock.LockFile{User: "bob"})
	var already *AlreadyLockedError
	if !errors.As(err, &already) || !already.Corrupt {
		t.Fatalf("Lock() error = %v, want corrupt AlreadyLockedError", err)
	}
	if !strings.Contains(err.Error(), "unreadable lockfile") {
		t.Errorf("Lock() error = %q, want it to mention the unreadable lockfile", err)
	}
}

func TestStartExpiredLockUnremovable(t *testing.T) {
	h := newHarness(t)
	lf := lock.LockFile{User: "alice", UnlockTime: h.clock.Now().Add(-time.Second)}
	if err := lf.WriteLockfile(h.path); err != nil {
		t.Fatalf("WriteLockfile() error = %v", err)
	}
	dir := filepath.Dir(h.path)
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatalf("Chmod() error = %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) }) // Restores write access so t.TempDir can clean up.
	if err := os.Remove(h.path); err == nil {
		t.Skip("directory permissions are not enforced (running as root?)")
	}

	if err := h.lc.Start(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	// Memory agrees with disk: the expired lock is still held and the loop retries the unlock.
	if st, lf := h.status(t); st != lock.StatusLocked || lf.User != "alice" {
		t.Fatalf("Status() = %v, %+v; want locked by alice", st, lf)
	}

	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatalf("Chmod() error = %v", err)
	}
	waitFor(t, "processing loop to retry the expired unlock", func() bool {
		st, _ := h.status(t)
		return st == lock.StatusUnlocked && !fileExists(h.path)
	})
}

func TestStartRestoredLockResumesTimer(t *testing.T) {
	h := newHarness(t)
	lf := lock.LockFile{User: "alice", UnlockTime: h.clock.Now().Add(time.Hour)}
	if err := lf.WriteLockfile(h.path); err != nil {
		t.Fatalf("WriteLockfile() error = %v", err)
	}
	if err := h.lc.Start(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	h.clock.Advance(time.Hour)
	waitFor(t, "restored lock to expire", func() bool {
		st, _ := h.status(t)
		return st == lock.StatusUnlocked
	})
}

func TestStartUnsafeDirectory(t *testing.T) {
	h := newHarness(t)
	dir := filepath.Dir(h.path)
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatalf("Chmod() error = %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) }) // Lets t.TempDir clean up.

	err := h.lc.Start()
	if err == nil || !errors.Is(err, lock.ErrUnsafeLockDir) {
		t.Fatalf("Start() error = %v, want ErrUnsafeLockDir", err)
	}
	if !strings.Contains(err.Error(), dir) {
		t.Errorf("Start() error = %q, want it to name the directory", err)
	}
	// A failed Start leaves the controller untouched and can be retried.
	h.lc.mu.Lock()
	started, locked, watching := h.lc.started, h.lc.lockedLocked(), h.lc.watchCancel != nil
	h.lc.mu.Unlock()
	if started || locked || watching {
		t.Fatalf("after failed Start: started=%v locked=%v watching=%v, want all false", started, locked, watching)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatalf("Chmod() error = %v", err)
	}
	if err := h.lc.Start(); err != nil {
		t.Fatalf("Start() retry error = %v", err)
	}
}

func TestStartCreatesMissingDirectory(t *testing.T) {
	h := newHarness(t)
	h.cfg.LockFileLocation = filepath.Join(filepath.Dir(h.path), "var", "lib", "locker", "locker.lock")
	if err := h.lc.Start(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	info, err := os.Stat(filepath.Dir(h.cfg.LockFileLocation))
	if err != nil || !info.IsDir() {
		t.Fatalf("lockfile directory not created: %v", err)
	}
	if err := h.lc.Lock(&lock.LockFile{User: "alice"}); err != nil {
		t.Fatalf("Lock() error = %v", err)
	}
}

func TestStartUntrustedLockfile(t *testing.T) {
	tests := []struct {
		name       string
		failOpen   bool
		setup      func(t *testing.T, path string)
		wantStatus lock.LockStatus
		wantAside  bool
	}{
		{
			name:       "group writable fail closed",
			setup:      func(t *testing.T, path string) { writeMode(t, path, `{"user":"mallory","uid":1001}`, 0o664) },
			wantStatus: lock.StatusLocked,
		},
		{
			name:       "group writable fail open",
			failOpen:   true,
			setup:      func(t *testing.T, path string) { writeMode(t, path, `{"user":"mallory","uid":1001}`, 0o664) },
			wantStatus: lock.StatusUnlocked,
			wantAside:  true,
		},
		{
			name: "fifo fail closed",
			setup: func(t *testing.T, path string) {
				if err := syscall.Mkfifo(path, 0o644); err != nil {
					t.Fatalf("Mkfifo() error = %v", err)
				}
			},
			wantStatus: lock.StatusLocked,
		},
		{
			name: "symlink to /dev/zero fail open",
			setup: func(t *testing.T, path string) {
				if err := os.Symlink("/dev/zero", path); err != nil {
					t.Fatalf("Symlink() error = %v", err)
				}
			},
			failOpen:   true,
			wantStatus: lock.StatusUnlocked,
			wantAside:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			h.cfg.FailOpen = tt.failOpen
			tt.setup(t, h.path)

			withTimeout(t, func() {
				if err := h.lc.Start(); err != nil {
					t.Errorf("Start() error = %v", err)
				}
			})
			st, lf := h.status(t)
			if st != tt.wantStatus {
				t.Fatalf("Status() = %v, want %v", st, tt.wantStatus)
			}
			if st == lock.StatusLocked {
				// The planted holder is never reported; the reason carries no paths or parse details.
				if lf.User != UnknownHolder || lf.Reason != CorruptLockReason {
					t.Errorf("Status() = %q/%q, want %q/%q", lf.User, lf.Reason, UnknownHolder, CorruptLockReason)
				}
			}
			if got := len(corruptCopies(t, h.path)) == 1; got != tt.wantAside {
				t.Errorf("corrupt copy present = %v, want %v", got, tt.wantAside)
			}
		})
	}
}

func TestLockDoesNotBlockOnFIFO(t *testing.T) {
	h := newHarness(t)
	if err := syscall.Mkfifo(h.path, 0o644); err != nil {
		t.Fatalf("Mkfifo() error = %v", err)
	}
	var err error
	withTimeout(t, func() { err = h.lc.Lock(&lock.LockFile{User: "bob"}) })
	if !errors.Is(err, ErrAlreadyLocked) {
		t.Fatalf("Lock() error = %v, want ErrAlreadyLocked", err)
	}
	// Status must not block either, which it would if mu were held by a stuck read.
	withTimeout(t, func() { h.status(t) })
}

func TestWatcherEventsIgnoredWhenNotStarted(t *testing.T) {
	tests := []struct {
		name  string
		event func(lc *StandardLockController)
	}{
		{name: "changed", event: (*StandardLockController).handleChanged},
		{name: "removed", event: (*StandardLockController).handleRemoved},
		{name: "attributes changed", event: (*StandardLockController).handleAttribChanged},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			lf := lock.LockFile{User: "alice"}
			if err := lf.WriteLockfile(h.path); err != nil {
				t.Fatalf("WriteLockfile() error = %v", err)
			}
			// Simulates an event delivered after Stop has begun.
			tt.event(h.lc)
			if st, _ := h.status(t); st != lock.StatusUnlocked {
				t.Errorf("Status() = %v, want unlocked: an event after Stop must not adopt a lock", st)
			}
			h.lc.mu.Lock()
			running := h.lc.cancel != nil
			h.lc.mu.Unlock()
			if running {
				t.Error("an event after Stop started a processing loop")
			}
		})
	}
}

// withTimeout fails the test if fn does not return promptly.
func withTimeout(t *testing.T, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("operation blocked")
	}
}

// writeMode writes content to path with the given mode. The file is prepared under a temporary name and renamed
// into place, so a running watcher never sees it with partial content or the wrong mode.
func writeMode(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	tmp := path + ".writemode-tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	if err := os.Chmod(tmp, mode); err != nil {
		t.Fatalf("Chmod() error = %v", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatalf("Rename() error = %v", err)
	}
}

func TestStopIsIdempotentAndKeepsLockfile(t *testing.T) {
	h := newHarness(t)
	if err := h.lc.Start(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if err := h.lc.Lock(&lock.LockFile{User: "alice"}); err != nil {
		t.Fatalf("Lock() error = %v", err)
	}
	for i := 0; i < 2; i++ {
		if err := h.lc.Stop(); err != nil {
			t.Fatalf("Stop() #%d error = %v", i, err)
		}
	}
	if !fileExists(h.path) {
		t.Fatal("Stop() removed the lockfile")
	}

	// A restart restores the lock.
	if err := h.lc.Start(); err != nil {
		t.Fatalf("Start() after Stop error = %v", err)
	}
	if st, lf := h.status(t); st != lock.StatusLocked || lf.User != "alice" {
		t.Errorf("Status() after restart = %v, %+v; want locked by alice", st, lf)
	}
}

func TestWatcherExternalChanges(t *testing.T) {
	startLocked := func(t *testing.T) *harness {
		t.Helper()
		h := newHarness(t)
		if err := h.lc.Start(); err != nil {
			t.Fatalf("Start() error = %v", err)
		}
		if err := h.lc.Lock(&lock.LockFile{User: "alice", Reason: "before"}); err != nil {
			t.Fatalf("Lock() error = %v", err)
		}
		return h
	}
	waitUnlocked := func(t *testing.T, h *harness) {
		t.Helper()
		waitFor(t, "watcher to observe removal", func() bool {
			st, _ := h.status(t)
			return st == lock.StatusUnlocked
		})
	}
	waitHolder := func(t *testing.T, h *harness, user, reason string) {
		t.Helper()
		waitFor(t, "watcher to adopt "+user, func() bool {
			_, lf := h.status(t)
			return lf != nil && lf.User == user && lf.Reason == reason
		})
	}

	t.Run("removal unlocks", func(t *testing.T) {
		h := startLocked(t)
		if err := os.Remove(h.path); err != nil {
			t.Fatalf("Remove() error = %v", err)
		}
		waitUnlocked(t, h)
	})

	t.Run("rewrite reloads", func(t *testing.T) {
		h := startLocked(t)
		updated := lock.LockFile{User: "alice", Reason: "after"}
		if err := updated.WriteLockfile(h.path); err != nil {
			t.Fatalf("WriteLockfile() error = %v", err)
		}
		waitHolder(t, h, "alice", "after")
	})

	t.Run("recreate after remove is adopted", func(t *testing.T) {
		h := startLocked(t)
		if err := os.Remove(h.path); err != nil {
			t.Fatalf("Remove() error = %v", err)
		}
		waitUnlocked(t, h)

		recreated := lock.LockFile{User: "carol", UID: 1003, Reason: "recreated", UnlockTime: h.clock.Now().Add(time.Minute)}
		if err := recreated.WriteLockfile(h.path); err != nil {
			t.Fatalf("WriteLockfile() error = %v", err)
		}
		waitHolder(t, h, "carol", "recreated")

		// The adopted lock is protected and has a working processing loop.
		if err := h.lc.Lock(&lock.LockFile{User: "bob"}); !errors.Is(err, ErrAlreadyLocked) {
			t.Errorf("Lock() over adopted lock error = %v, want ErrAlreadyLocked", err)
		}
		h.clock.Advance(time.Minute)
		waitUnlocked(t, h)
	})

	t.Run("lockfile created while never locked is adopted", func(t *testing.T) {
		h := newHarness(t)
		if err := h.lc.Start(); err != nil {
			t.Fatalf("Start() error = %v", err)
		}
		external := lock.LockFile{User: "dave", Reason: "external"}
		if err := external.WriteLockfile(h.path); err != nil {
			t.Fatalf("WriteLockfile() error = %v", err)
		}
		waitHolder(t, h, "dave", "external")
	})
}

func TestLockRefusesExistingFileOnDisk(t *testing.T) {
	tests := []struct {
		name        string
		content     string
		wantUser    string
		wantCorrupt bool
	}{
		{name: "valid lockfile", content: `{"user":"alice","uid":1000,"unlock_on_exit":false}`, wantUser: "alice"},
		{name: "corrupt lockfile", content: `{"user": "ali`, wantUser: UnknownHolder, wantCorrupt: true},
		{name: "null lockfile", content: `null`, wantUser: UnknownHolder, wantCorrupt: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The controller is never started, so nothing has read the file into memory.
			h := newHarness(t)
			if err := os.WriteFile(h.path, []byte(tt.content), 0o644); err != nil {
				t.Fatalf("WriteFile() error = %v", err)
			}

			err := h.lc.Lock(&lock.LockFile{User: "bob", UID: 1001})
			var already *AlreadyLockedError
			if !errors.As(err, &already) {
				t.Fatalf("Lock() error = %v, want AlreadyLockedError", err)
			}
			if already.Corrupt != tt.wantCorrupt {
				t.Errorf("AlreadyLockedError.Corrupt = %v, want %v", already.Corrupt, tt.wantCorrupt)
			}

			data, rerr := os.ReadFile(h.path)
			if rerr != nil || string(data) != tt.content {
				t.Errorf("lockfile on disk = %q (err %v), want it untouched", data, rerr)
			}
			if st, lf := h.status(t); st != lock.StatusLocked || lf.User != tt.wantUser {
				t.Errorf("Status() = %v, %+v; want locked by %q", st, lf, tt.wantUser)
			}
		})
	}
}

// TestLockfileAppearingWhileUnlocked covers a lockfile written by something other than lockerd while lockerd runs
// unlocked. The watcher only adopts readable lockfiles, but the PAM module enforces unreadable and untrusted ones
// too, so Status must report them and root must be able to clear them.
func TestLockfileAppearingWhileUnlocked(t *testing.T) {
	errDenied := errors.New("denied")
	tests := []struct {
		name       string
		content    string
		mode       os.FileMode
		wantUser   string
		wantReason string
		wantAside  bool
	}{
		{name: "garbage", content: "this is not a lockfile {", mode: 0o644, wantUser: UnknownHolder,
			wantReason: CorruptLockReason, wantAside: true},
		{name: "group writable", content: `{"user":"mallory","uid":1001}`, mode: 0o664, wantUser: UnknownHolder,
			wantReason: CorruptLockReason, wantAside: true},
		{name: "valid", content: `{"user":"dave","uid":1004,"reason":"external"}`, mode: 0o644, wantUser: "dave",
			wantReason: "external"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			if err := h.lc.Start(); err != nil {
				t.Fatalf("Start() error = %v", err)
			}
			if st, _ := h.status(t); st != lock.StatusUnlocked {
				t.Fatalf("Status() before the write = %v, want unlocked", st)
			}
			writeMode(t, h.path, tt.content, tt.mode)

			st, lf := h.status(t)
			if st != lock.StatusLocked || lf.User != tt.wantUser || lf.Reason != tt.wantReason {
				t.Fatalf("Status() = %v, %+v; want locked by %q (%q)", st, lf, tt.wantUser, tt.wantReason)
			}

			// A check that refuses keeps the lock, and an unreadable lockfile reaches the check as nil.
			var seen *lock.LockFile
			err := h.lc.UnlockIf(func(holder *lock.LockFile) error {
				seen = holder
				return errDenied
			})
			if !errors.Is(err, errDenied) {
				t.Fatalf("UnlockIf(deny) error = %v, want errDenied", err)
			}
			if (seen == nil) != (tt.wantUser == UnknownHolder) {
				t.Errorf("check saw holder %+v, want nil only for an unreadable lockfile", seen)
			}
			if !fileExists(h.path) {
				t.Fatalf("lockfile removed by a refused unlock")
			}

			if err := h.lc.UnlockIf(nil); err != nil {
				t.Fatalf("UnlockIf(nil) error = %v", err)
			}
			if fileExists(h.path) {
				t.Errorf("lockfile still present after unlock")
			}
			if got := len(corruptCopies(t, h.path)) == 1; got != tt.wantAside {
				t.Errorf("corrupt copy present = %v, want %v", got, tt.wantAside)
			}
			if st, _ := h.status(t); st != lock.StatusUnlocked {
				t.Errorf("Status() after unlock = %v, want unlocked", st)
			}
		})
	}
}

// TestUnlockNotLockedLeavesNoState checks that UnlockIf with no lockfile anywhere still reports ErrNotLocked
// without running the check.
func TestUnlockNotLockedLeavesNoState(t *testing.T) {
	h := newHarness(t)
	if err := h.lc.Start(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	called := false
	err := h.lc.UnlockIf(func(*lock.LockFile) error {
		called = true
		return nil
	})
	if !errors.Is(err, ErrNotLocked) {
		t.Fatalf("UnlockIf() error = %v, want ErrNotLocked", err)
	}
	if called {
		t.Error("check called although nothing was locked")
	}
}

func TestConcurrentLockUnlockStatus(t *testing.T) {
	h := newHarness(t)
	if err := h.lc.Start(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}

	const workers, iterations = 8, 25
	var wg sync.WaitGroup
	errs := make(chan error, workers*iterations*3)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				err := h.lc.Lock(&lock.LockFile{User: fmt.Sprintf("user%d", w), UnlockTime: h.clock.Now().Add(time.Hour)})
				if err != nil && !errors.Is(err, ErrAlreadyLocked) {
					errs <- fmt.Errorf("Lock(): %w", err)
				}
				if _, _, err := h.lc.Status(); err != nil {
					errs <- fmt.Errorf("Status(): %w", err)
				}
				if err := h.lc.Unlock(); err != nil && !errors.Is(err, ErrNotLocked) {
					errs <- fmt.Errorf("Unlock(): %w", err)
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}

	// Leaves the controller in a consistent state: memory and disk agree.
	st, _ := h.status(t)
	if (st == lock.StatusLocked) != fileExists(h.path) {
		t.Errorf("Status() = %v but lockfile exists = %v", st, fileExists(h.path))
	}

	// Stop must return, which means every watcher and processing loop exited.
	done := make(chan struct{})
	go func() {
		_ = h.lc.Stop() // Stop never fails.
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop() did not return; background goroutines leaked")
	}
}

// currentGen returns the generation of the current lock for tests.
func (lc *StandardLockController) currentGen() uint64 {
	lc.mu.Lock()
	defer lc.mu.Unlock()
	return lc.gen
}
