// Package session reports whether the login session holding a lock has ended or gone idle, using systemd-logind
// (through loginctl) and the session's terminal.
//
// The session ID and TTY are taken from the lockfile, which the CLI fills in today. They are therefore only as
// trustworthy as the caller that created the lock, and are validated before use: the session ID is passed to
// loginctl as a separate argument (no shell is involved) and must be alphanumeric, and the TTY must name a device
// directly under /dev.
package session

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"locker/internal/lock"
)

// DefaultLoginctl is the loginctl binary run by default. It is resolved through PATH.
const DefaultLoginctl = "loginctl"

// DefaultTimeout bounds each loginctl invocation.
const DefaultTimeout = 5 * time.Second

// DefaultDevDir is the directory TTY names are resolved against.
const DefaultDevDir = "/dev"

// ErrSessionNotFound is returned (wrapped) by IdleSince when logind no longer knows the session.
var ErrSessionNotFound = errors.New("session not found")

// ErrInvalidSession is returned (wrapped) when the lockfile has no session ID or one that is not alphanumeric.
var ErrInvalidSession = errors.New("invalid session id")

// ErrInvalidTTY is returned (wrapped) when a TTY name does not refer to a device directly under the device
// directory.
var ErrInvalidTTY = errors.New("invalid tty")

// sessionIDPattern matches logind session IDs, such as "3" or "c12".
var sessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9]{1,64}$`)

// ttyPattern matches terminal names relative to /dev, such as "pts/3", "tty1" or "ttyS0".
var ttyPattern = regexp.MustCompile(`^(pts/[0-9]{1,9}|tty[A-Za-z0-9]{1,16})$`)

// Runner runs the command name with args and returns its standard output and standard error. It must not use a
// shell. A non-zero exit status is reported as a non-nil error.
type Runner func(ctx context.Context, name string, args ...string) (stdout, stderr []byte, err error)

// StatFunc returns information about the file at path without following a final symlink, like os.Lstat.
type StatFunc func(path string) (fs.FileInfo, error)

// Info is the subset of logind session properties used by Checker.
type Info struct {
	// State is "online", "active" or "closing".
	State string
	// Active reports whether the session is in the foreground of its seat.
	Active bool
	// Remote reports whether the session was opened over the network, such as over SSH.
	Remote bool
	// Type is the session type, such as "tty", "x11" or "wayland".
	Type string
	// TTY is the session's terminal relative to /dev, such as "pts/3", or empty.
	TTY string
	// IdleHint reports whether logind considers the session idle.
	IdleHint bool
	// IdleSince is when the session became idle according to logind, or the zero time if unknown.
	IdleSince time.Time
}

// Checker reports on logind sessions. It implements the controller's SessionChecker interface. The zero value is
// not usable; create one with New. A Checker is safe for concurrent use.
type Checker struct {
	run      Runner
	stat     StatFunc
	loginctl string
	devDir   string
	timeout  time.Duration
}

// Option configures a Checker.
type Option func(*Checker)

// WithRunner sets the function used to run loginctl. A nil runner is ignored.
func WithRunner(r Runner) Option {
	return func(c *Checker) {
		if r != nil {
			c.run = r
		}
	}
}

// WithStat sets the function used to inspect TTY devices. A nil function is ignored.
func WithStat(f StatFunc) Option {
	return func(c *Checker) {
		if f != nil {
			c.stat = f
		}
	}
}

// WithLoginctl sets the loginctl binary. An empty path is ignored.
func WithLoginctl(path string) Option {
	return func(c *Checker) {
		if path != "" {
			c.loginctl = path
		}
	}
}

// WithDevDir sets the directory TTY names are resolved against. An empty path is ignored.
func WithDevDir(dir string) Option {
	return func(c *Checker) {
		if dir != "" {
			c.devDir = dir
		}
	}
}

// WithTimeout bounds each loginctl invocation. Non-positive values are ignored.
func WithTimeout(d time.Duration) Option {
	return func(c *Checker) {
		if d > 0 {
			c.timeout = d
		}
	}
}

// New returns a Checker configured by opts. By default it runs DefaultLoginctl with ExecRunner, resolves TTYs
// under DefaultDevDir with os.Lstat and bounds each invocation by DefaultTimeout.
func New(opts ...Option) *Checker {
	c := &Checker{
		run:      ExecRunner,
		stat:     os.Lstat,
		loginctl: DefaultLoginctl,
		devDir:   DefaultDevDir,
		timeout:  DefaultTimeout,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

// ExecRunner runs a command directly, without a shell, with a minimal environment (PATH and LC_ALL=C, so error
// messages are not translated).
func ExecRunner(ctx context.Context, name string, args ...string) (stdout, stderr []byte, err error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C", "SYSTEMD_PAGER=", "SYSTEMD_COLORS=0"}
	var out, errOut bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	err = cmd.Run()
	return out.Bytes(), errOut.Bytes(), err
}

// ValidateSessionID returns an error wrapping ErrInvalidSession unless id looks like a logind session ID.
func ValidateSessionID(id string) error {
	if !sessionIDPattern.MatchString(id) {
		return fmt.Errorf("%w: %q", ErrInvalidSession, id)
	}
	return nil
}

// Query returns the logind properties of session id. It returns an error wrapping ErrSessionNotFound when logind
// no longer knows the session, and ErrInvalidSession when id is malformed.
//
// The properties are read as "Key=Value" lines rather than with --value, because --value prints values in the
// order logind exposes them rather than the order requested.
func (c *Checker) Query(ctx context.Context, id string) (Info, error) {
	if err := ValidateSessionID(id); err != nil {
		return Info{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	args := []string{"show-session", "--no-pager"}
	for _, p := range []string{"State", "Active", "Remote", "Type", "TTY", "IdleHint", "IdleSinceHint"} {
		args = append(args, "-p", p)
	}
	args = append(args, "--", id)

	stdout, stderr, err := c.run(ctx, c.loginctl, args...)
	if err != nil {
		msg := strings.TrimSpace(string(stderr))
		if isNoSession(msg) {
			return Info{}, fmt.Errorf("%w: %s", ErrSessionNotFound, id)
		}
		if msg != "" {
			return Info{}, fmt.Errorf("loginctl show-session %s: %w: %s", id, err, msg)
		}
		return Info{}, fmt.Errorf("loginctl show-session %s: %w", id, err)
	}
	return parseInfo(stdout)
}

// isNoSession reports whether a loginctl error message says the session does not exist.
func isNoSession(msg string) bool {
	return strings.Contains(msg, "No session") || strings.Contains(msg, "NoSuchSession")
}

// parseInfo parses "Key=Value" lines printed by loginctl show-session.
func parseInfo(out []byte) (Info, error) {
	var info Info
	seen := map[string]bool{}
	for _, line := range strings.Split(string(out), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		seen[key] = true
		switch key {
		case "State":
			info.State = value
		case "Active":
			info.Active = value == "yes"
		case "Remote":
			info.Remote = value == "yes"
		case "Type":
			info.Type = value
		case "TTY":
			info.TTY = value
		case "IdleHint":
			info.IdleHint = value == "yes"
		case "IdleSinceHint":
			usec, err := strconv.ParseUint(value, 10, 64)
			if err != nil {
				return Info{}, fmt.Errorf("parse IdleSinceHint %q: %w", value, err)
			}
			if usec > 0 {
				info.IdleSince = time.UnixMicro(int64(usec))
			}
		}
	}
	if !seen["State"] {
		return Info{}, errors.New("loginctl output has no State property")
	}
	return info, nil
}

// SessionEnded reports whether the session recorded in lf has ended: logind no longer knows it, or it is in the
// "closing" state (the user has logged out, even if processes linger). Any other failure, including a missing or
// malformed session ID, is returned as an error; the controller logs it and keeps the lock, so the check fails
// closed.
func (c *Checker) SessionEnded(ctx context.Context, lf lock.LockFile) (bool, error) {
	info, err := c.Query(ctx, lf.Session)
	if err != nil {
		if errors.Is(err, ErrSessionNotFound) {
			return true, nil
		}
		return false, err
	}
	return info.State == "closing", nil
}

// IdleSince returns when the session recorded in lf last saw activity if it is idle, or the zero time if it is
// active now. It combines two signals and reports the most recent activity of the two, so a lock is never
// released while either shows the user at work:
//
//   - logind's IdleHint/IdleSinceHint. Graphical sessions (x11, wayland, mir) maintain it, so IdleHint=no means
//     active now. Text sessions, including SSH, often never set it, so there it only counts when IdleHint=yes.
//   - The access and modification times of the session's TTY device, like w(1): reading input updates the access
//     time and writing output updates the modification time. The TTY reported by logind is preferred over the
//     one in the lockfile.
//
// A text session without a TTY is idle only if logind says so with a timestamp; otherwise it is reported as
// active. Any failure, including a
// session logind no longer knows (ErrSessionNotFound), is returned as an error and the controller keeps the lock.
func (c *Checker) IdleSince(ctx context.Context, lf lock.LockFile) (time.Time, error) {
	info, err := c.Query(ctx, lf.Session)
	if err != nil {
		return time.Time{}, err
	}

	if isGraphical(info.Type) {
		if !info.IdleHint {
			return time.Time{}, nil
		}
		// A graphical session's terminal, if any, does not see its input, so only logind is consulted.
		return info.IdleSince, nil
	}

	// IdleHint=yes without a timestamp gives no lower bound on the idle time, so only the TTY decides then.
	var last time.Time
	if info.IdleHint && !info.IdleSince.IsZero() {
		last = info.IdleSince
	}

	tty := info.TTY
	if tty == "" {
		tty = lf.TTY
	}
	if tty == "" {
		return last, nil
	}
	ttyActivity, err := c.ttyActivity(tty)
	if err != nil {
		return time.Time{}, err
	}
	if ttyActivity.After(last) {
		last = ttyActivity
	}
	return last, nil
}

// isGraphical reports whether logind maintains the idle hint for sessions of type t.
func isGraphical(t string) bool {
	switch t {
	case "x11", "wayland", "mir":
		return true
	}
	return false
}

// ttyActivity returns the later of the access and modification times of tty, a name relative to the device
// directory (a leading "/dev/" is accepted).
func (c *Checker) ttyActivity(tty string) (time.Time, error) {
	name := strings.TrimPrefix(tty, "/dev/")
	if !ttyPattern.MatchString(name) {
		return time.Time{}, fmt.Errorf("%w: %q", ErrInvalidTTY, tty)
	}
	path := filepath.Join(c.devDir, name)
	info, err := c.stat(path)
	if err != nil {
		return time.Time{}, fmt.Errorf("stat tty: %w", err)
	}
	if info.Mode()&fs.ModeSymlink != 0 || info.IsDir() {
		return time.Time{}, fmt.Errorf("%w: %s is not a terminal device", ErrInvalidTTY, path)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return info.ModTime(), nil
	}
	atime := time.Unix(st.Atim.Unix())
	mtime := time.Unix(st.Mtim.Unix())
	if atime.After(mtime) {
		return atime, nil
	}
	return mtime, nil
}
