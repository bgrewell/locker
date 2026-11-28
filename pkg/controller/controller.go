// Package controller holds the lock state of lockerd and runs the background loops that release a lock when one
// of its unlock conditions is met.
package controller

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"go.uber.org/zap"

	"locker/internal/config"
	"locker/internal/lock"
)

// LockController manages the lock state of the system.
type LockController interface {
	// Start restores any lock found on disk and resumes its background loops. It is idempotent.
	Start() error
	// Stop halts all background loops and waits for them to exit. The lockfile is left on disk so the lock
	// survives a daemon restart. It is idempotent.
	Stop() error
	// Lock takes the lock described by lf. It returns an error matching ErrAlreadyLocked if a lock is held.
	Lock(lf *lock.LockFile) error
	// Unlock releases the current lock. It returns ErrNotLocked if no lock is held.
	Unlock() error
	// Status returns the current lock status and a copy of the current lockfile, if any.
	Status() (status lock.LockStatus, lf *lock.LockFile, err error)
	// Authorize checks whether the caller may change the lock.
	Authorize() error
	// GetUserEmail looks up the email address of a user.
	GetUserEmail(username string) (string, error)
}

// Confirm that StandardLockController implements LockController
var _ LockController = &StandardLockController{}

// StandardLockController is the default implementation of the LockController interface.
//
// All lock state is guarded by mu. Each lock gets its own run, identified by gen and cancelled through cancel,
// consisting of exactly one lockfile watcher and one condition-processing loop.
type StandardLockController struct {
	log           *zap.Logger
	configuration *config.Configuration
	now           Clock
	sessions      SessionChecker
	pollInterval  time.Duration

	mu       sync.Mutex
	lockfile *lock.LockFile
	started  bool
	stopping bool
	gen      uint64
	cancel   context.CancelFunc

	// wg tracks every background goroutine so Stop can wait for them.
	wg sync.WaitGroup
}

// NewLockController returns a LockController that stores its lockfile at configuration.LockFileLocation.
// Optional dependencies are supplied as Options; by default it uses time.Now, NopSessionChecker and
// DefaultPollInterval.
func NewLockController(configuration *config.Configuration, log *zap.Logger, opts ...Option) LockController {
	return newStandardLockController(configuration, log, opts...)
}

func newStandardLockController(configuration *config.Configuration, log *zap.Logger, opts ...Option) *StandardLockController {
	if log == nil {
		log = zap.NewNop()
	}
	lc := &StandardLockController{
		configuration: configuration,
		log:           log,
		now:           time.Now,
		sessions:      NopSessionChecker{},
		pollInterval:  DefaultPollInterval,
	}
	for _, opt := range opts {
		opt(lc)
	}
	return lc
}

// Start restores a lock left on disk by a previous run of the daemon.
//
// If the restored lock's UnlockTime has passed, the system is unlocked immediately; otherwise its background loops
// are resumed. A lockfile that cannot be parsed is logged, renamed to "<path>.corrupt-<timestamp>" and the system
// starts unlocked. Any other read error is returned so the daemon does not run with state that disagrees with what
// the PAM module sees.
func (lc *StandardLockController) Start() error {
	lc.mu.Lock()
	defer lc.mu.Unlock()

	if lc.started {
		return nil
	}
	if err := lc.restoreLocked(); err != nil {
		return err
	}
	lc.started = true
	return nil
}

// Stop cancels the background loops and waits for them to exit. The lockfile stays on disk and is restored by the
// next Start.
func (lc *StandardLockController) Stop() error {
	lc.mu.Lock()
	lc.started = false
	lc.stopping = true
	lc.stopLoopsLocked()
	lc.lockfile = nil
	lc.mu.Unlock()

	lc.wg.Wait()

	lc.mu.Lock()
	lc.stopping = false
	lc.mu.Unlock()
	return nil
}

// Lock writes the lockfile to disk and starts the background loops for it.
func (lc *StandardLockController) Lock(lf *lock.LockFile) error {
	if lf == nil {
		return fmt.Errorf("%w: missing lockfile", ErrInvalidLock)
	}

	lc.mu.Lock()
	defer lc.mu.Unlock()

	if cur := lc.lockfile; cur != nil {
		return &AlreadyLockedError{User: cur.User, UID: cur.UID, LockedAt: cur.LockedAt}
	}

	next := cloneLockfile(lf)
	if err := next.WriteLockfile(lc.configuration.LockFileLocation); err != nil {
		return fmt.Errorf("write lockfile: %w", err)
	}
	lc.lockfile = next
	lc.startLoopsLocked()
	return nil
}

// Unlock removes the lockfile from disk and stops the background loops.
func (lc *StandardLockController) Unlock() error {
	lc.mu.Lock()
	defer lc.mu.Unlock()

	if lc.lockfile == nil {
		return ErrNotLocked
	}
	return lc.unlockLocked()
}

// Status returns the current lock status and a copy of the current lockfile.
func (lc *StandardLockController) Status() (status lock.LockStatus, lf *lock.LockFile, err error) {
	lc.mu.Lock()
	defer lc.mu.Unlock()

	if lc.lockfile == nil {
		return lock.StatusUnlocked, nil, nil
	}
	return lock.StatusLocked, cloneLockfile(lc.lockfile), nil
}

// Authorize checks if the user is authorized to unlock the system.
func (lc *StandardLockController) Authorize() error {
	return nil
}

// restoreLocked loads the lockfile from disk into memory. The caller must hold lc.mu.
func (lc *StandardLockController) restoreLocked() error {
	if lc.lockfile != nil {
		// A lock taken before Start already reflects the file on disk.
		return nil
	}

	path := lc.configuration.LockFileLocation
	lf, err := lock.ReadLockfile(path)
	switch {
	case err == nil:
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case errors.Is(err, lock.ErrCorruptLockfile):
		aside := fmt.Sprintf("%s.corrupt-%s", path, lc.now().UTC().Format("20060102T150405.000000000Z"))
		if rerr := os.Rename(path, aside); rerr != nil {
			return fmt.Errorf("move corrupt lockfile aside: %w (read error: %v)", rerr, err)
		}
		lc.log.Error("lockfile is corrupt; moved it aside and starting unlocked",
			zap.String("lockfile", path), zap.String("moved_to", aside), zap.Error(err))
		return nil
	default:
		return fmt.Errorf("restore lockfile: %w", err)
	}

	lc.lockfile = lf
	if !lf.UnlockTime.IsZero() && !lc.now().Before(lf.UnlockTime) {
		lc.log.Info("restored lock has expired; unlocking",
			zap.String("user", lf.User), zap.Time("unlock_time", lf.UnlockTime))
		return lc.unlockLocked()
	}

	lc.log.Info("restored existing lock", zap.String("user", lf.User), zap.Int("uid", lf.UID))
	lc.startLoopsLocked()
	return nil
}

// unlockLocked removes the lockfile and clears the in-memory state. A lockfile that is already gone is not an
// error. The caller must hold lc.mu and lc.lockfile must be non-nil.
func (lc *StandardLockController) unlockLocked() error {
	err := lc.lockfile.RemoveLockfile(lc.configuration.LockFileLocation)
	if err != nil && !errors.Is(err, lock.ErrNoLockfile) {
		return fmt.Errorf("remove lockfile: %w", err)
	}
	lc.lockfile = nil
	lc.stopLoopsLocked()
	return nil
}

// startLoopsLocked replaces any running loops with one watcher and one processing loop for the current lock.
// The caller must hold lc.mu.
func (lc *StandardLockController) startLoopsLocked() {
	lc.stopLoopsLocked()
	if lc.stopping {
		// The daemon is shutting down; the lock is on disk and is resumed by the next Start.
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	lc.cancel = cancel
	gen := lc.gen

	watcher, err := lc.newWatcher()
	if err != nil {
		lc.log.Warn("failed to watch lockfile; external changes will not be detected",
			zap.String("lockfile", lc.configuration.LockFileLocation), zap.Error(err))
	} else {
		lc.wg.Add(1)
		go lc.watchLockfile(ctx, gen, watcher)
	}

	lc.wg.Add(1)
	go lc.process(ctx, gen)
}

// stopLoopsLocked cancels the loops of the current lock, if any. It does not wait for them to exit. The caller
// must hold lc.mu.
func (lc *StandardLockController) stopLoopsLocked() {
	lc.gen++
	if lc.cancel != nil {
		lc.cancel()
		lc.cancel = nil
	}
}

// process evaluates the unlock conditions of the lock started as generation gen every poll interval until the
// lock is released or ctx is cancelled.
func (lc *StandardLockController) process(ctx context.Context, gen uint64) {
	defer lc.wg.Done()

	ticker := time.NewTicker(lc.pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if done := lc.evaluate(ctx, gen); done {
			return
		}
	}
}

// evaluate checks the unlock conditions once and unlocks the system if one is met. It returns true when the loop
// for generation gen should exit.
func (lc *StandardLockController) evaluate(ctx context.Context, gen uint64) bool {
	lc.mu.Lock()
	if lc.gen != gen || lc.lockfile == nil {
		lc.mu.Unlock()
		return true
	}
	snapshot := lc.lockfile
	lc.mu.Unlock()

	// The session checker may be slow, so the conditions are evaluated without holding the lock.
	reason := lc.unlockReason(ctx, *snapshot)
	if reason == "" {
		return false
	}

	lc.mu.Lock()
	defer lc.mu.Unlock()
	if lc.gen != gen || lc.lockfile == nil {
		return true
	}
	if lc.lockfile != snapshot {
		// The lockfile was replaced while the conditions were evaluated; re-evaluates on the next tick.
		return false
	}

	lc.log.Info("unlocking system", zap.String("reason", reason), zap.String("user", snapshot.User))
	if err := lc.unlockLocked(); err != nil {
		lc.log.Error("failed to unlock system; retrying", zap.String("reason", reason), zap.Error(err))
		return false
	}
	return true
}

// unlockReason returns why lf should be unlocked now, or an empty string if it should stay locked.
func (lc *StandardLockController) unlockReason(ctx context.Context, lf lock.LockFile) string {
	now := lc.now()

	if !lf.UnlockTime.IsZero() && !now.Before(lf.UnlockTime) {
		return "unlock time reached"
	}

	if lf.UnlockOnIdle > 0 {
		since, err := lc.sessions.IdleSince(ctx, lf)
		if err != nil {
			lc.log.Warn("failed to check session idle time", zap.String("session", lf.Session), zap.Error(err))
		} else if !since.IsZero() && now.Sub(since) >= lf.UnlockOnIdle {
			return "idle time exceeded"
		}
	}

	if lf.UnlockOnExit {
		ended, err := lc.sessions.SessionEnded(ctx, lf)
		if err != nil {
			lc.log.Warn("failed to check session state", zap.String("session", lf.Session), zap.Error(err))
		} else if ended {
			return "session exited"
		}
	}

	return ""
}

// newWatcher returns a watcher on the lockfile's directory. The directory is watched rather than the file because
// WriteLockfile replaces the file by rename, which would orphan a watch on the file itself.
func (lc *StandardLockController) newWatcher() (*fsnotify.Watcher, error) {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	if err := watcher.Add(filepath.Dir(lc.configuration.LockFileLocation)); err != nil {
		if cerr := watcher.Close(); cerr != nil {
			lc.log.Debug("failed to close lockfile watcher", zap.Error(cerr))
		}
		return nil, err
	}
	return watcher, nil
}

// watchLockfile follows external changes to the lockfile for the lock started as generation gen. A rewritten
// lockfile replaces the in-memory copy; a removed lockfile is treated as an unlock.
func (lc *StandardLockController) watchLockfile(ctx context.Context, gen uint64, watcher *fsnotify.Watcher) {
	defer lc.wg.Done()
	defer func() {
		if err := watcher.Close(); err != nil {
			lc.log.Debug("failed to close lockfile watcher", zap.Error(err))
		}
	}()

	target := filepath.Clean(lc.configuration.LockFileLocation)
	for {
		select {
		case <-ctx.Done():
			return
		case event, ok := <-watcher.Events:
			if !ok {
				return
			}
			if filepath.Clean(event.Name) != target {
				continue
			}
			switch {
			case event.Has(fsnotify.Create) || event.Has(fsnotify.Write):
				lc.reload(gen)
			case event.Has(fsnotify.Remove) || event.Has(fsnotify.Rename):
				if lc.handleRemoved(gen) {
					return
				}
			}
		case err, ok := <-watcher.Errors:
			if !ok {
				return
			}
			lc.log.Warn("lockfile watcher error", zap.Error(err))
		}
	}
}

// reload replaces the in-memory lockfile with the one on disk if generation gen is still current.
func (lc *StandardLockController) reload(gen uint64) {
	path := lc.configuration.LockFileLocation
	lf, err := lock.ReadLockfile(path)
	if err != nil {
		// A missing file is reported separately by a remove event; anything else keeps the previous state.
		if !errors.Is(err, fs.ErrNotExist) {
			lc.log.Warn("failed to reload modified lockfile; keeping previous state",
				zap.String("lockfile", path), zap.Error(err))
		}
		return
	}

	lc.mu.Lock()
	defer lc.mu.Unlock()
	if lc.gen != gen || lc.lockfile == nil {
		return
	}
	lc.lockfile = lf
	lc.log.Info("lockfile modified externally; reloaded", zap.String("lockfile", path), zap.String("user", lf.User))
}

// handleRemoved clears the lock if the lockfile is really gone and generation gen is still current. It returns
// true when the watcher should exit.
func (lc *StandardLockController) handleRemoved(gen uint64) bool {
	lc.mu.Lock()
	defer lc.mu.Unlock()

	if lc.gen != gen || lc.lockfile == nil {
		return true
	}
	path := lc.configuration.LockFileLocation
	if _, err := os.Stat(path); err == nil {
		// The file was replaced rather than removed.
		return false
	}
	lc.log.Info("lockfile removed externally; treating system as unlocked", zap.String("lockfile", path))
	lc.lockfile = nil
	lc.stopLoopsLocked()
	return true
}

// cloneLockfile returns a deep copy of lf so callers cannot mutate controller state.
func cloneLockfile(lf *lock.LockFile) *lock.LockFile {
	cp := *lf
	if lf.AllowedUsers != nil {
		cp.AllowedUsers = append([]string(nil), lf.AllowedUsers...)
	}
	if lf.AllowedGroups != nil {
		cp.AllowedGroups = append([]string(nil), lf.AllowedGroups...)
	}
	return &cp
}

// GetUserEmail attempts to obtain the user's email by invoking dbus-send.
// It executes the command and parses its output for a valid email address.
func (lc *StandardLockController) GetUserEmail(userName string) (string, error) {

	// Validate the username to allow only letters, digits, underscores, and hyphens.
	validUser := regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
	if !validUser.MatchString(userName) {
		return "", errors.New("invalid username format")
	}

	cmd := exec.Command("sudo", "dbus-send",
		"--print-reply",
		"--system",
		"--dest=org.freedesktop.sssd.infopipe",
		"/org/freedesktop/sssd/infopipe",
		"org.freedesktop.sssd.infopipe.GetUserAttr",
		"string:"+userName,
		"array:string:mail",
	)

	output, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("failed to run dbus-send command: %w; output: %s", err, output)
	}

	// Regex to find lines like: string "someone@example.com"
	re := regexp.MustCompile(`string "([^"]+)"`)
	matches := re.FindAllStringSubmatch(string(output), -1)
	if len(matches) == 0 {
		return "", fmt.Errorf("no email found in dbus-send output")
	}

	// Return the first match that isn’t the literal "mail".
	for _, m := range matches {
		if len(m) > 1 && strings.ToLower(m[1]) != "mail" {
			return m[1], nil
		}
	}

	return "", fmt.Errorf("no valid email found in dbus-send output")
}
