package controller

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"locker/internal/lock"
)

// attribState is the controller state observed after an attribute change.
type attribState int

const (
	stateUnlocked attribState = iota
	stateValid
	stateCorrupt
)

func (s attribState) String() string {
	switch s {
	case stateValid:
		return "valid"
	case stateCorrupt:
		return "corrupt"
	default:
		return "unlocked"
	}
}

// observe returns the controller state and holder as reported by Status.
func (h *harness) observe(t *testing.T) (attribState, string) {
	t.Helper()
	st, lf := h.status(t)
	switch {
	case st == lock.StatusUnlocked:
		return stateUnlocked, ""
	case lf.User == UnknownHolder && lf.UID == -1:
		return stateCorrupt, lf.User
	default:
		return stateValid, lf.User
	}
}

// TestHandleAttribChanged covers the transitions that follow a change of the lockfile's mode, owner or timestamps
// (fsnotify.Chmod). The handler is called directly so each case is deterministic; TestWatcherFollowsChmod covers
// the delivery of the event by the watcher.
func TestHandleAttribChanged(t *testing.T) {
	validLock := func(t *testing.T, h *harness) {
		t.Helper()
		if err := h.lc.Start(); err != nil {
			t.Fatalf("Start() error = %v", err)
		}
		if err := h.lc.Lock(&lock.LockFile{User: "alice", UID: 1000, Reason: "held"}); err != nil {
			t.Fatalf("Lock() error = %v", err)
		}
	}
	untrustedLock := func(t *testing.T, h *harness) {
		t.Helper()
		writeMode(t, h.path, `{"user":"alice","uid":1000,"reason":"held"}`, 0o664)
		if err := h.lc.Start(); err != nil {
			t.Fatalf("Start() error = %v", err)
		}
	}
	garbageLock := func(t *testing.T, h *harness) {
		t.Helper()
		writeMode(t, h.path, `{"user": "ali`, 0o644)
		if err := h.lc.Start(); err != nil {
			t.Fatalf("Start() error = %v", err)
		}
	}
	chmod := func(mode os.FileMode) func(t *testing.T, h *harness) {
		return func(t *testing.T, h *harness) {
			t.Helper()
			if err := os.Chmod(h.path, mode); err != nil {
				t.Fatalf("Chmod() error = %v", err)
			}
		}
	}
	touch := func(t *testing.T, h *harness) {
		t.Helper()
		later := time.Now().Add(time.Hour)
		if err := os.Chtimes(h.path, later, later); err != nil {
			t.Fatalf("Chtimes() error = %v", err)
		}
	}

	tests := []struct {
		name       string
		failOpen   bool
		setup      func(t *testing.T, h *harness)
		before     attribState
		change     func(t *testing.T, h *harness)
		want       attribState
		wantHolder string
		wantFile   bool
		wantAside  bool
		// wantSameGen is true when the processing loop must not be restarted.
		wantSameGen bool
	}{
		{
			name: "valid lock made group-writable becomes corrupt", setup: validLock, before: stateValid,
			change: chmod(0o664), want: stateCorrupt, wantHolder: UnknownHolder, wantFile: true,
		},
		{
			name: "valid lock made world-writable becomes corrupt", setup: validLock, before: stateValid,
			change: chmod(0o646), want: stateCorrupt, wantHolder: UnknownHolder, wantFile: true,
		},
		{
			name: "valid lock made group-writable under fail_open is moved aside", failOpen: true, setup: validLock,
			before: stateValid, change: chmod(0o664), want: stateUnlocked, wantAside: true,
		},
		{
			name: "corrupt lock made trusted again is adopted", setup: untrustedLock, before: stateCorrupt,
			change: chmod(0o644), want: stateValid, wantHolder: "alice", wantFile: true,
		},
		{
			name: "touch of a valid lock changes nothing", setup: validLock, before: stateValid,
			change: touch, want: stateValid, wantHolder: "alice", wantFile: true, wantSameGen: true,
		},
		{
			name: "mode change that keeps a valid lock trusted changes nothing", setup: validLock, before: stateValid,
			change: chmod(0o640), want: stateValid, wantHolder: "alice", wantFile: true, wantSameGen: true,
		},
		{
			name: "chmod of a still untrusted lock changes nothing", setup: untrustedLock, before: stateCorrupt,
			change: chmod(0o666), want: stateCorrupt, wantHolder: UnknownHolder, wantFile: true, wantSameGen: true,
		},
		{
			name: "chmod of an unparsable lock keeps it corrupt", setup: garbageLock, before: stateCorrupt,
			change: chmod(0o640), want: stateCorrupt, wantHolder: UnknownHolder, wantFile: true, wantSameGen: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			h.cfg.FailOpen = tt.failOpen
			tt.setup(t, h)
			if got, _ := h.observe(t); got != tt.before {
				t.Fatalf("state before the change = %v, want %v", got, tt.before)
			}
			gen := h.lc.currentGen()

			tt.change(t, h)
			h.lc.handleAttribChanged()

			got, holder := h.observe(t)
			if got != tt.want || holder != tt.wantHolder {
				t.Fatalf("state after the change = %v/%q, want %v/%q", got, holder, tt.want, tt.wantHolder)
			}
			if fileExists(h.path) != tt.wantFile {
				t.Errorf("lockfile present = %v, want %v", fileExists(h.path), tt.wantFile)
			}
			if aside := len(corruptCopies(t, h.path)) == 1; aside != tt.wantAside {
				t.Errorf("corrupt copy present = %v, want %v", aside, tt.wantAside)
			}
			if tt.wantSameGen && h.lc.currentGen() != gen {
				t.Errorf("processing loop restarted (generation %d -> %d) by a change that kept the trust decision",
					gen, h.lc.currentGen())
			}
			h.lc.mu.Lock()
			running := h.lc.cancel != nil
			h.lc.mu.Unlock()
			if running != (tt.want == stateValid) {
				t.Errorf("processing loop running = %v, want %v", running, tt.want == stateValid)
			}
		})
	}
}

// TestCorruptAfterChmodNeedsRoot checks that once a held lock has become untrusted the holder's check no longer
// sees the holder, so only root (whose check allows a nil holder) can clear it, and that the file is moved aside.
func TestCorruptAfterChmodNeedsRoot(t *testing.T) {
	errNotRoot := errors.New("only root may clear an unreadable lockfile")
	holderOnly := func(holder *lock.LockFile) error {
		if holder == nil || holder.User != "alice" {
			return errNotRoot
		}
		return nil
	}

	h := newHarness(t)
	if err := h.lc.Start(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if err := h.lc.Lock(&lock.LockFile{User: "alice", UID: 1000}); err != nil {
		t.Fatalf("Lock() error = %v", err)
	}
	if err := os.Chmod(h.path, 0o664); err != nil {
		t.Fatalf("Chmod() error = %v", err)
	}
	h.lc.handleAttribChanged()

	if err := h.lc.UnlockIf(holderOnly); !errors.Is(err, errNotRoot) {
		t.Fatalf("UnlockIf(holder) error = %v, want errNotRoot", err)
	}
	if !fileExists(h.path) {
		t.Fatal("lockfile removed by a refused unlock")
	}
	if err := h.lc.UnlockIf(nil); err != nil {
		t.Fatalf("UnlockIf(root) error = %v", err)
	}
	if fileExists(h.path) || len(corruptCopies(t, h.path)) != 1 {
		t.Errorf("after the root unlock the lockfile should be moved aside")
	}
}

// TestWatcherFollowsChmod checks that the watcher delivers attribute changes of the lockfile, in both directions,
// and ignores attribute changes of other files in the directory.
func TestWatcherFollowsChmod(t *testing.T) {
	h := newHarness(t)
	if err := h.lc.Start(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if err := h.lc.Lock(&lock.LockFile{User: "alice", UID: 1000}); err != nil {
		t.Fatalf("Lock() error = %v", err)
	}

	// A group-writable sibling is not the lockfile and must not change the state.
	sibling := filepath.Join(filepath.Dir(h.path), "other")
	writeMode(t, sibling, "x", 0o644)
	if err := os.Chmod(sibling, 0o666); err != nil {
		t.Fatalf("Chmod() error = %v", err)
	}

	if err := os.Chmod(h.path, 0o664); err != nil {
		t.Fatalf("Chmod() error = %v", err)
	}
	waitFor(t, "watcher to mark the lock corrupt", func() bool {
		st, holder := h.observe(t)
		return st == stateCorrupt && holder == UnknownHolder
	})

	if err := os.Chmod(h.path, 0o644); err != nil {
		t.Fatalf("Chmod() error = %v", err)
	}
	waitFor(t, "watcher to adopt the trusted lock", func() bool {
		st, holder := h.observe(t)
		return st == stateValid && holder == "alice"
	})
}

// TestLockOverUntrustedFileFollowsFailOpen checks that Lock refuses over an untrusted lockfile when fail_open is
// false and moves it aside and takes the lock when fail_open is true.
func TestLockOverUntrustedFileFollowsFailOpen(t *testing.T) {
	tests := []struct {
		name     string
		failOpen bool
		wantErr  error
		wantUser string
	}{
		{name: "fail closed refuses", wantErr: ErrAlreadyLocked, wantUser: UnknownHolder},
		{name: "fail open takes the lock", failOpen: true, wantUser: "bob"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			h.cfg.FailOpen = tt.failOpen
			writeMode(t, h.path, `{"user":"mallory","uid":1001}`, 0o664)

			err := h.lc.Lock(&lock.LockFile{User: "bob", UID: 1001})
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("Lock() error = %v, want %v", err, tt.wantErr)
			}
			if st, lf := h.status(t); st != lock.StatusLocked || lf.User != tt.wantUser {
				t.Errorf("Status() = %v, %+v; want locked by %q", st, lf, tt.wantUser)
			}
			if aside := len(corruptCopies(t, h.path)) == 1; aside != tt.failOpen {
				t.Errorf("corrupt copy present = %v, want %v", aside, tt.failOpen)
			}
		})
	}
}

// TestAdoptionFollowsFailOpen checks that a running controller treats an untrusted lockfile that appeared on disk
// the same way Start does: held as corrupt when fail_open is false, moved aside when it is true.
func TestAdoptionFollowsFailOpen(t *testing.T) {
	tests := []struct {
		name      string
		failOpen  bool
		want      attribState
		wantFile  bool
		wantAside bool
	}{
		{name: "fail closed holds it", want: stateCorrupt, wantFile: true},
		{name: "fail open moves it aside", failOpen: true, want: stateUnlocked, wantAside: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			h.cfg.FailOpen = tt.failOpen
			if err := h.lc.Start(); err != nil {
				t.Fatalf("Start() error = %v", err)
			}
			writeMode(t, h.path, `{"user":"mallory","uid":1001}`, 0o664)

			if got, _ := h.observe(t); got != tt.want {
				t.Fatalf("state = %v, want %v", got, tt.want)
			}
			if fileExists(h.path) != tt.wantFile {
				t.Errorf("lockfile present = %v, want %v", fileExists(h.path), tt.wantFile)
			}
			if aside := len(corruptCopies(t, h.path)) == 1; aside != tt.wantAside {
				t.Errorf("corrupt copy present = %v, want %v", aside, tt.wantAside)
			}
		})
	}
}
