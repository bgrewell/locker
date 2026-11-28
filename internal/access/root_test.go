package access

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"locker/internal/config"
	"locker/internal/lock"
)

// TestRootAlwaysBypasses loads real configuration files whose bypass_users drop root and checks that root can
// still log in, both under an active lock and with an unreadable lockfile.
func TestRootAlwaysBypasses(t *testing.T) {
	writeFile := func(t *testing.T, path string, data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	active, err := json.Marshal(activeLock())
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name     string
		config   string
		lockfile []byte
		user     string
		want     bool
	}{
		{name: "empty list active lock", config: "bypass_users: []\nbypass_groups: []\n", lockfile: active, user: "root", want: true},
		{name: "null active lock", config: "bypass_users:\nbypass_groups:\n", lockfile: active, user: "root", want: true},
		{name: "other user only active lock", config: "bypass_users: [ops]\n", lockfile: active, user: "root", want: true},
		{name: "empty list unreadable lockfile", config: "bypass_users: []\nbypass_groups: []\n",
			lockfile: []byte(`{"user":"ali`), user: "root", want: true},
		{name: "null unreadable lockfile", config: "bypass_users:\n", lockfile: []byte(`{"user":"ali`), user: "root", want: true},
		{name: "configured bypass user still honoured", config: "bypass_users: [ops]\n", lockfile: active, user: "ops", want: true},
		{name: "other users still denied", config: "bypass_users: []\n", lockfile: active, user: "eve"},
		{name: "other users denied with unreadable lockfile", config: "bypass_users: []\n",
			lockfile: []byte(`{"user":"ali`), user: "eve"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Chmod(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			lockPath := filepath.Join(dir, "locker.lock")
			cfgPath := filepath.Join(dir, "config.yaml")
			writeFile(t, lockPath, tt.lockfile)
			writeFile(t, cfgPath, []byte("lock_file_location: "+lockPath+"\n"+tt.config))

			loaded, err := config.Load(cfgPath, config.WithTrustedOwners(os.Geteuid()))
			if err != nil {
				t.Fatalf("config.Load() error = %v", err)
			}
			for _, u := range loaded.BypassUsers {
				if u == RootUser {
					t.Fatalf("config.Load() bypass_users = %v, want root absent for this test", loaded.BypassUsers)
				}
			}

			c := NewChecker(
				WithConfigLoader(func() (*config.Configuration, error) { return loaded, nil }),
				WithGroupChecker(groups{}.checker),
				WithClock(func() time.Time { return testNow }),
			)
			if approved, _ := c.CheckAccess(tt.user); approved != tt.want {
				t.Fatalf("CheckAccess(%q) = %t, want %t", tt.user, approved, tt.want)
			}
		})
	}
}

// TestRootBypassesBeforeConfig checks that root needs neither the configuration nor the lockfile.
func TestRootBypassesBeforeConfig(t *testing.T) {
	tests := []struct {
		name   string
		loader ConfigLoader
		reader LockfileReader
	}{
		{name: "config loader panics",
			loader: func() (*config.Configuration, error) { panic("boom") },
			reader: lockfileReturning(activeLock(), nil)},
		{name: "config loader fails with nil config",
			loader: func() (*config.Configuration, error) { return nil, errors.New("bad") },
			reader: lockfileReturning(nil, errors.New("corrupt"))},
		{name: "lockfile reader panics",
			loader: func() (*config.Configuration, error) { return &config.Configuration{}, nil },
			reader: func(string) (*lock.LockFile, error) { panic("boom") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := NewChecker(WithConfigLoader(tt.loader), WithLockfileReader(tt.reader), WithGroupChecker(groups{}.checker))
			if approved, reason := c.CheckAccess(RootUser); !approved || reason != "" {
				t.Fatalf("CheckAccess(root) = %t, %q; want true, empty", approved, reason)
			}
		})
	}
}
