package pamlog

import (
	"errors"
	"sync"
	"testing"
)

// fakeWriter records the messages written to it.
type fakeWriter struct {
	mu       sync.Mutex
	warnings []string
	debugs   []string
	closed   int
	closeErr error
}

func (w *fakeWriter) Warning(msg string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.warnings = append(w.warnings, msg)
	return nil
}

func (w *fakeWriter) Debug(msg string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.debugs = append(w.debugs, msg)
	return nil
}

func (w *fakeWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed++
	return w.closeErr
}

// dialer returns a DialFunc that hands out w (or fails with err) and counts its calls.
func dialer(w Writer, err error, calls *int) DialFunc {
	return func() (Writer, error) {
		*calls++
		if err != nil {
			return nil, err
		}
		return w, nil
	}
}

func TestLogger(t *testing.T) {
	errDial := errors.New("no /dev/log")
	tests := []struct {
		name         string
		debug        bool
		dialErr      error
		log          func(l *Logger)
		wantDials    int
		wantWarnings []string
		wantDebugs   []string
	}{
		{
			name:      "nothing logged never dials",
			log:       func(*Logger) {},
			wantDials: 0,
		},
		{
			name:      "debug message without debug never dials",
			log:       func(l *Logger) { l.Debugf("called %s", "pam_sm_acct_mgmt") },
			wantDials: 0,
		},
		{
			name:       "debug message with debug",
			debug:      true,
			log:        func(l *Logger) { l.Debugf("called %s", "pam_sm_acct_mgmt") },
			wantDials:  1,
			wantDebugs: []string{"called pam_sm_acct_mgmt"},
		},
		{
			name: "warnings are always logged and share one connection",
			log: func(l *Logger) {
				l.Warningf("pam_get_user failed: %d", 7)
				l.Warningf("access denied to %q", "bob")
			},
			wantDials:    1,
			wantWarnings: []string{"pam_get_user failed: 7", `access denied to "bob"`},
		},
		{
			name:    "unavailable syslog is dialled once and messages are dropped",
			debug:   true,
			dialErr: errDial,
			log: func(l *Logger) {
				l.Warningf("first")
				l.Debugf("second")
				l.Warningf("third")
			},
			wantDials: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := &fakeWriter{}
			dials := 0
			l := New(tt.debug, WithDial(dialer(w, tt.dialErr, &dials)))
			tt.log(l)
			l.Close()

			if dials != tt.wantDials {
				t.Errorf("dialled %d times, want %d", dials, tt.wantDials)
			}
			if !equal(w.warnings, tt.wantWarnings) {
				t.Errorf("warnings = %q, want %q", w.warnings, tt.wantWarnings)
			}
			if !equal(w.debugs, tt.wantDebugs) {
				t.Errorf("debug messages = %q, want %q", w.debugs, tt.wantDebugs)
			}
			wantClosed := 0
			if tt.wantDials > 0 && tt.dialErr == nil {
				wantClosed = 1
			}
			if w.closed != wantClosed {
				t.Errorf("connection closed %d times, want %d", w.closed, wantClosed)
			}
		})
	}
}

// TestLoggerCloseTwice checks that Close is safe to repeat, ignores a close error and that the logger stays
// quiet afterwards instead of reconnecting.
func TestLoggerCloseTwice(t *testing.T) {
	w := &fakeWriter{closeErr: errors.New("broken pipe")}
	dials := 0
	l := New(false, WithDial(dialer(w, nil, &dials)))
	l.Warningf("before close")
	l.Close()
	l.Close()
	l.Warningf("after close")

	if w.closed != 1 {
		t.Errorf("connection closed %d times, want 1", w.closed)
	}
	if dials != 1 {
		t.Errorf("dialled %d times, want 1", dials)
	}
	if !equal(w.warnings, []string{"before close"}) {
		t.Errorf("warnings = %q, want only the one before Close", w.warnings)
	}
}

// TestLoggerConcurrent logs from several goroutines, as the access checker may, and is meant to run under -race.
func TestLoggerConcurrent(t *testing.T) {
	w := &fakeWriter{}
	var dialMu sync.Mutex
	dials := 0
	l := New(true, WithDial(func() (Writer, error) {
		dialMu.Lock()
		defer dialMu.Unlock()
		dials++
		return w, nil
	}))

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				l.Warningf("warning %d", j)
				l.Debugf("debug %d", j)
			}
		}()
	}
	wg.Wait()
	l.Close()

	if dials != 1 {
		t.Errorf("dialled %d times, want 1", dials)
	}
	if len(w.warnings) != 400 || len(w.debugs) != 400 {
		t.Errorf("got %d warnings and %d debug messages, want 400 of each", len(w.warnings), len(w.debugs))
	}
}

func TestNewDefaults(t *testing.T) {
	l := New(true, nil, WithDial(nil))
	if l.dial == nil {
		t.Fatal("New() left the dial function nil")
	}
	if !l.debug {
		t.Error("New(true) did not enable debug messages")
	}
}

// TestDialSyslog checks that a failed dial yields a nil interface, which Logger relies on to drop messages, and
// that a successful one can be closed. Whether a syslog daemon is listening depends on the host, so either
// outcome is accepted.
func TestDialSyslog(t *testing.T) {
	w, err := DialSyslog()
	if err != nil {
		if w != nil {
			t.Fatalf("DialSyslog() = %#v, %v; want a nil Writer with the error", w, err)
		}
		return
	}
	if w == nil {
		t.Fatal("DialSyslog() returned neither a Writer nor an error")
	}
	if err := w.Close(); err != nil {
		t.Errorf("Close() error = %v", err)
	}
}

func TestDebugEnabled(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want bool
	}{
		{name: "no arguments", args: nil, want: false},
		{name: "debug only", args: []string{"debug"}, want: true},
		{name: "debug among others", args: []string{"silent", "debug"}, want: true},
		{name: "other arguments", args: []string{"silent", "use_first_pass"}, want: false},
		{name: "prefix is not enough", args: []string{"debug=1", "nodebug"}, want: false},
		{name: "case sensitive", args: []string{"DEBUG"}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := DebugEnabled(tt.args); got != tt.want {
				t.Errorf("DebugEnabled(%q) = %t, want %t", tt.args, got, tt.want)
			}
		})
	}
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
