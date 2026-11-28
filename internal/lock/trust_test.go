package lock

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// withTimeout fails the test if fn does not return promptly; a blocking read would otherwise hang the test.
func withTimeout(t *testing.T, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("operation blocked")
	}
}

func TestReadLockfileTrust(t *testing.T) {
	valid := `{"user":"alice","uid":1000}`
	otherUID := os.Geteuid() + 1

	tests := []struct {
		name          string
		setup         func(t *testing.T, path string)
		opts          []TrustOption
		wantErr       bool
		wantUntrusted bool
		wantCorrupt   bool
		wantNotExist  bool
		wantInMsg     string
	}{
		{
			name:  "trusted regular file",
			setup: func(t *testing.T, path string) { writeFile(t, path, valid, 0o644) },
		},
		{
			name:  "read-only file",
			setup: func(t *testing.T, path string) { writeFile(t, path, valid, 0o400) },
		},
		{
			name:         "missing file",
			setup:        func(*testing.T, string) {},
			wantErr:      true,
			wantNotExist: true,
		},
		{
			name: "fifo",
			setup: func(t *testing.T, path string) {
				if err := syscall.Mkfifo(path, 0o644); err != nil {
					t.Fatalf("Mkfifo() error = %v", err)
				}
			},
			wantErr: true, wantUntrusted: true, wantCorrupt: true, wantInMsg: "not a regular file",
		},
		{
			name: "symlink to /dev/zero",
			setup: func(t *testing.T, path string) {
				if err := os.Symlink("/dev/zero", path); err != nil {
					t.Fatalf("Symlink() error = %v", err)
				}
			},
			wantErr: true, wantUntrusted: true, wantCorrupt: true, wantInMsg: "symlink",
		},
		{
			name: "symlink to trusted file",
			setup: func(t *testing.T, path string) {
				target := path + ".real"
				writeFile(t, target, valid, 0o644)
				if err := os.Symlink(target, path); err != nil {
					t.Fatalf("Symlink() error = %v", err)
				}
			},
			wantErr: true, wantUntrusted: true, wantCorrupt: true, wantInMsg: "symlink",
		},
		{
			name: "directory",
			setup: func(t *testing.T, path string) {
				if err := os.Mkdir(path, 0o755); err != nil {
					t.Fatalf("Mkdir() error = %v", err)
				}
			},
			wantErr: true, wantUntrusted: true, wantCorrupt: true, wantInMsg: "not a regular file",
		},
		{
			name:    "wrong owner",
			setup:   func(t *testing.T, path string) { writeFile(t, path, valid, 0o644) },
			opts:    []TrustOption{WithTrustedOwners(otherUID)},
			wantErr: true, wantUntrusted: true, wantCorrupt: true, wantInMsg: "owned by uid",
		},
		{
			name:    "group writable file",
			setup:   func(t *testing.T, path string) { writeFile(t, path, valid, 0o664) },
			wantErr: true, wantUntrusted: true, wantCorrupt: true, wantInMsg: "writable by group or others",
		},
		{
			name:    "world writable file",
			setup:   func(t *testing.T, path string) { writeFile(t, path, valid, 0o646) },
			wantErr: true, wantUntrusted: true, wantCorrupt: true, wantInMsg: "writable by group or others",
		},
		{
			name: "world writable directory",
			setup: func(t *testing.T, path string) {
				writeFile(t, path, valid, 0o644)
				chmod(t, filepath.Dir(path), 0o777)
			},
			wantErr: true, wantUntrusted: true, wantCorrupt: true, wantInMsg: "unsafe lockfile directory",
		},
		{
			name: "sticky world writable directory",
			setup: func(t *testing.T, path string) {
				writeFile(t, path, valid, 0o644)
				chmod(t, filepath.Dir(path), 0o777|os.ModeSticky)
			},
			wantErr: true, wantUntrusted: true, wantCorrupt: true, wantInMsg: "unsafe lockfile directory",
		},
		{
			name: "group writable directory",
			setup: func(t *testing.T, path string) {
				writeFile(t, path, valid, 0o644)
				chmod(t, filepath.Dir(path), 0o775)
			},
			wantErr: true, wantUntrusted: true, wantCorrupt: true, wantInMsg: "unsafe lockfile directory",
		},
		{
			name: "exactly max size",
			setup: func(t *testing.T, path string) {
				writeFile(t, path, valid+strings.Repeat(" ", MaxLockfileSize-len(valid)), 0o644)
			},
		},
		{
			name: "oversize",
			setup: func(t *testing.T, path string) {
				writeFile(t, path, valid+strings.Repeat(" ", MaxLockfileSize-len(valid)+1), 0o644)
			},
			wantErr: true, wantCorrupt: true, wantInMsg: "exceeds",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(lockDir(t), "locker.lock")
			tt.setup(t, path)
			t.Cleanup(func() { _ = os.Chmod(filepath.Dir(path), 0o755) }) // Lets t.TempDir clean up.

			var (
				lf  *LockFile
				err error
			)
			withTimeout(t, func() { lf, err = ReadLockfile(path, tt.opts...) })

			if (err != nil) != tt.wantErr {
				t.Fatalf("ReadLockfile() error = %v, wantErr %v", err, tt.wantErr)
			}
			if err == nil {
				if lf.User != "alice" {
					t.Errorf("ReadLockfile() user = %q, want alice", lf.User)
				}
				return
			}
			if lf != nil {
				t.Errorf("ReadLockfile() lockfile = %+v, want nil on error", lf)
			}
			if got := errors.Is(err, ErrUntrustedLockfile); got != tt.wantUntrusted {
				t.Errorf("errors.Is(err, ErrUntrustedLockfile) = %v, want %v (err = %v)", got, tt.wantUntrusted, err)
			}
			if got := errors.Is(err, ErrCorruptLockfile); got != tt.wantCorrupt {
				t.Errorf("errors.Is(err, ErrCorruptLockfile) = %v, want %v (err = %v)", got, tt.wantCorrupt, err)
			}
			if got := os.IsNotExist(err); got != tt.wantNotExist {
				t.Errorf("os.IsNotExist(err) = %v, want %v (err = %v)", got, tt.wantNotExist, err)
			}
			if !strings.Contains(err.Error(), tt.wantInMsg) {
				t.Errorf("ReadLockfile() error = %q, want it to contain %q", err, tt.wantInMsg)
			}
		})
	}
}

func TestCheckAndEnsureLockDir(t *testing.T) {
	otherUID := os.Geteuid() + 1

	tests := []struct {
		name    string
		setup   func(t *testing.T, base string) string
		ensure  bool
		opts    []TrustOption
		wantErr bool
	}{
		{
			name:  "safe directory",
			setup: func(_ *testing.T, base string) string { return base },
		},
		{
			name:    "missing directory without ensure",
			setup:   func(_ *testing.T, base string) string { return filepath.Join(base, "missing") },
			wantErr: true,
		},
		{
			name:   "missing directory is created",
			setup:  func(_ *testing.T, base string) string { return filepath.Join(base, "a", "b") },
			ensure: true,
		},
		{
			name: "world writable",
			setup: func(t *testing.T, base string) string {
				chmod(t, base, 0o777)
				return base
			},
			ensure:  true,
			wantErr: true,
		},
		{
			name: "not a directory",
			setup: func(t *testing.T, base string) string {
				p := filepath.Join(base, "file")
				writeFile(t, p, "", 0o644)
				return p
			},
			wantErr: true,
		},
		{
			name:    "wrong owner",
			setup:   func(_ *testing.T, base string) string { return base },
			opts:    []TrustOption{WithTrustedOwners(otherUID)},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := lockDir(t)
			t.Cleanup(func() { _ = os.Chmod(base, 0o755) }) // Lets t.TempDir clean up.
			dir := tt.setup(t, base)

			var err error
			if tt.ensure {
				err = EnsureLockDir(dir, tt.opts...)
			} else {
				err = CheckLockDir(dir, tt.opts...)
			}
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil && !errors.Is(err, ErrUnsafeLockDir) && !tt.ensure {
				t.Errorf("error = %v, want ErrUnsafeLockDir", err)
			}
			if tt.ensure && !tt.wantErr {
				info, serr := os.Stat(dir)
				if serr != nil || !info.IsDir() {
					t.Fatalf("EnsureLockDir() did not create %s: %v", dir, serr)
				}
			}
		})
	}
}

func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	chmod(t, path, mode)
}

func chmod(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("Chmod() error = %v", err)
	}
}
