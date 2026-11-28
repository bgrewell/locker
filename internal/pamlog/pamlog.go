// Package pamlog is the logger of the PAM module. The module runs inside sshd, login and other host processes, so
// it must never write to their stdout or stderr; it sends its diagnostics to syslog instead.
//
// A Logger opens its syslog connection only when the first message is written, so a PAM call that logs nothing
// never dials /dev/log, and it silently drops messages when syslog is unavailable.
package pamlog

import (
	"fmt"
	"log/syslog"
	"sync"
)

// Tag identifies the PAM module's messages in the system log.
const Tag = "pam_locker"

// DebugArg is the PAM module argument that enables debug messages, as in "account required pam_locker.so debug".
const DebugArg = "debug"

// Writer is the part of *syslog.Writer a Logger uses.
type Writer interface {
	// Warning logs a message at warning priority.
	Warning(msg string) error
	// Debug logs a message at debug priority.
	Debug(msg string) error
	// Close closes the connection.
	Close() error
}

// DialFunc opens a connection to the system log.
type DialFunc func() (Writer, error)

// DialSyslog connects to the local syslog daemon with facility LOG_AUTHPRIV and tag Tag.
func DialSyslog() (Writer, error) {
	w, err := syslog.New(syslog.LOG_AUTHPRIV|syslog.LOG_NOTICE, Tag)
	if err != nil {
		// Returns a nil interface rather than an interface holding a nil *syslog.Writer.
		return nil, err
	}
	return w, nil
}

// Logger sends PAM module diagnostics to syslog. It is safe for concurrent use. Create one with New for each PAM
// call and Close it when the call returns.
type Logger struct {
	dial  DialFunc
	debug bool

	mu     sync.Mutex
	w      Writer
	dialed bool
}

// Option configures a Logger.
type Option func(*Logger)

// WithDial sets the function that opens the syslog connection. A nil function is ignored. The default is
// DialSyslog.
func WithDial(f DialFunc) Option {
	return func(l *Logger) {
		if f != nil {
			l.dial = f
		}
	}
}

// New returns a Logger. Debug messages are emitted only when debug is true.
func New(debug bool, opts ...Option) *Logger {
	l := &Logger{dial: DialSyslog, debug: debug}
	for _, opt := range opts {
		if opt != nil {
			opt(l)
		}
	}
	return l
}

// writer returns the syslog writer, opening it on first use. It returns nil when syslog is unavailable; the dial
// is attempted at most once. The caller must hold l.mu.
func (l *Logger) writer() Writer {
	if !l.dialed {
		l.dialed = true
		if w, err := l.dial(); err == nil {
			l.w = w
		}
	}
	return l.w
}

// Close releases the syslog connection if one was opened. Calling it again does nothing.
func (l *Logger) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.w != nil {
		_ = l.w.Close() // Nothing useful can be done if closing fails.
		l.w = nil
	}
}

// Warningf logs a message at warning priority.
func (l *Logger) Warningf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if w := l.writer(); w != nil {
		_ = w.Warning(fmt.Sprintf(format, args...)) // Logging is best effort.
	}
}

// Debugf logs a message at debug priority when debugging is enabled.
func (l *Logger) Debugf(format string, args ...any) {
	if !l.debug {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if w := l.writer(); w != nil {
		_ = w.Debug(fmt.Sprintf(format, args...)) // Logging is best effort.
	}
}

// DebugEnabled reports whether the module arguments args include DebugArg.
func DebugEnabled(args []string) bool {
	for _, arg := range args {
		if arg == DebugArg {
			return true
		}
	}
	return false
}
