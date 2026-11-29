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
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"go.uber.org/zap"

	"locker/internal/config"
	"locker/internal/lock"
	"locker/internal/safeexec"
)

// UnknownHolder is the user reported by Status while the system is held by an unreadable lockfile.
const UnknownHolder = "unknown"

// CorruptLockReason is the Reason reported by Status while the system is held by an unreadable lockfile. The
// underlying error is logged rather than returned so that paths and parse details are not exposed to clients.
const CorruptLockReason = "lockfile is unreadable; run 'locker unlock' as root to clear it"

// LockController manages the lock state of the system.
type LockController interface {
	// Start restores any lock found on disk, resumes its background loops and starts following external changes
	// to the lockfile. It is idempotent.
	Start() error
	// Stop halts all background loops and waits for them to exit. The lockfile is left on disk so the lock
	// survives a daemon restart. It is idempotent.
	Stop() error
	// Lock takes the lock described by lf. It returns an error matching ErrAlreadyLocked if a lock is held in
	// memory or a lockfile (valid or not) exists on disk. Under fail_open an untrusted lockfile is moved aside
	// instead and does not block the lock; an unparsable one still does.
	Lock(lf *lock.LockFile) error
	// Unlock releases the current lock. It returns ErrNotLocked if no lock is held.
	Unlock() error
	// UnlockIf releases the current lock if check, called with a copy of the current lockfile while the lock
	// state is held, returns nil; otherwise it returns check's error and keeps the lock. check receives nil when
	// the system is held by an unreadable lockfile. A nil check always allows the unlock. It returns ErrNotLocked
	// if no lock is held.
	UnlockIf(check UnlockCheck) error
	// Status returns the current lock status and a copy of the current lockfile, if any.
	Status() (status lock.LockStatus, lf *lock.LockFile, err error)
	// Authorize is reserved for a controller-level authorization check. Nothing calls it: the server authorizes
	// every RPC from the caller's peer credentials before it reaches the controller.
	Authorize() error
	// GetUserEmail looks up the email address of a user. It gives up when ctx ends.
	GetUserEmail(ctx context.Context, username string) (string, error)
}

// Confirms that StandardLockController implements LockController.
var _ LockController = &StandardLockController{}

// StandardLockController is the default implementation of the LockController interface.
//
// All lock state is guarded by mu. Lockfile I/O is done while holding mu so decisions cannot interleave; this is
// safe because lock.ReadLockfile never blocks (no symlinks, non-blocking open, regular files only) and reads at most
// lock.MaxLockfileSize bytes, and writes and removals are single bounded operations on a local file.
//
// The system is in one of three states: unlocked (lockfile and corrupt are both
// nil), locked (lockfile is set) or held by an unreadable lockfile (corrupt is set). While Started, one directory
// watcher follows external changes to the lockfile. Each valid lock additionally gets one processing loop,
// identified by gen and cancelled through cancel.
type StandardLockController struct {
	log           *zap.Logger
	configuration *config.Configuration
	now           Clock
	sessions      SessionChecker
	pollInterval  time.Duration
	bootID        lock.BootIDSource
	runCommand    commandRunner

	mu          sync.Mutex
	lockfile    *lock.LockFile
	corrupt     error
	started     bool
	stopping    bool
	gen         uint64
	cancel      context.CancelFunc
	watchCancel context.CancelFunc

	// wg tracks every background goroutine so Stop can wait for them.
	wg sync.WaitGroup

	// checkErrMu guards checkErrs, the last error reported by each session check, which keeps a persistent
	// failure from logging a warning on every poll.
	checkErrMu sync.Mutex
	checkErrs  map[string]string
}

// NewLockController returns a LockController that stores its lockfile at configuration.LockFileLocation.
// Optional dependencies are supplied as Options; by default it uses time.Now, NopSessionChecker,
// DefaultPollInterval and lock.ReadBootID.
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
		bootID:        lock.ReadBootID,
		runCommand:    runHelper,
	}
	for _, opt := range opts {
		opt(lc)
	}
	return lc
}

// Start restores a lock left on disk by a previous run of the daemon and starts watching the lockfile.
//
// The lockfile directory is created with mode 0755 if missing; Start fails if it is owned by anyone other than root
// or the daemon's effective uid, or is writable by group or others.
//
// If the restored lock's UnlockTime has passed, the system is unlocked immediately; otherwise its processing loop
// is resumed. An unreadable or untrusted lockfile is handled according to configuration.FailOpen: when true it is moved aside
// to "<path>.corrupt-<timestamp>" and the system starts unlocked; when false it is left in place and the system
// starts held by the unreadable lockfile until Unlock is called. Any other read error is returned and leaves the
// controller unchanged.
func (lc *StandardLockController) Start() error {
	lc.mu.Lock()
	defer lc.mu.Unlock()

	if lc.started {
		return nil
	}
	dir := filepath.Dir(lc.configuration.LockFileLocation)
	if err := lock.EnsureLockDir(dir); err != nil {
		return fmt.Errorf("lockfile directory %s must be owned by root (or the daemon user) and not writable by group or others: %w", dir, err)
	}
	if err := lc.restoreLocked(); err != nil {
		return err
	}
	lc.startWatcherLocked()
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
	if lc.watchCancel != nil {
		lc.watchCancel()
		lc.watchCancel = nil
	}
	lc.lockfile = nil
	lc.corrupt = nil
	lc.mu.Unlock()

	lc.wg.Wait()

	lc.mu.Lock()
	lc.stopping = false
	lc.mu.Unlock()
	return nil
}

// Lock writes the lockfile to disk and starts the processing loop for it.
//
// Before writing, the lockfile on disk is checked as well as the in-memory state, so a lock created outside the
// controller is adopted and refused rather than overwritten. Under fail_open an untrusted lockfile is moved aside
// and the lock is taken; an unparsable one is held as corrupt and refuses the lock.
//
// The lockfile's BootID is always set by the controller from its boot ID source, overriding any value in lf, so
// session checks can tell a session of this boot from one with the same ID in a later boot. If the boot ID cannot
// be read it is left empty and a warning is logged; such a lock is treated like one from an older version.
func (lc *StandardLockController) Lock(lf *lock.LockFile) error {
	if lf == nil {
		return fmt.Errorf("%w: missing lockfile", ErrInvalidLock)
	}
	if lf.User == "" {
		return fmt.Errorf("%w: missing user", ErrInvalidLock)
	}

	lc.mu.Lock()
	defer lc.mu.Unlock()

	if !lc.lockedLocked() {
		if err := lc.adoptFromDiskLocked(); err != nil {
			return err
		}
	}
	if lc.corrupt != nil {
		return &AlreadyLockedError{Corrupt: true}
	}
	if cur := lc.lockfile; cur != nil {
		return &AlreadyLockedError{User: cur.User, UID: cur.UID, LockedAt: cur.LockedAt}
	}

	next := cloneLockfile(lf)
	next.BootID = ""
	if id, err := lc.bootID(); err != nil {
		lc.log.Warn("failed to read boot id; the lock will not be tied to this boot", zap.Error(err))
	} else {
		next.BootID = id
	}
	if err := next.WriteLockfile(lc.configuration.LockFileLocation); err != nil {
		return fmt.Errorf("write lockfile: %w", err)
	}
	lc.lockfile = next
	lc.log.Info("lock acquired", append([]zap.Field{zap.String("event", "lock")}, lockFields(next)...)...)
	lc.startLoopsLocked()
	return nil
}

// UnlockCheck decides whether the lock held by holder may be released. holder is a copy of the current lockfile,
// or nil when the system is held by an unreadable lockfile.
type UnlockCheck func(holder *lock.LockFile) error

// Unlock removes the lockfile from disk and stops the processing loop. An unreadable lockfile is moved aside to
// "<path>.corrupt-<timestamp>" instead of being deleted.
func (lc *StandardLockController) Unlock() error {
	return lc.UnlockIf(nil)
}

// UnlockIf is Unlock guarded by check, which runs while the lock state is held so that the lock it approves is
// the lock that is released. While the controller is started and holds no lock in memory, a lockfile on disk is
// adopted first, so that root can clear an unreadable lockfile that appeared while lockerd was running.
func (lc *StandardLockController) UnlockIf(check UnlockCheck) error {
	lc.mu.Lock()
	defer lc.mu.Unlock()

	if err := lc.adoptIfUnlockedLocked(); err != nil {
		return err
	}
	if !lc.lockedLocked() {
		return ErrNotLocked
	}
	if check != nil {
		var cur *lock.LockFile
		if lc.lockfile != nil {
			cur = cloneLockfile(lc.lockfile)
		}
		if err := check(cur); err != nil {
			return err
		}
	}
	holder := lc.holderLocked()
	if err := lc.unlockLocked(); err != nil {
		return err
	}
	lc.log.Info("lock released", zap.String("event", "unlock"), zap.String("cause", "requested"),
		zap.String("holder", holder))
	return nil
}

// holderLocked returns the user holding the current lock, or UnknownHolder for an unreadable lockfile. The caller
// must hold lc.mu.
func (lc *StandardLockController) holderLocked() string {
	if lc.lockfile != nil {
		return lc.lockfile.User
	}
	return UnknownHolder
}

// lockFields returns the structured log fields describing lf.
func lockFields(lf *lock.LockFile) []zap.Field {
	fields := []zap.Field{
		zap.String("holder", lf.User),
		zap.Int("uid", lf.UID),
		zap.String("reason", lf.Reason),
		zap.String("session", lf.Session),
		zap.String("tty", lf.TTY),
		zap.Bool("unlock_on_exit", lf.UnlockOnExit),
		zap.Duration("unlock_on_idle", lf.UnlockOnIdle),
		zap.Strings("allowed_users", lf.AllowedUsers),
		zap.Strings("allowed_groups", lf.AllowedGroups),
		zap.String("boot_id", lf.BootID),
	}
	if !lf.UnlockTime.IsZero() {
		fields = append(fields, zap.Time("unlock_time", lf.UnlockTime))
	}
	return fields
}

// Status returns the current lock status and a copy of the current lockfile. While the system is held by an
// unreadable lockfile it reports StatusLocked with UnknownHolder and a Reason describing the problem.
//
// While the controller is started and holds no lock in memory, the lockfile on disk is checked first, so a lockfile
// that appeared while lockerd was running but that the watcher could not adopt (an unreadable or untrusted one, which
// the PAM module enforces) is reported rather than hidden. Under fail_open an untrusted lockfile is moved aside
// instead and the system is reported unlocked.
func (lc *StandardLockController) Status() (status lock.LockStatus, lf *lock.LockFile, err error) {
	lc.mu.Lock()
	defer lc.mu.Unlock()

	if err := lc.adoptIfUnlockedLocked(); err != nil {
		return lock.StatusUnknown, nil, err
	}
	switch {
	case lc.corrupt != nil:
		return lock.StatusLocked, &lock.LockFile{
			User:   UnknownHolder,
			UID:    -1,
			Reason: CorruptLockReason,
		}, nil
	case lc.lockfile != nil:
		return lock.StatusLocked, cloneLockfile(lc.lockfile), nil
	default:
		return lock.StatusUnlocked, nil, nil
	}
}

// Authorize always returns nil. Callers are authorized by the server from their peer credentials, and the
// holder check for Unlock is passed to UnlockIf.
func (lc *StandardLockController) Authorize() error {
	return nil
}

// lockedLocked reports whether the system is held by a valid or an unreadable lockfile. The caller must hold lc.mu.
func (lc *StandardLockController) lockedLocked() bool {
	return lc.lockfile != nil || lc.corrupt != nil
}

// readLockfile reads the lockfile and treats one without a user (including JSON null) as corrupt. Untrusted
// lockfiles (see lock.ErrUntrustedLockfile) wrap lock.ErrCorruptLockfile and are therefore handled as corrupt.
func (lc *StandardLockController) readLockfile() (*lock.LockFile, error) {
	path := lc.configuration.LockFileLocation
	lf, err := lock.ReadLockfile(path)
	if err != nil {
		return nil, err
	}
	if lf.User == "" {
		return nil, fmt.Errorf("%w: %s: missing user", lock.ErrCorruptLockfile, path)
	}
	return lf, nil
}

// adoptFromDiskLocked loads a lockfile that exists on disk into an unlocked controller. A valid lockfile becomes the
// current lock and an unreadable or untrusted one is handled by holdCorruptLocked: the controller enters the corrupt
// state, or, under fail_open and for an untrusted file, the file is moved aside. A missing lockfile is not an error.
// The caller must hold lc.mu.
func (lc *StandardLockController) adoptFromDiskLocked() error {
	lf, err := lc.readLockfile()
	switch {
	case err == nil:
		lc.log.Warn("found a lockfile not tracked in memory; adopting it",
			zap.String("lockfile", lc.configuration.LockFileLocation), zap.String("user", lf.User))
		lc.lockfile = lf
		lc.startLoopsLocked()
		return nil
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case errors.Is(err, lock.ErrCorruptLockfile):
		return lc.holdCorruptLocked("found an unreadable or untrusted lockfile", err, false)
	default:
		return fmt.Errorf("read lockfile: %w", err)
	}
}

// holdCorruptLocked applies configuration.FailOpen to the unreadable or untrusted lockfile described by readErr and
// logs the outcome under msg. Any valid lock held in memory is dropped and its processing loop stopped first.
//
// The file is moved aside to "<path>.corrupt-<timestamp>" and the controller left unlocked only when FailOpen is
// true and either atStart is true or readErr is a trust failure (lock.ErrUntrustedLockfile), which matches the PAM
// module letting everyone in. A lock that is moved aside is gone: it is not restored if the file becomes trusted
// again. In every other case the controller enters the corrupt state and the file is kept, so Status reports
// UnknownHolder and only root can clear it; at runtime a parse error keeps the file because it may be mid-write.
//
// If the file cannot be moved aside the controller fails closed into the corrupt state and nil is returned, except
// at start, where the error is returned and the controller stays unlocked so Start fails. The caller must hold
// lc.mu.
func (lc *StandardLockController) holdCorruptLocked(msg string, readErr error, atStart bool) error {
	path := lc.configuration.LockFileLocation
	if lc.lockfile != nil {
		lc.lockfile = nil
		lc.stopLoopsLocked()
		lc.resetCheckErrs()
	}
	lc.corrupt = nil

	moveAside := lc.configuration.FailOpen && (atStart || errors.Is(readErr, lock.ErrUntrustedLockfile))
	if !moveAside {
		why := "fail_open is false"
		if lc.configuration.FailOpen {
			why = "the file is unparsable and may be mid-write"
		}
		lc.log.Error(msg+"; "+why+", so the system stays locked until root unlocks it",
			zap.String("lockfile", path), zap.Error(readErr))
		lc.corrupt = readErr
		return nil
	}
	aside, err := lc.moveAsideLocked()
	switch {
	case err == nil:
		lc.log.Error(msg+"; fail_open is true, so it was moved aside and the system is unlocked",
			zap.String("lockfile", path), zap.String("moved_to", aside), zap.Error(readErr))
		return nil
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case atStart:
		return fmt.Errorf("move corrupt lockfile aside: %w (read error: %v)", err, readErr)
	default:
		lc.log.Error(msg+"; fail_open is true but moving it aside failed, so the system stays locked until root "+
			"unlocks it", zap.String("lockfile", path), zap.Error(readErr), zap.NamedError("move_error", err))
		lc.corrupt = readErr
		return nil
	}
}

// adoptIfUnlockedLocked adopts a lockfile found on disk (see adoptFromDiskLocked) while the controller is started
// and holds no lock in memory. The watcher only adopts readable lockfiles, so this is how Status and UnlockIf see an
// unreadable or untrusted lockfile that appeared while lockerd was running unlocked. Nothing is adopted before Start
// or during Stop, so that no processing loop is started then. The caller must hold lc.mu.
func (lc *StandardLockController) adoptIfUnlockedLocked() error {
	if lc.lockedLocked() || !lc.started || lc.stopping {
		return nil
	}
	return lc.adoptFromDiskLocked()
}

// restoreLocked loads the lockfile from disk into memory during Start. On error the in-memory state is unchanged.
// The caller must hold lc.mu.
func (lc *StandardLockController) restoreLocked() error {
	if lc.lockedLocked() {
		// A lock taken before Start already reflects the file on disk.
		return nil
	}

	lf, err := lc.readLockfile()
	switch {
	case err == nil:
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case errors.Is(err, lock.ErrCorruptLockfile):
		return lc.holdCorruptLocked("lockfile is unreadable or untrusted at startup", err, true)
	default:
		return fmt.Errorf("restore lockfile: %w", err)
	}

	lc.lockfile = lf
	if !lf.UnlockTime.IsZero() && !lc.now().Before(lf.UnlockTime) {
		err := lc.unlockLocked()
		if err == nil {
			lc.log.Info("lock released", zap.String("event", "auto_unlock"), zap.String("cause", "unlock time reached"),
				zap.String("holder", lf.User), zap.Time("unlock_time", lf.UnlockTime))
			return nil
		}
		// Keeps the lock and lets the processing loop retry, so memory and disk stay in agreement.
		lc.log.Error("failed to unlock expired lock; retrying", zap.Error(err))
	} else {
		lc.log.Info("restored existing lock", append([]zap.Field{zap.String("event", "restore")}, lockFields(lf)...)...)
	}
	lc.startLoopsLocked()
	return nil
}

// moveAsideLocked renames the lockfile to "<path>.corrupt-<timestamp>" and returns the new path. The caller must
// hold lc.mu.
func (lc *StandardLockController) moveAsideLocked() (string, error) {
	path := lc.configuration.LockFileLocation
	aside := fmt.Sprintf("%s.corrupt-%s", path, lc.now().UTC().Format("20060102T150405.000000000Z"))
	if err := os.Rename(path, aside); err != nil {
		return "", err
	}
	return aside, nil
}

// unlockLocked removes (or, if unreadable, moves aside) the lockfile and clears the in-memory state. A lockfile
// that is already gone is not an error. The caller must hold lc.mu and the system must be locked.
func (lc *StandardLockController) unlockLocked() error {
	if lc.corrupt != nil {
		aside, err := lc.moveAsideLocked()
		switch {
		case err == nil:
			lc.log.Info("moved unreadable lockfile aside", zap.String("moved_to", aside))
		case errors.Is(err, fs.ErrNotExist):
		default:
			return fmt.Errorf("move corrupt lockfile aside: %w", err)
		}
		lc.corrupt = nil
		return nil
	}

	err := lc.lockfile.RemoveLockfile(lc.configuration.LockFileLocation)
	if err != nil && !errors.Is(err, lock.ErrNoLockfile) {
		return fmt.Errorf("remove lockfile: %w", err)
	}
	lc.lockfile = nil
	lc.stopLoopsLocked()
	lc.resetCheckErrs()
	return nil
}

// resetCheckErrs forgets the session check failures reported for a previous lock, so the first failure for the
// next lock is logged as a warning again.
func (lc *StandardLockController) resetCheckErrs() {
	lc.checkErrMu.Lock()
	defer lc.checkErrMu.Unlock()
	lc.checkErrs = nil
}

// startLoopsLocked replaces any running processing loop with one for the current lock. The caller must hold lc.mu.
func (lc *StandardLockController) startLoopsLocked() {
	lc.stopLoopsLocked()
	lc.resetCheckErrs()
	if lc.stopping {
		// The daemon is shutting down; the lock is on disk and is resumed by the next Start.
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	lc.cancel = cancel
	lc.wg.Add(1)
	go lc.process(ctx, lc.gen)
}

// stopLoopsLocked cancels the processing loop of the current lock, if any. It does not wait for it to exit. The
// caller must hold lc.mu.
func (lc *StandardLockController) stopLoopsLocked() {
	lc.gen++
	if lc.cancel != nil {
		lc.cancel()
		lc.cancel = nil
	}
}

// startWatcherLocked starts the directory watcher that follows external changes to the lockfile for as long as the
// controller is started, whether or not the system is locked. The caller must hold lc.mu.
func (lc *StandardLockController) startWatcherLocked() {
	watcher, err := lc.newWatcher()
	if err != nil {
		lc.log.Warn("failed to watch lockfile; external changes will not be detected",
			zap.String("lockfile", lc.configuration.LockFileLocation), zap.Error(err))
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	lc.watchCancel = cancel
	lc.wg.Add(1)
	go lc.watchLockfile(ctx, watcher)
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

	if err := lc.unlockLocked(); err != nil {
		lc.log.Error("failed to unlock system; retrying", zap.String("cause", reason), zap.Error(err))
		return false
	}
	lc.log.Info("lock released", zap.String("event", "auto_unlock"), zap.String("cause", reason),
		zap.String("holder", snapshot.User), zap.String("session", snapshot.Session))
	return true
}

// unlockReason returns why lf should be unlocked now, or an empty string if it should stay locked.
//
// A session check that fails never unlocks: the error is logged and the lock is kept, so a broken or unavailable
// session checker fails closed. A failure is logged as a warning when it first occurs or changes, and at debug
// level while it persists.
func (lc *StandardLockController) unlockReason(ctx context.Context, lf lock.LockFile) string {
	now := lc.now()

	if !lf.UnlockTime.IsZero() && !now.Before(lf.UnlockTime) {
		return "unlock time reached"
	}

	if lf.UnlockOnIdle > 0 {
		since, err := lc.sessions.IdleSince(ctx, lf)
		lc.reportCheck("idle", lf, err)
		if err == nil && !since.IsZero() && now.Sub(since) >= lf.UnlockOnIdle {
			return "idle time exceeded"
		}
	}

	if lf.UnlockOnExit {
		ended, err := lc.sessions.SessionEnded(ctx, lf)
		lc.reportCheck("exit", lf, err)
		if err == nil && ended {
			return "session exited"
		}
	}

	return ""
}

// reportCheck logs the outcome of the session check named kind for lf.
func (lc *StandardLockController) reportCheck(kind string, lf lock.LockFile, err error) {
	msg := ""
	if err != nil {
		msg = err.Error()
	}

	lc.checkErrMu.Lock()
	prev := lc.checkErrs[kind]
	if lc.checkErrs == nil {
		lc.checkErrs = map[string]string{}
	}
	lc.checkErrs[kind] = msg
	lc.checkErrMu.Unlock()

	switch {
	case err == nil:
		if prev != "" {
			lc.log.Info("session check recovered", zap.String("check", kind), zap.String("session", lf.Session))
		}
	case msg != prev:
		lc.log.Warn("session check failed; keeping the lock", zap.String("check", kind),
			zap.String("holder", lf.User), zap.String("session", lf.Session), zap.Error(err))
	default:
		lc.log.Debug("session check still failing; keeping the lock", zap.String("check", kind),
			zap.String("session", lf.Session), zap.Error(err))
	}
}

// newWatcher returns a watcher on the lockfile's directory. The directory is watched rather than the file because
// WriteLockfile replaces the file by rename and an unlocked system has no file to watch.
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

// watchLockfile follows external changes to the lockfile until ctx is cancelled, passing each event to
// dispatchEvent.
func (lc *StandardLockController) watchLockfile(ctx context.Context, watcher *fsnotify.Watcher) {
	defer lc.wg.Done()
	defer func() {
		if err := watcher.Close(); err != nil {
			lc.log.Debug("failed to close lockfile watcher", zap.Error(err))
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return
		case event, ok := <-watcher.Events:
			if !ok {
				return
			}
			lc.dispatchEvent(event)
		case err, ok := <-watcher.Errors:
			if !ok {
				return
			}
			lc.log.Warn("lockfile watcher error", zap.Error(err))
		}
	}
}

// dispatchEvent acts on one event from the directory watcher. A created or rewritten lockfile is adopted or
// reloaded (see handleChanged), a lockfile whose mode or owner changed is checked again (see handleAttribChanged),
// and a removed lockfile is treated as an unlock. A mode or owner change of the watched directory itself is checked
// like one of the lockfile, because the trust checks cover the directory too. Events for other files in the
// directory are ignored.
func (lc *StandardLockController) dispatchEvent(event fsnotify.Event) {
	target := filepath.Clean(lc.configuration.LockFileLocation)
	switch filepath.Clean(event.Name) {
	case target:
		switch {
		case event.Has(fsnotify.Create) || event.Has(fsnotify.Write):
			lc.handleChanged()
		case event.Has(fsnotify.Remove) || event.Has(fsnotify.Rename):
			lc.handleRemoved()
		case event.Has(fsnotify.Chmod):
			lc.handleAttribChanged()
		}
	case filepath.Dir(target):
		if event.Has(fsnotify.Chmod) {
			lc.handleAttribChanged()
		}
	}
}

// handleChanged brings the in-memory state in line with a lockfile that was created or modified on disk. The file
// is read while holding lc.mu so the decision cannot interleave with Lock or Unlock.
func (lc *StandardLockController) handleChanged() {
	lc.mu.Lock()
	defer lc.mu.Unlock()

	if !lc.started || lc.stopping {
		// A Stop is in progress; adopting now would leave a lock without a processing loop.
		return
	}

	path := lc.configuration.LockFileLocation
	lf, err := lc.readLockfile()
	if errors.Is(err, lock.ErrUntrustedLockfile) {
		// A replaced file that fails the trust checks (for example written with mode 0664) is untrusted whatever its
		// content, so it is handled like a mode change rather than as a possible partial write.
		lc.untrustedLocked("changed lockfile is not trusted", err)
		return
	}
	if err != nil {
		// A missing file is reported separately by a remove event, and an unparsable one may be mid-write by an
		// external tool, so the current state is kept. Lock still refuses while the file exists.
		if !errors.Is(err, fs.ErrNotExist) {
			lc.log.Warn("failed to read changed lockfile; keeping current state",
				zap.String("lockfile", path), zap.Error(err))
		}
		return
	}

	if lc.lockfile == nil {
		lc.log.Info("lockfile created externally; adopting it", zap.String("lockfile", path), zap.String("user", lf.User))
		lc.corrupt = nil
		lc.lockfile = lf
		lc.startLoopsLocked()
		return
	}
	if lockfilesEqual(lc.lockfile, lf) {
		// Our own write, or a no-op rewrite.
		return
	}
	lc.lockfile = lf
	lc.log.Info("lockfile modified externally; reloaded", zap.String("lockfile", path), zap.String("user", lf.User))
}

// handleAttribChanged brings the in-memory state in line with a lockfile, or lockfile directory, whose attributes
// (mode, owner or timestamps) changed on disk. The file is read again through the trust checks while holding lc.mu:
//   - a lockfile that is no longer trusted (for example made group-writable) while the controller holds a valid
//     lock, or none, is handled by untrustedLocked, so lockerd reports what the PAM module enforces;
//   - a trusted, valid lockfile while the controller is in the corrupt state is adopted as that lock;
//   - a change that leaves the trust decision as it was, such as a touch, changes nothing;
//   - an unparsable lockfile keeps the current state, as in handleChanged, since it may be mid-write.
func (lc *StandardLockController) handleAttribChanged() {
	lc.mu.Lock()
	defer lc.mu.Unlock()

	if !lc.started || lc.stopping {
		// A Stop is in progress; adopting now would leave a lock without a processing loop.
		return
	}

	path := lc.configuration.LockFileLocation
	lf, err := lc.readLockfile()
	switch {
	case err == nil:
		if lc.lockfile != nil {
			// The lock is still trusted; a touch or a mode change that keeps it trusted changes nothing.
			return
		}
		if lc.corrupt != nil {
			lc.log.Info("lockfile is trusted again; adopting it", zap.String("lockfile", path), zap.String("user", lf.User))
		} else {
			lc.log.Info("lockfile found after an attribute change; adopting it", zap.String("lockfile", path),
				zap.String("user", lf.User))
		}
		lc.corrupt = nil
		lc.lockfile = lf
		lc.startLoopsLocked()
	case errors.Is(err, fs.ErrNotExist):
		// A missing file is reported separately by a remove event.
	case errors.Is(err, lock.ErrUntrustedLockfile):
		lc.untrustedLocked("lockfile is no longer trusted after an attribute change", err)
	case errors.Is(err, lock.ErrCorruptLockfile):
		// Unparsable: already held as corrupt if it was adopted that way, otherwise possibly mid-write.
	default:
		lc.log.Warn("failed to read lockfile after an attribute change; keeping current state",
			zap.String("lockfile", path), zap.Error(err))
	}
}

// untrustedLocked handles a lockfile found to fail the trust checks by a watcher event: unless the controller is
// already in the corrupt state, holdCorruptLocked applies fail_open to it. The caller must hold lc.mu.
func (lc *StandardLockController) untrustedLocked(msg string, readErr error) {
	if lc.corrupt != nil {
		// Already held as corrupt; the trust decision did not change.
		return
	}
	if err := lc.holdCorruptLocked(msg, readErr, false); err != nil {
		// Not expected outside Start, where a failed move aside falls back to the corrupt state.
		lc.log.Error("failed to handle untrusted lockfile", zap.Error(err))
	}
}

// handleRemoved clears the lock if the lockfile is really gone.
func (lc *StandardLockController) handleRemoved() {
	lc.mu.Lock()
	defer lc.mu.Unlock()

	if !lc.started || lc.stopping {
		return
	}

	if !lc.lockedLocked() {
		return
	}
	path := lc.configuration.LockFileLocation
	if _, err := os.Stat(path); err == nil {
		// The file was replaced rather than removed.
		return
	}
	lc.log.Info("lockfile removed externally; treating system as unlocked", zap.String("lockfile", path))
	lc.lockfile = nil
	lc.corrupt = nil
	lc.stopLoopsLocked()
}

// lockfilesEqual reports whether a and b describe the same lock.
func lockfilesEqual(a, b *lock.LockFile) bool {
	return a.User == b.User && a.UID == b.UID && a.Reason == b.Reason && a.Email == b.Email &&
		a.Session == b.Session && a.TTY == b.TTY && a.UnlockTime.Equal(b.UnlockTime) &&
		a.UnlockOnExit == b.UnlockOnExit && a.UnlockOnIdle == b.UnlockOnIdle &&
		slices.Equal(a.AllowedUsers, b.AllowedUsers) && slices.Equal(a.AllowedGroups, b.AllowedGroups) &&
		a.LockedAt.Equal(b.LockedAt) && a.BootID == b.BootID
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

// EmailTimeout bounds each email lookup.
const EmailTimeout = 5 * time.Second

// validEmailUser matches the user names GetUserEmail passes to dbus-send: letters, digits, dots, underscores, "@"
// and hyphens, not starting with a hyphen, so that dotted and domain-qualified SSSD names (john.doe,
// john.doe@example.com) are looked up. The name is passed with a "string:" prefix, so it is never an option.
var validEmailUser = regexp.MustCompile(`^[A-Za-z0-9._@][A-Za-z0-9._@-]*$`)

// infoPipeMissingMarkers are fragments of the dbus-send output that mean the SSSD InfoPipe service is not
// available on this host, which is the normal case wherever SSSD (or its InfoPipe responder) is not installed.
var infoPipeMissingMarkers = []string{
	"org.freedesktop.DBus.Error.ServiceUnknown",
	"sssd.infopipe was not provided",
}

// commandRunner runs the helper program name with args and returns its combined output. It is injectable so tests
// can exercise the handling of the output without running the program.
type commandRunner func(ctx context.Context, name string, args ...string) ([]byte, error)

// runHelper is the default commandRunner. It resolves name in the fixed system directories of safeexec.Dirs, runs it
// with a minimal environment and kills it when ctx ends.
func runHelper(ctx context.Context, name string, args ...string) ([]byte, error) {
	path, err := safeexec.Lookup(name)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = []string{"PATH=" + safeexec.Path, "LC_ALL=C"}
	cmd.WaitDelay = time.Second
	return cmd.CombinedOutput()
}

// infoPipeMissing reports whether a failed dbus-send call, with error err and output output, failed only because
// the SSSD InfoPipe service (or dbus-send itself) is not available.
func infoPipeMissing(err error, output []byte) bool {
	if errors.Is(err, safeexec.ErrNotFound) {
		return true
	}
	for _, marker := range infoPipeMissingMarkers {
		if strings.Contains(string(output), marker) {
			return true
		}
	}
	return false
}

// emailReply matches the string values in a dbus-send reply, such as: string "someone@example.com".
var emailReply = regexp.MustCompile(`string "([^"]+)"`)

// GetUserEmail asks SSSD's InfoPipe for the mail attribute of userName with dbus-send and returns the first
// address in the reply. lockerd runs as root, so dbus-send is run directly rather than through sudo, which would
// also be blocked by the unit's NoNewPrivileges setting. dbus-send is resolved in the fixed system directories of
// safeexec.Dirs and is killed when ctx ends or after EmailTimeout.
//
// A host without the InfoPipe service (or without dbus-send) and a user without a mail attribute are the normal
// case on most systems: GetUserEmail logs them at debug level and returns an empty address and no error. Other
// failures, such as a timeout or an unexpected D-Bus error, are returned.
func (lc *StandardLockController) GetUserEmail(ctx context.Context, userName string) (string, error) {
	if !validEmailUser.MatchString(userName) {
		return "", errors.New("invalid username format")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, EmailTimeout)
	defer cancel()

	output, err := lc.runCommand(ctx, "dbus-send",
		"--print-reply",
		"--system",
		"--dest=org.freedesktop.sssd.infopipe",
		"/org/freedesktop/sssd/infopipe",
		"org.freedesktop.sssd.infopipe.GetUserAttr",
		"string:"+userName,
		"array:string:mail",
	)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return "", fmt.Errorf("email lookup for %s did not finish: %w", userName, cerr)
		}
		if infoPipeMissing(err, output) {
			lc.log.Debug("SSSD InfoPipe is not available; no email address", zap.String("user", userName),
				zap.Error(err))
			return "", nil
		}
		return "", fmt.Errorf("failed to run dbus-send command: %w; output: %s", err, output)
	}

	// Returns the first value that is not the attribute name "mail" itself.
	for _, m := range emailReply.FindAllStringSubmatch(string(output), -1) {
		if len(m) > 1 && strings.ToLower(m[1]) != "mail" {
			return m[1], nil
		}
	}
	lc.log.Debug("SSSD InfoPipe has no email address for the user", zap.String("user", userName))
	return "", nil
}
