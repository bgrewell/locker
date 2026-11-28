package lock

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestReadLockfileUntrustedDirectory checks that a lockfile that passes the file checks is still refused when its
// directory lets other users replace it.
func TestReadLockfileUntrustedDirectory(t *testing.T) {
	tests := []struct {
		name    string
		dirMode os.FileMode
		wantErr bool
	}{
		{name: "safe directory", dirMode: 0o755},
		{name: "group writable directory", dirMode: 0o775, wantErr: true},
		{name: "world writable directory", dirMode: 0o757, wantErr: true},
		{name: "sticky world writable directory", dirMode: 0o1777, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := lockDir(t)
			path := filepath.Join(dir, "locker.lock")
			if err := (LockFile{User: "alice", UID: 1000}).WriteLockfile(path); err != nil {
				t.Fatalf("WriteLockfile() error = %v", err)
			}
			chmod(t, dir, tt.dirMode)
			t.Cleanup(func() { _ = os.Chmod(dir, 0o755) }) // Lets t.TempDir clean up.

			lf, err := ReadLockfile(path)
			if !tt.wantErr {
				if err != nil || lf == nil || lf.User != "alice" {
					t.Fatalf("ReadLockfile() = %+v, %v; want alice", lf, err)
				}
				return
			}
			if lf != nil {
				t.Errorf("ReadLockfile() lockfile = %+v, want nil", lf)
			}
			if !errors.Is(err, ErrUntrustedLockfile) || !errors.Is(err, ErrCorruptLockfile) {
				t.Fatalf("ReadLockfile() error = %v, want ErrUntrustedLockfile wrapping ErrCorruptLockfile", err)
			}
			if !strings.Contains(err.Error(), "writable by group or others") {
				t.Errorf("ReadLockfile() error = %q, want it to explain the directory mode", err)
			}
		})
	}
}

// TestWriteLockfileErrors checks that a failed write reports an error, leaves no temporary file behind and does
// not disturb what was already at the path.
func TestWriteLockfileErrors(t *testing.T) {
	tests := []struct {
		name     string
		setup    func(t *testing.T, dir string) string
		wantErr  string
		skipRoot bool
	}{
		{
			name: "path is a non-empty directory",
			setup: func(t *testing.T, dir string) string {
				path := filepath.Join(dir, "locker.lock")
				if err := os.Mkdir(path, 0o755); err != nil {
					t.Fatalf("Mkdir() error = %v", err)
				}
				writeFile(t, filepath.Join(path, "keep"), "data", 0o644)
				return path
			},
			wantErr: "rename lockfile into place",
		},
		{
			name: "directory is read-only",
			setup: func(t *testing.T, dir string) string {
				chmod(t, dir, 0o555)
				return filepath.Join(dir, "locker.lock")
			},
			wantErr:  "create temporary lockfile",
			skipRoot: true,
		},
		{
			name: "parent is a regular file",
			setup: func(t *testing.T, dir string) string {
				parent := filepath.Join(dir, "file")
				writeFile(t, parent, "", 0o644)
				return filepath.Join(parent, "locker.lock")
			},
			wantErr: "create temporary lockfile",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.skipRoot && os.Geteuid() == 0 {
				t.Skip("root can write to a read-only directory")
			}
			dir := lockDir(t)
			t.Cleanup(func() { _ = os.Chmod(dir, 0o755) }) // Lets t.TempDir clean up.
			path := tt.setup(t, dir)
			before := dirEntries(t, dir)

			err := (LockFile{User: "alice", UID: 1000}).WriteLockfile(path)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("WriteLockfile() error = %v, want one containing %q", err, tt.wantErr)
			}
			if after := dirEntries(t, dir); strings.Join(after, ",") != strings.Join(before, ",") {
				t.Errorf("directory entries changed from %v to %v; a temporary file was left behind", before, after)
			}
		})
	}
}

// TestWriteLockfileRelativePath checks that a lockfile path without a directory is written to the current
// directory.
func TestWriteLockfileRelativePath(t *testing.T) {
	dir := lockDir(t)
	t.Chdir(dir)

	if err := (LockFile{User: "alice", UID: 1000}).WriteLockfile("locker.lock"); err != nil {
		t.Fatalf("WriteLockfile() error = %v", err)
	}
	lf, err := ReadLockfile(filepath.Join(dir, "locker.lock"))
	if err != nil || lf.User != "alice" {
		t.Fatalf("ReadLockfile() = %+v, %v; want alice", lf, err)
	}
	if entries := dirEntries(t, dir); len(entries) != 1 {
		t.Errorf("directory holds %v, want only locker.lock", entries)
	}
}

// TestRemoveLockfileError checks that a failure other than a missing file is returned as is rather than reported
// as ErrNoLockfile.
func TestRemoveLockfileError(t *testing.T) {
	path := filepath.Join(lockDir(t), "locker.lock")
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatalf("Mkdir() error = %v", err)
	}
	writeFile(t, filepath.Join(path, "keep"), "data", 0o644)

	err := (LockFile{}).RemoveLockfile(path)
	if err == nil || errors.Is(err, ErrNoLockfile) {
		t.Fatalf("RemoveLockfile() error = %v, want a removal error other than ErrNoLockfile", err)
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Errorf("RemoveLockfile() disturbed the directory at the path: %v", statErr)
	}
}

func TestLockFileString(t *testing.T) {
	unlock := time.Date(2026, 5, 1, 17, 30, 0, 0, time.UTC)
	tests := []struct {
		name string
		lf   LockFile
		want []string
	}{
		{
			name: "minimal",
			lf:   LockFile{User: "alice", UID: 1000},
			want: []string{
				"User:          alice",
				"UID:           1000",
				"Email:         N/A",
				"UnlockTime:    N/A",
				"UnlockOnExit:  false",
				"UnlockOnIdle:  0s",
				"AllowedUsers:  -",
				"AllowedGroups: -",
			},
		},
		{
			name: "all fields",
			lf: LockFile{
				User: "bob", UID: 1001, Reason: "kernel upgrade", Email: "bob@example.com", Session: "42",
				TTY: "pts/3", UnlockTime: unlock, UnlockOnExit: true, UnlockOnIdle: 15 * time.Minute,
				AllowedUsers: []string{"carol", "dave"}, AllowedGroups: []string{"ops", "dev"},
			},
			want: []string{
				"User:          bob",
				"Reason:        kernel upgrade",
				"Email:         bob@example.com",
				"Session:       42",
				"TTY:           pts/3",
				"UnlockTime:    2026-05-01 17:30:00 UTC",
				"UnlockOnExit:  true",
				"UnlockOnIdle:  15m0s",
				"AllowedUsers:  carol, dave",
				"AllowedGroups: ops, dev",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.lf.String()
			if !strings.HasPrefix(got, "LockFile:\n") {
				t.Errorf("String() = %q, want it to start with %q", got, "LockFile:\n")
			}
			for _, line := range tt.want {
				if !strings.Contains(got, "\n  "+line) {
					t.Errorf("String() is missing line %q:\n%s", line, got)
				}
			}
		})
	}
}

// TestEnsureLockDirCreateFails checks that EnsureLockDir reports a directory it cannot create.
func TestEnsureLockDirCreateFails(t *testing.T) {
	parent := filepath.Join(lockDir(t), "file")
	writeFile(t, parent, "", 0o644)

	err := EnsureLockDir(filepath.Join(parent, "locker"))
	if err == nil || !strings.Contains(err.Error(), "create lockfile directory") {
		t.Fatalf("EnsureLockDir() error = %v, want a create error", err)
	}
}

// dirEntries returns the sorted names in dir.
func dirEntries(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir() error = %v", err)
	}
	names := make([]string, len(entries))
	for i, e := range entries {
		names[i] = e.Name()
	}
	return names
}
