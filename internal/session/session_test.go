package session

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"locker/internal/lock"
)

// fakeRunner returns canned loginctl output and records each invocation.
type fakeRunner struct {
	mu     sync.Mutex
	stdout string
	stderr string
	err    error
	calls  [][]string
}

func (f *fakeRunner) run(_ context.Context, name string, args ...string) ([]byte, []byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, append([]string{name}, args...))
	return []byte(f.stdout), []byte(f.stderr), f.err
}

// props renders loginctl show-session output. The order deliberately differs from the order requested.
func props(state, typ, tty, idleHint string, idleSince time.Time) string {
	usec := int64(0)
	if !idleSince.IsZero() {
		usec = idleSince.UnixMicro()
	}
	return fmt.Sprintf("TTY=%s\nRemote=yes\nType=%s\nActive=yes\nState=%s\nIdleHint=%s\nIdleSinceHint=%d\n",
		tty, typ, state, idleHint, usec)
}

var errExit = errors.New("exit status 1")

// devDir returns a temporary device directory holding pts/3 with the given access and modification times.
func devDir(t *testing.T, atime, mtime time.Time) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "pts"), 0o755); err != nil {
		t.Fatalf("Mkdir() error = %v", err)
	}
	tty := filepath.Join(dir, "pts", "3")
	if err := os.WriteFile(tty, nil, 0o620); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	if err := os.Chtimes(tty, atime, mtime); err != nil {
		t.Fatalf("Chtimes() error = %v", err)
	}
	return dir
}

func TestValidateSessionID(t *testing.T) {
	tests := []struct {
		id      string
		wantErr bool
	}{
		{id: "3"},
		{id: "c12"},
		{id: "144465"},
		{id: strings.Repeat("1", 16)},
		{id: "c" + strings.Repeat("1", 16)},
		{id: "", wantErr: true},
		{id: "c", wantErr: true},
		{id: strings.Repeat("1", 17), wantErr: true},
		{id: "self", wantErr: true},
		{id: "auto", wantErr: true},
		{id: "NoSuchSession", wantErr: true},
		{id: "C12", wantErr: true},
		{id: "cc12", wantErr: true},
		{id: "12c", wantErr: true},
		{id: "abc", wantErr: true},
		{id: "-p", wantErr: true},
		{id: "3; rm -rf /", wantErr: true},
		{id: "../3", wantErr: true},
		{id: "3\n", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%q", tt.id), func(t *testing.T) {
			err := ValidateSessionID(tt.id)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ValidateSessionID(%q) error = %v, wantErr %v", tt.id, err, tt.wantErr)
			}
			if err != nil && !errors.Is(err, ErrInvalidSession) {
				t.Errorf("error = %v, want ErrInvalidSession", err)
			}
		})
	}
}

func TestSessionEnded(t *testing.T) {
	tests := []struct {
		name       string
		session    string
		stdout     string
		stderr     string
		err        error
		want       bool
		wantErr    error
		wantAnyErr bool
		wantNoRun  bool
	}{
		{name: "active", session: "3", stdout: props("active", "tty", "pts/3", "no", time.Time{})},
		{name: "online", session: "3", stdout: props("online", "tty", "pts/3", "no", time.Time{})},
		{name: "closing", session: "3", stdout: props("closing", "tty", "", "yes", time.Time{}), want: true},
		{name: "no such session", session: "3", stderr: "Failed to get path for session '3': No session '3' known",
			err: errExit, want: true},
		{name: "no such session dbus name", session: "3",
			stderr: "Failed: org.freedesktop.login1.NoSuchSession", err: errExit, want: true},
		{name: "no such session dbus name mid message", session: "3",
			stderr: "Error org.freedesktop.login1.NoSuchSession: gone", err: errExit, want: true},
		{name: "not-found message for another id", session: "3", stderr: "No session '4' known", err: errExit,
			wantAnyErr: true},
		{name: "bare no session substring", session: "3", stderr: "No session bus available", err: errExit,
			wantAnyErr: true},
		{name: "bare NoSuchSession substring", session: "3", stderr: "Unknown object NoSuchSession", err: errExit,
			wantAnyErr: true},
		{name: "dbus name with suffix", session: "3",
			stderr: "org.freedesktop.login1.NoSuchSessionX", err: errExit, wantAnyErr: true},
		{name: "self rejected", session: "self", wantErr: ErrInvalidSession, wantNoRun: true},
		{name: "auto rejected", session: "auto", wantErr: ErrInvalidSession, wantNoRun: true},
		{name: "NoSuchSession id rejected", session: "NoSuchSession", wantErr: ErrInvalidSession, wantNoRun: true},
		{name: "other error", session: "3", stderr: "Failed to connect to bus: Permission denied", err: errExit,
			wantAnyErr: true},
		{name: "error without stderr", session: "3", err: context.DeadlineExceeded, wantAnyErr: true},
		{name: "missing state", session: "3", stdout: "TTY=pts/3\n", wantAnyErr: true},
		{name: "bad idle timestamp", session: "3", stdout: "State=active\nIdleSinceHint=soon\n", wantAnyErr: true},
		{name: "invalid session id", session: "3 4", wantErr: ErrInvalidSession, wantNoRun: true},
		{name: "empty session id", session: "", wantErr: ErrInvalidSession, wantNoRun: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &fakeRunner{stdout: tt.stdout, stderr: tt.stderr, err: tt.err}
			c := New(WithRunner(r.run), WithLoginctl("/usr/bin/loginctl"))

			got, err := c.SessionEnded(context.Background(), lock.LockFile{Session: tt.session})
			wantErr := tt.wantAnyErr || tt.wantErr != nil
			if (err != nil) != wantErr {
				t.Fatalf("SessionEnded() error = %v, wantErr %v", err, wantErr)
			}
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Errorf("SessionEnded() error = %v, want %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("SessionEnded() = %v, want %v", got, tt.want)
			}
			if tt.wantNoRun {
				if len(r.calls) != 0 {
					t.Errorf("loginctl ran %v, want no invocation", r.calls)
				}
				return
			}
			if len(r.calls) != 1 {
				t.Fatalf("loginctl ran %d times, want 1", len(r.calls))
			}
			call := r.calls[0]
			if call[0] != "/usr/bin/loginctl" || call[1] != "show-session" || call[len(call)-1] != tt.session ||
				call[len(call)-2] != "--" {
				t.Errorf("loginctl invocation = %q", call)
			}
			for _, p := range []string{"State", "TTY", "IdleHint", "IdleSinceHint"} {
				if !slices.Contains(call, p) {
					t.Errorf("loginctl invocation %q does not request %s", call, p)
				}
			}
		})
	}
}

func TestIdleSince(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	old := now.Add(-time.Hour)
	recent := now.Add(-time.Minute)

	tests := []struct {
		name    string
		stdout  string
		stderr  string
		err     error
		lfTTY   string
		atime   time.Time
		mtime   time.Time
		noDev   bool
		want    time.Time
		wantErr error
		anyErr  bool
	}{
		{
			name:   "ssh session without idle hint uses tty access time",
			stdout: props("active", "tty", "pts/3", "no", time.Time{}),
			atime:  recent, mtime: old,
			want: recent,
		},
		{
			name:   "tty modification time counts as activity",
			stdout: props("active", "tty", "pts/3", "no", time.Time{}),
			atime:  old, mtime: recent,
			want: recent,
		},
		{
			name:   "idle hint older than tty activity",
			stdout: props("active", "tty", "pts/3", "yes", old),
			atime:  recent, mtime: recent,
			want: recent,
		},
		{
			name:   "idle hint newer than tty activity",
			stdout: props("active", "tty", "pts/3", "yes", recent),
			atime:  old, mtime: old,
			want: recent,
		},
		{
			name:   "idle hint without timestamp defers to tty",
			stdout: props("active", "tty", "pts/3", "yes", time.Time{}),
			atime:  old, mtime: old,
			want: old,
		},
		{
			name:   "lockfile tty used when logind has none",
			stdout: props("active", "tty", "", "no", time.Time{}),
			lfTTY:  "/dev/pts/3",
			atime:  old, mtime: old,
			want: old,
		},
		{
			name:   "no tty and no idle hint is active",
			stdout: props("active", "unspecified", "", "no", time.Time{}),
			noDev:  true,
		},
		{
			name:   "no tty with idle hint",
			stdout: props("active", "unspecified", "", "yes", old),
			noDev:  true,
			want:   old,
		},
		{
			name:   "graphical session active per logind",
			stdout: props("active", "wayland", "tty2", "no", time.Time{}),
			atime:  old, mtime: old,
		},
		{
			name:   "graphical session idle per logind",
			stdout: props("active", "x11", "tty7", "yes", old),
			noDev:  true,
			want:   old,
		},
		{
			name:   "missing tty device",
			stdout: props("active", "tty", "pts/9", "no", time.Time{}),
			atime:  old, mtime: old,
			anyErr: true,
		},
		{
			name:    "tty outside device directory",
			stdout:  props("active", "tty", "../etc/passwd", "no", time.Time{}),
			noDev:   true,
			wantErr: ErrInvalidTTY,
		},
		{
			name:    "lockfile tty outside device directory",
			stdout:  props("active", "tty", "", "no", time.Time{}),
			lfTTY:   "/etc/shadow",
			noDev:   true,
			wantErr: ErrInvalidTTY,
		},
		{
			name:    "session gone",
			stderr:  "No session '3' known",
			err:     errExit,
			noDev:   true,
			wantErr: ErrSessionNotFound,
		},
		{
			name:   "loginctl failure",
			stderr: "Failed to connect to bus",
			err:    errExit,
			noDev:  true,
			anyErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if !tt.noDev {
				dir = devDir(t, tt.atime, tt.mtime)
			}
			r := &fakeRunner{stdout: tt.stdout, stderr: tt.stderr, err: tt.err}
			c := New(WithRunner(r.run), WithDevDir(dir))

			got, err := c.IdleSince(context.Background(), lock.LockFile{Session: "3", TTY: tt.lfTTY})
			wantErr := tt.anyErr || tt.wantErr != nil
			if (err != nil) != wantErr {
				t.Fatalf("IdleSince() error = %v, wantErr %v", err, wantErr)
			}
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Errorf("IdleSince() error = %v, want %v", err, tt.wantErr)
			}
			if !got.Equal(tt.want) {
				t.Errorf("IdleSince() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestIdleSinceRejectsSymlinkedTTY(t *testing.T) {
	dir := devDir(t, time.Now(), time.Now())
	if err := os.Symlink(filepath.Join(dir, "pts", "3"), filepath.Join(dir, "pts", "4")); err != nil {
		t.Fatalf("Symlink() error = %v", err)
	}
	r := &fakeRunner{stdout: props("active", "tty", "pts/4", "no", time.Time{})}
	c := New(WithRunner(r.run), WithDevDir(dir))
	if _, err := c.IdleSince(context.Background(), lock.LockFile{Session: "3"}); !errors.Is(err, ErrInvalidTTY) {
		t.Fatalf("IdleSince() error = %v, want ErrInvalidTTY", err)
	}
}

func TestIdleSinceInvalidSessionID(t *testing.T) {
	r := &fakeRunner{}
	c := New(WithRunner(r.run))
	if _, err := c.IdleSince(context.Background(), lock.LockFile{Session: "$(id)"}); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("IdleSince() error = %v, want ErrInvalidSession", err)
	}
	if len(r.calls) != 0 {
		t.Errorf("loginctl ran %v, want no invocation", r.calls)
	}
}

func TestQueryTimeout(t *testing.T) {
	var deadline time.Time
	run := func(ctx context.Context, _ string, _ ...string) ([]byte, []byte, error) {
		deadline, _ = ctx.Deadline()
		return []byte("State=active\n"), nil, nil
	}
	start := time.Now()
	c := New(WithRunner(run), WithTimeout(time.Minute))
	if _, err := c.Query(context.Background(), "3"); err != nil {
		t.Fatalf("Query() error = %v", err)
	}
	if d := deadline.Sub(start); d < 50*time.Second || d > 70*time.Second {
		t.Errorf("Query() deadline in %v, want about 1m", d)
	}
}

func TestNewIgnoresZeroOptions(t *testing.T) {
	c := New(nil, WithRunner(nil), WithStat(nil), WithLoginctl(""), WithDevDir(""), WithTimeout(0))
	if c.run == nil || c.stat == nil || c.loginctl != DefaultLoginctl || c.devDir != DefaultDevDir ||
		c.timeout != DefaultTimeout {
		t.Errorf("New() with zero options = %+v, want defaults", c)
	}
}

func TestWithStat(t *testing.T) {
	called := false
	stat := func(path string) (os.FileInfo, error) {
		called = true
		return os.Lstat(path)
	}
	dir := devDir(t, time.Now(), time.Now())
	r := &fakeRunner{stdout: props("active", "tty", "pts/3", "no", time.Time{})}
	c := New(WithRunner(r.run), WithDevDir(dir), WithStat(stat))
	if _, err := c.IdleSince(context.Background(), lock.LockFile{Session: "3"}); err != nil {
		t.Fatalf("IdleSince() error = %v", err)
	}
	if !called {
		t.Error("custom stat function was not used")
	}
}

func TestExecRunner(t *testing.T) {
	tests := []struct {
		name       string
		cmd        string
		args       []string
		wantStdout string
		wantErr    bool
	}{
		{name: "success", cmd: "echo", args: []string{"hello"}, wantStdout: "hello\n"},
		{name: "no shell expansion", cmd: "echo", args: []string{"$(id)"}, wantStdout: "$(id)\n"},
		{name: "non-zero exit", cmd: "false", wantErr: true},
		{name: "missing binary", cmd: "locker-test-no-such-binary", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stdout, _, err := ExecRunner(context.Background(), tt.cmd, tt.args...)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ExecRunner() error = %v, wantErr %v", err, tt.wantErr)
			}
			if string(stdout) != tt.wantStdout {
				t.Errorf("ExecRunner() stdout = %q, want %q", stdout, tt.wantStdout)
			}
		})
	}
}

func TestBootID(t *testing.T) {
	const current = "0f8c46eb-3d7d-448b-adf5-96bfdc509a96"
	const earlier = "11111111-2222-3333-4444-555555555555"
	active := props("active", "tty", "pts/3", "no", time.Time{})
	bootErr := errors.New("boot id unavailable")

	tests := []struct {
		name          string
		lfBoot        string
		source        func() (string, error)
		wantEnded     bool
		wantEndErr    bool
		wantIdleErr   error
		wantIdleAny   bool
		wantIdleEpoch bool
		wantRun       bool
	}{
		{name: "legacy lockfile without boot id", lfBoot: "",
			source:  func() (string, error) { return "", bootErr },
			wantRun: true},
		{name: "same boot", lfBoot: current,
			source:  func() (string, error) { return current, nil },
			wantRun: true},
		{name: "earlier boot", lfBoot: earlier,
			source:    func() (string, error) { return current, nil },
			wantEnded: true, wantIdleEpoch: true},
		{name: "boot id unreadable", lfBoot: current,
			source:     func() (string, error) { return "", bootErr },
			wantEndErr: true, wantIdleErr: bootErr},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &fakeRunner{stdout: active}
			dir := devDir(t, time.Now(), time.Now())
			c := New(WithRunner(r.run), WithDevDir(dir), WithBootIDSource(tt.source))
			lf := lock.LockFile{Session: "3", BootID: tt.lfBoot}

			ended, err := c.SessionEnded(context.Background(), lf)
			if (err != nil) != tt.wantEndErr {
				t.Fatalf("SessionEnded() error = %v, wantErr %v", err, tt.wantEndErr)
			}
			if ended != tt.wantEnded {
				t.Errorf("SessionEnded() = %v, want %v", ended, tt.wantEnded)
			}

			since, err := c.IdleSince(context.Background(), lf)
			if tt.wantIdleEpoch && (err != nil || !since.Equal(time.Unix(0, 0))) {
				t.Errorf("IdleSince() = %v, %v, want the Unix epoch and nil", since, err)
			}
			switch {
			case tt.wantIdleErr != nil:
				if !errors.Is(err, tt.wantIdleErr) {
					t.Errorf("IdleSince() error = %v, want %v", err, tt.wantIdleErr)
				}
			case err != nil:
				t.Errorf("IdleSince() error = %v, want nil", err)
			}

			if ran := len(r.calls) > 0; ran != tt.wantRun {
				t.Errorf("loginctl ran = %v, want %v", ran, tt.wantRun)
			}
		})
	}
}

func TestWithBootIDSourceNilIgnored(t *testing.T) {
	if c := New(WithBootIDSource(nil)); c.bootID == nil {
		t.Error("New(WithBootIDSource(nil)) left no boot ID source")
	}
}

func TestExecRunnerWaitDelay(t *testing.T) {
	// A child that leaves a grandchild holding stdout open must not block past the context deadline plus the
	// wait delay.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, _, err := ExecRunner(ctx, "sh", "-c", "sleep 5 & sleep 5")
	if err == nil {
		t.Fatal("ExecRunner() error = nil, want an error")
	}
	if d := time.Since(start); d > 4*time.Second {
		t.Errorf("ExecRunner() returned after %v, want about 1s", d)
	}
}
