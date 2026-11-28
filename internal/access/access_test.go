package access

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"locker/internal/config"
	"locker/internal/lock"
)

var testNow = time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

// testLogger collects log messages.
type testLogger struct {
	mu   sync.Mutex
	msgs []string
}

func (l *testLogger) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.msgs = append(l.msgs, fmt.Sprintf(format, args...))
}

func (l *testLogger) joined() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.msgs, "\n")
}

func baseConfig(failOpen bool) *config.Configuration {
	return &config.Configuration{
		LockFileLocation: "/test/locker.lock",
		FailOpen:         failOpen,
		BypassUsers:      []string{"root"},
		BypassGroups:     []string{"admin"},
	}
}

// groups maps group names to their members.
type groups map[string][]string

func (g groups) checker(username, group string) (bool, error) {
	if group == "broken" {
		return false, errors.New("nss unavailable")
	}
	for _, m := range g[group] {
		if m == username {
			return true, nil
		}
	}
	return false, nil
}

func lockfileReturning(lf *lock.LockFile, err error) LockfileReader {
	return func(string) (*lock.LockFile, error) { return lf, err }
}

var (
	errNotExist = &fs.PathError{Op: "open", Path: "/test/locker.lock", Err: fs.ErrNotExist}
	errCorrupt  = fmt.Errorf("corrupt lockfile: %w", errors.New("unexpected EOF"))
)

func activeLock() *lock.LockFile {
	return &lock.LockFile{
		User:          "alice",
		Reason:        "kernel testing",
		Email:         "alice@example.com",
		AllowedUsers:  []string{"bob"},
		AllowedGroups: []string{"testers"},
	}
}

func TestCheckAccess(t *testing.T) {
	members := groups{
		"admin":   {"carol"},
		"testers": {"dave"},
	}

	expired := activeLock()
	expired.UnlockTime = testNow.Add(-time.Minute)
	expiredNow := activeLock()
	expiredNow.UnlockTime = testNow
	future := activeLock()
	future.UnlockTime = testNow.Add(time.Hour)

	tests := []struct {
		name         string
		user         string
		cfg          *config.Configuration
		cfgErr       error
		lf           *lock.LockFile
		lfErr        error
		wantApproved bool
		wantNotice   bool   // reason is a rendered lock notice
		wantReason   string // exact reason, when not a notice
		wantLog      string // substring expected in logs
	}{
		{name: "missing lockfile allows", user: "eve", cfg: baseConfig(false), lfErr: errNotExist, wantApproved: true},
		{name: "nil lockfile allows", user: "eve", cfg: baseConfig(false), wantApproved: true},
		{name: "holder allowed", user: "alice", cfg: baseConfig(false), lf: activeLock(), wantApproved: true},
		{name: "allowed user", user: "bob", cfg: baseConfig(false), lf: activeLock(), wantApproved: true},
		{name: "allowed group member", user: "dave", cfg: baseConfig(false), lf: activeLock(), wantApproved: true},
		{name: "bypass user", user: "root", cfg: baseConfig(false), lf: activeLock(), wantApproved: true},
		{name: "bypass group member", user: "carol", cfg: baseConfig(false), lf: activeLock(), wantApproved: true},
		{name: "other user denied", user: "eve", cfg: baseConfig(false), lf: activeLock(), wantNotice: true},
		{name: "empty username denied", user: "", cfg: baseConfig(false), lf: &lock.LockFile{}, wantNotice: true},
		{name: "corrupt fail closed denies", user: "eve", cfg: baseConfig(false), lfErr: errCorrupt,
			wantReason: LockStateUnavailableMessage, wantLog: "unexpected EOF"},
		{name: "corrupt fail open allows", user: "eve", cfg: baseConfig(true), lfErr: errCorrupt,
			wantApproved: true, wantLog: "unexpected EOF"},
		{name: "corrupt fail closed bypass user allowed", user: "root", cfg: baseConfig(false), lfErr: errCorrupt, wantApproved: true},
		{name: "corrupt fail closed bypass group allowed", user: "carol", cfg: baseConfig(false), lfErr: errCorrupt, wantApproved: true},
		{name: "corrupt fail closed holder denied", user: "alice", cfg: baseConfig(false), lfErr: errCorrupt,
			wantReason: LockStateUnavailableMessage},
		{name: "permission error fail closed", user: "eve", cfg: baseConfig(false), lfErr: fs.ErrPermission,
			wantReason: LockStateUnavailableMessage, wantLog: "permission denied"},
		{name: "expired unlock time allows", user: "eve", cfg: baseConfig(false), lf: expired, wantApproved: true},
		{name: "unlock time equal to now allows", user: "eve", cfg: baseConfig(false), lf: expiredNow, wantApproved: true},
		{name: "future unlock time denies", user: "eve", cfg: baseConfig(false), lf: future, wantNotice: true},
		{name: "group lookup error logged and denied", user: "eve",
			cfg: &config.Configuration{LockFileLocation: "/x", BypassGroups: []string{"broken"}},
			lf:  activeLock(), wantNotice: true, wantLog: "nss unavailable"},
		{name: "config error falls back root bypass", user: "root", cfgErr: errors.New("bad config"),
			lfErr: errCorrupt, wantApproved: true, wantLog: "bad config"},
		{name: "config error falls back fail closed", user: "eve", cfgErr: errors.New("bad config"),
			lfErr: errCorrupt, wantReason: LockStateUnavailableMessage},
		{name: "nil config falls back", user: "eve", lf: activeLock(), wantNotice: true, wantLog: "built-in defaults"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			log := &testLogger{}
			var readPath string
			c := NewChecker(
				WithConfigLoader(func() (*config.Configuration, error) { return tt.cfg, tt.cfgErr }),
				WithLockfileReader(func(p string) (*lock.LockFile, error) {
					readPath = p
					return tt.lf, tt.lfErr
				}),
				WithGroupChecker(members.checker),
				WithClock(func() time.Time { return testNow }),
				WithLogger(log.logf),
			)

			approved, reason := c.CheckAccess(tt.user)
			if approved != tt.wantApproved {
				t.Fatalf("approved = %t, want %t (reason %q)", approved, tt.wantApproved, reason)
			}
			switch {
			case tt.wantApproved:
				if reason != "" {
					t.Errorf("reason = %q, want empty", reason)
				}
			case tt.wantNotice:
				if !strings.Contains(reason, "SYSTEM LOCK NOTICE") {
					t.Errorf("reason is not a lock notice: %q", reason)
				}
			default:
				if reason != tt.wantReason {
					t.Errorf("reason = %q, want %q", reason, tt.wantReason)
				}
			}
			if strings.Contains(reason, "failed to read lockfile") {
				t.Errorf("raw error leaked to user: %q", reason)
			}
			if tt.wantLog != "" && !strings.Contains(log.joined(), tt.wantLog) {
				t.Errorf("logs %q do not contain %q", log.joined(), tt.wantLog)
			}
			if tt.cfg == nil && readPath != "" && readPath != DefaultLockFileLocation {
				t.Errorf("fallback read %q, want %q", readPath, DefaultLockFileLocation)
			}
		})
	}
}

func TestCheckAccessBypassSkipsLockfile(t *testing.T) {
	read := false
	c := NewChecker(
		WithConfigLoader(func() (*config.Configuration, error) { return baseConfig(false), nil }),
		WithLockfileReader(func(string) (*lock.LockFile, error) {
			read = true
			return nil, errCorrupt
		}),
		WithGroupChecker(groups{}.checker),
	)
	if ok, _ := c.CheckAccess("root"); !ok {
		t.Fatal("root denied")
	}
	if read {
		t.Fatal("lockfile was read for a bypass user")
	}
}

func TestCheckAccessDefaultsLockfileLocation(t *testing.T) {
	var got string
	c := NewChecker(
		WithConfigLoader(func() (*config.Configuration, error) { return &config.Configuration{}, nil }),
		WithLockfileReader(func(p string) (*lock.LockFile, error) {
			got = p
			return nil, errNotExist
		}),
	)
	if ok, _ := c.CheckAccess("eve"); !ok {
		t.Fatal("denied without lockfile")
	}
	if got != DefaultLockFileLocation {
		t.Fatalf("read %q, want %q", got, DefaultLockFileLocation)
	}
}

func TestCheckAccessRecoversFromPanic(t *testing.T) {
	c := NewChecker(
		WithConfigLoader(func() (*config.Configuration, error) { return baseConfig(false), nil }),
		WithLockfileReader(func(string) (*lock.LockFile, error) { panic("boom") }),
		WithGroupChecker(groups{}.checker),
	)
	approved, reason := c.CheckAccess("eve")
	if approved || reason != LockStateUnavailableMessage {
		t.Fatalf("CheckAccess = %t, %q", approved, reason)
	}
}

func TestCheckAccessWithLockfileOnDisk(t *testing.T) {
	writeJSON := func(t *testing.T, path string, lf lock.LockFile) {
		t.Helper()
		data, err := json.Marshal(lf)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	tests := []struct {
		name         string
		setup        func(t *testing.T, path string)
		failOpen     bool
		user         string
		wantApproved bool
	}{
		{name: "missing", setup: func(*testing.T, string) {}, user: "eve", wantApproved: true},
		{name: "valid lock denies", setup: func(t *testing.T, p string) { writeJSON(t, p, *activeLock()) }, user: "eve"},
		{name: "valid lock holder", setup: func(t *testing.T, p string) { writeJSON(t, p, *activeLock()) }, user: "alice", wantApproved: true},
		{name: "expired lock", setup: func(t *testing.T, p string) {
			lf := activeLock()
			lf.UnlockTime = time.Now().Add(-time.Hour)
			writeJSON(t, p, *lf)
		}, user: "eve", wantApproved: true},
		{name: "truncated json fail closed", setup: func(t *testing.T, p string) {
			if err := os.WriteFile(p, []byte(`{"user":"ali`), 0o600); err != nil {
				t.Fatal(err)
			}
		}, user: "eve"},
		{name: "truncated json fail open", setup: func(t *testing.T, p string) {
			if err := os.WriteFile(p, []byte(`{"user":"ali`), 0o600); err != nil {
				t.Fatal(err)
			}
		}, failOpen: true, user: "eve", wantApproved: true},
		{name: "truncated json bypass user", setup: func(t *testing.T, p string) {
			if err := os.WriteFile(p, []byte(`{"user":"ali`), 0o600); err != nil {
				t.Fatal(err)
			}
		}, user: "root", wantApproved: true},
		{name: "empty file fail closed", setup: func(t *testing.T, p string) {
			if err := os.WriteFile(p, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}, user: "eve"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "locker.lock")
			tt.setup(t, path)
			c := NewChecker(
				WithConfigLoader(func() (*config.Configuration, error) {
					return &config.Configuration{LockFileLocation: path, FailOpen: tt.failOpen, BypassUsers: []string{"root"}}, nil
				}),
				WithGroupChecker(groups{}.checker),
			)
			approved, _ := c.CheckAccess(tt.user)
			if approved != tt.wantApproved {
				t.Fatalf("approved = %t, want %t", approved, tt.wantApproved)
			}
		})
	}
}

func TestCheckWarning(t *testing.T) {
	expired := activeLock()
	expired.UnlockTime = testNow.Add(-time.Second)

	tests := []struct {
		name    string
		lf      *lock.LockFile
		err     error
		want    bool
		wantLog string
	}{
		{name: "no lockfile", err: errNotExist},
		{name: "nil lockfile"},
		{name: "corrupt lockfile", err: errCorrupt, wantLog: "unexpected EOF"},
		{name: "expired lock", lf: expired},
		{name: "active lock", lf: activeLock(), want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			log := &testLogger{}
			c := NewChecker(
				WithConfigLoader(func() (*config.Configuration, error) { return baseConfig(false), nil }),
				WithLockfileReader(lockfileReturning(tt.lf, tt.err)),
				WithClock(func() time.Time { return testNow }),
				WithLogger(log.logf),
			)
			got := c.CheckWarning()
			if (got != "") != tt.want {
				t.Fatalf("CheckWarning() = %q, want warning %t", got, tt.want)
			}
			if tt.want && !strings.Contains(got, "alice") {
				t.Errorf("warning does not name the holder: %q", got)
			}
			if tt.wantLog != "" && !strings.Contains(log.joined(), tt.wantLog) {
				t.Errorf("logs %q do not contain %q", log.joined(), tt.wantLog)
			}
		})
	}
}

func TestCheckWarningRecoversFromPanic(t *testing.T) {
	c := NewChecker(
		WithConfigLoader(func() (*config.Configuration, error) { panic("boom") }),
	)
	if got := c.CheckWarning(); got != "" {
		t.Fatalf("CheckWarning() = %q, want empty", got)
	}
}

func TestNewCheckerIgnoresNilOptions(t *testing.T) {
	c := NewChecker(nil, WithConfigLoader(nil), WithLockfileReader(nil), WithGroupChecker(nil), WithClock(nil), WithLogger(nil))
	if c.loadConfig == nil || c.readLockfile == nil || c.inGroup == nil || c.now == nil || c.logf == nil {
		t.Fatal("nil option replaced a default")
	}
}

func TestUserInGroup(t *testing.T) {
	cur, err := user.Current()
	if err != nil {
		t.Skipf("current user unavailable: %v", err)
	}
	primary, err := user.LookupGroupId(cur.Gid)
	if err != nil {
		t.Skipf("primary group unavailable: %v", err)
	}

	tests := []struct {
		name    string
		user    string
		group   string
		want    bool
		wantErr bool
	}{
		{name: "primary group", user: cur.Username, group: primary.Name, want: true},
		{name: "unknown group", user: cur.Username, group: "locker-test-no-such-group"},
		{name: "unknown user", user: "locker-test-no-such-user", group: primary.Name, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := UserInGroup(tt.user, tt.group)
			if (err != nil) != tt.wantErr {
				t.Fatalf("UserInGroup error = %v, wantErr %t", err, tt.wantErr)
			}
			if got != tt.want {
				t.Fatalf("UserInGroup = %t, want %t", got, tt.want)
			}
		})
	}
}
