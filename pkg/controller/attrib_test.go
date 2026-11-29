package controller

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"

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
	chmodDir := func(mode os.FileMode) func(t *testing.T, h *harness) {
		return func(t *testing.T, h *harness) {
			t.Helper()
			if err := os.Chmod(filepath.Dir(h.path), mode); err != nil {
				t.Fatalf("Chmod() error = %v", err)
			}
		}
	}
	untrustedDirLock := func(t *testing.T, h *harness) {
		t.Helper()
		validLock(t, h)
		chmodDir(0o775)(t, h)
		h.lc.handleAttribChanged()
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
			name: "valid lock whose directory is made group-writable becomes corrupt", setup: validLock,
			before: stateValid, change: chmodDir(0o775), want: stateCorrupt, wantHolder: UnknownHolder, wantFile: true,
		},
		{
			name: "corrupt lock whose directory is trusted again is adopted", setup: untrustedDirLock,
			before: stateCorrupt, change: chmodDir(0o755), want: stateValid, wantHolder: "alice", wantFile: true,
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

// TestWatcherFollowsChmod checks that the watcher delivers attribute changes of the lockfile, in both directions.
// TestDispatchEvent covers events for other files.
func TestWatcherFollowsChmod(t *testing.T) {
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
// false and moves it aside and takes the lock when fail_open is true. An unparsable lockfile refuses the lock either
// way, because only trust failures are moved aside at runtime.
func TestLockOverUntrustedFileFollowsFailOpen(t *testing.T) {
	const untrusted = `{"user":"mallory","uid":1001}`
	const garbage = `{"user": "mall`
	tests := []struct {
		name      string
		failOpen  bool
		content   string
		mode      os.FileMode
		wantErr   error
		wantUser  string
		wantAside bool
	}{
		{name: "fail closed refuses", content: untrusted, mode: 0o664, wantErr: ErrAlreadyLocked,
			wantUser: UnknownHolder},
		{name: "fail open takes the lock", failOpen: true, content: untrusted, mode: 0o664, wantUser: "bob",
			wantAside: true},
		{name: "fail open refuses over an unparsable file", failOpen: true, content: garbage, mode: 0o644,
			wantErr: ErrAlreadyLocked, wantUser: UnknownHolder},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			h.cfg.FailOpen = tt.failOpen
			writeMode(t, h.path, tt.content, tt.mode)

			err := h.lc.Lock(&lock.LockFile{User: "bob", UID: 1001})
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("Lock() error = %v, want %v", err, tt.wantErr)
			}
			if st, lf := h.status(t); st != lock.StatusLocked || lf.User != tt.wantUser {
				t.Errorf("Status() = %v, %+v; want locked by %q", st, lf, tt.wantUser)
			}
			if aside := len(corruptCopies(t, h.path)) == 1; aside != tt.wantAside {
				t.Errorf("corrupt copy present = %v, want %v", aside, tt.wantAside)
			}
		})
	}
}

// TestAdoptionFollowsFailOpen checks how a running controller treats a lockfile that appeared on disk: an untrusted
// one is held as corrupt when fail_open is false and moved aside when it is true; an unparsable one is held as
// corrupt either way, since it may be mid-write.
func TestAdoptionFollowsFailOpen(t *testing.T) {
	const untrusted = `{"user":"mallory","uid":1001}`
	tests := []struct {
		name      string
		failOpen  bool
		content   string
		mode      os.FileMode
		want      attribState
		wantFile  bool
		wantAside bool
	}{
		{name: "fail closed holds it", content: untrusted, mode: 0o664, want: stateCorrupt, wantFile: true},
		{name: "fail open moves it aside", failOpen: true, content: untrusted, mode: 0o664, want: stateUnlocked,
			wantAside: true},
		{name: "fail open keeps an unparsable one", failOpen: true, content: `{"user": "mall`, mode: 0o644,
			want: stateCorrupt, wantFile: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			h.cfg.FailOpen = tt.failOpen
			if err := h.lc.Start(); err != nil {
				t.Fatalf("Start() error = %v", err)
			}
			writeMode(t, h.path, tt.content, tt.mode)

			// The watcher may handle the new file first; either way Status settles on the same state.
			waitFor(t, "the adopted state", func() bool {
				got, _ := h.observe(t)
				return got == tt.want
			})
			if fileExists(h.path) != tt.wantFile {
				t.Errorf("lockfile present = %v, want %v", fileExists(h.path), tt.wantFile)
			}
			if aside := len(corruptCopies(t, h.path)) == 1; aside != tt.wantAside {
				t.Errorf("corrupt copy present = %v, want %v", aside, tt.wantAside)
			}
		})
	}
}

// TestWatcherFollowsDirChmod checks that the watcher delivers a mode change of the lockfile directory itself, which
// the trust checks cover, in both directions.
func TestWatcherFollowsDirChmod(t *testing.T) {
	h := newHarness(t)
	dir := filepath.Dir(h.path)
	t.Cleanup(func() {
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Errorf("Chmod() error = %v", err)
		}
	})
	if err := h.lc.Start(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if err := h.lc.Lock(&lock.LockFile{User: "alice", UID: 1000}); err != nil {
		t.Fatalf("Lock() error = %v", err)
	}

	if err := os.Chmod(dir, 0o775); err != nil {
		t.Fatalf("Chmod() error = %v", err)
	}
	waitFor(t, "watcher to mark the lock corrupt", func() bool {
		st, holder := h.observe(t)
		return st == stateCorrupt && holder == UnknownHolder
	})

	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatalf("Chmod() error = %v", err)
	}
	waitFor(t, "watcher to adopt the lock again", func() bool {
		st, holder := h.observe(t)
		return st == stateValid && holder == "alice"
	})
}

// startWithoutWatcher marks the controller started without starting the directory watcher, so the test decides
// which events are handled. Stop still works as usual.
func startWithoutWatcher(h *harness) {
	h.lc.mu.Lock()
	h.lc.started = true
	h.lc.mu.Unlock()
}

// TestDispatchEvent checks which watcher events reach the handlers. The lockfile of a held lock is made
// group-writable with no watcher running, so an event that is handled visibly moves the controller to the corrupt
// state, and one that is ignored leaves the lock and its processing loop alone.
func TestDispatchEvent(t *testing.T) {
	tests := []struct {
		name  string
		event func(h *harness) fsnotify.Event
		want  attribState
	}{
		{
			name:  "chmod of the lockfile is handled",
			event: func(h *harness) fsnotify.Event { return fsnotify.Event{Name: h.path, Op: fsnotify.Chmod} },
			want:  stateCorrupt,
		},
		{
			name: "chmod of the directory is handled",
			event: func(h *harness) fsnotify.Event {
				return fsnotify.Event{Name: filepath.Dir(h.path), Op: fsnotify.Chmod}
			},
			want: stateCorrupt,
		},
		{
			name:  "write of the lockfile is handled",
			event: func(h *harness) fsnotify.Event { return fsnotify.Event{Name: h.path, Op: fsnotify.Write} },
			want:  stateCorrupt,
		},
		{
			name: "chmod of another file is ignored",
			event: func(h *harness) fsnotify.Event {
				return fsnotify.Event{Name: filepath.Join(filepath.Dir(h.path), "other"), Op: fsnotify.Chmod}
			},
			want: stateValid,
		},
		{
			name: "write of another file is ignored",
			event: func(h *harness) fsnotify.Event {
				return fsnotify.Event{Name: h.path + ".tmp-1", Op: fsnotify.Write}
			},
			want: stateValid,
		},
		{
			name: "non-chmod event for the directory is ignored",
			event: func(h *harness) fsnotify.Event {
				return fsnotify.Event{Name: filepath.Dir(h.path), Op: fsnotify.Write}
			},
			want: stateValid,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			startWithoutWatcher(h)
			if err := h.lc.Lock(&lock.LockFile{User: "alice", UID: 1000}); err != nil {
				t.Fatalf("Lock() error = %v", err)
			}
			if err := os.Chmod(h.path, 0o664); err != nil {
				t.Fatalf("Chmod() error = %v", err)
			}
			gen := h.lc.currentGen()

			h.lc.dispatchEvent(tt.event(h))

			h.lc.mu.Lock()
			got := stateUnlocked
			switch {
			case h.lc.corrupt != nil:
				got = stateCorrupt
			case h.lc.lockfile != nil:
				got = stateValid
			}
			h.lc.mu.Unlock()
			if got != tt.want {
				t.Fatalf("state = %v, want %v", got, tt.want)
			}
			if tt.want == stateValid && h.lc.currentGen() != gen {
				t.Errorf("generation %d -> %d: an ignored event touched the lock", gen, h.lc.currentGen())
			}
		})
	}
}

// TestHandleChangedUntrusted covers a lockfile replaced on disk (by rename, as install or mv do) while a valid lock
// is held: a replacement that fails the trust checks is handled like a mode change, and an unparsable one is
// tolerated because it may be mid-write.
func TestHandleChangedUntrusted(t *testing.T) {
	const trustedContent = `{"user":"alice","uid":1000}`
	const garbage = `{"user": "ali`
	tests := []struct {
		name      string
		failOpen  bool
		content   string
		mode      os.FileMode
		want      attribState
		wantFile  bool
		wantAside bool
	}{
		{name: "group-writable replacement becomes corrupt", content: trustedContent, mode: 0o664,
			want: stateCorrupt, wantFile: true},
		{name: "group-writable replacement under fail_open is moved aside", failOpen: true, content: trustedContent,
			mode: 0o664, want: stateUnlocked, wantAside: true},
		{name: "unparsable replacement is tolerated", content: garbage, mode: 0o644, want: stateValid,
			wantFile: true},
		{name: "unparsable replacement under fail_open is tolerated", failOpen: true, content: garbage, mode: 0o644,
			want: stateValid, wantFile: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			h.cfg.FailOpen = tt.failOpen
			startWithoutWatcher(h)
			if err := h.lc.Lock(&lock.LockFile{User: "alice", UID: 1000}); err != nil {
				t.Fatalf("Lock() error = %v", err)
			}
			writeMode(t, h.path, tt.content, tt.mode)

			h.lc.handleChanged()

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

// TestWatcherFollowsUntrustedReplacement checks the replaced-file route end to end: a group-writable file renamed
// over a held lockfile makes the lock corrupt.
func TestWatcherFollowsUntrustedReplacement(t *testing.T) {
	h := newHarness(t)
	if err := h.lc.Start(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if err := h.lc.Lock(&lock.LockFile{User: "alice", UID: 1000}); err != nil {
		t.Fatalf("Lock() error = %v", err)
	}
	writeMode(t, h.path, `{"user":"alice","uid":1000}`, 0o664)
	waitFor(t, "watcher to mark the lock corrupt", func() bool {
		st, holder := h.observe(t)
		return st == stateCorrupt && holder == UnknownHolder
	})
}

// TestMoveAsideFailureFailsClosed checks that when fail_open asks for an untrusted lockfile to be moved aside and
// the rename fails, Status, UnlockIf and Lock leave the controller in the corrupt state instead of unlocked, and
// Status keeps answering without an error.
func TestMoveAsideFailureFailsClosed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can rename in a read-only directory")
	}
	tests := []struct {
		name string
		call func(t *testing.T, h *harness)
	}{
		{name: "status", call: func(t *testing.T, h *harness) { h.status(t) }},
		{name: "unlock", call: func(t *testing.T, h *harness) {
			if err := h.lc.UnlockIf(func(*lock.LockFile) error { return errors.New("denied") }); err == nil {
				t.Error("UnlockIf(deny) error = nil, want the check's error")
			}
		}},
		{name: "lock", call: func(t *testing.T, h *harness) {
			var already *AlreadyLockedError
			if err := h.lc.Lock(&lock.LockFile{User: "bob"}); !errors.As(err, &already) || !already.Corrupt {
				t.Errorf("Lock() error = %v, want a corrupt AlreadyLockedError", err)
			}
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			h.cfg.FailOpen = true
			dir := filepath.Dir(h.path)
			startWithoutWatcher(h)
			writeMode(t, h.path, `{"user":"mallory","uid":1001}`, 0o664)
			if err := os.Chmod(dir, 0o555); err != nil {
				t.Fatalf("Chmod() error = %v", err)
			}
			t.Cleanup(func() {
				if err := os.Chmod(dir, 0o755); err != nil {
					t.Errorf("Chmod() error = %v", err)
				}
			})

			tt.call(t, h)

			for i := 0; i < 2; i++ {
				st, lf, err := h.lc.Status()
				if err != nil {
					t.Fatalf("Status() #%d error = %v, want the corrupt state reported", i, err)
				}
				if st != lock.StatusLocked || lf.User != UnknownHolder {
					t.Fatalf("Status() #%d = %v, %+v; want locked by %q", i, st, lf, UnknownHolder)
				}
			}
			if !fileExists(h.path) {
				t.Error("lockfile gone although the move aside failed")
			}
		})
	}
}
