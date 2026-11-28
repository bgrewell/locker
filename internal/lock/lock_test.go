package lock

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestWriteReadRoundTrip(t *testing.T) {
	ts := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	tests := []struct {
		name string
		lf   LockFile
	}{
		{
			name: "minimal",
			lf:   LockFile{User: "alice", UID: 1000},
		},
		{
			name: "all fields",
			lf: LockFile{
				User:          "bob",
				UID:           1001,
				Reason:        "kernel upgrade",
				Email:         "bob@example.com",
				Session:       "42",
				TTY:           "pts/3",
				UnlockTime:    ts.Add(time.Hour),
				UnlockOnExit:  true,
				UnlockOnIdle:  15 * time.Minute,
				AllowedUsers:  []string{"carol", "dave"},
				AllowedGroups: []string{"ops"},
				LockedAt:      ts,
			},
		},
		{
			name: "idle only",
			lf:   LockFile{User: "erin", UID: 1002, UnlockOnIdle: 90 * time.Second},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(lockDir(t), "locker.lock")
			if err := tt.lf.WriteLockfile(path); err != nil {
				t.Fatalf("WriteLockfile() error = %v", err)
			}

			got, err := ReadLockfile(path)
			if err != nil {
				t.Fatalf("ReadLockfile() error = %v", err)
			}
			if !reflect.DeepEqual(*got, tt.lf) {
				t.Errorf("round trip mismatch:\n got  %+v\n want %+v", *got, tt.lf)
			}
		})
	}
}

func TestWriteLockfileAtomic(t *testing.T) {
	tests := []struct {
		name     string
		existing *LockFile
	}{
		{name: "new file"},
		{name: "replaces existing file", existing: &LockFile{User: "old", UID: 1}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := lockDir(t)
			path := filepath.Join(dir, "locker.lock")
			if tt.existing != nil {
				if err := tt.existing.WriteLockfile(path); err != nil {
					t.Fatalf("seed WriteLockfile() error = %v", err)
				}
			}

			lf := LockFile{User: "new", UID: 2}
			if err := lf.WriteLockfile(path); err != nil {
				t.Fatalf("WriteLockfile() error = %v", err)
			}

			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatalf("ReadDir() error = %v", err)
			}
			if len(entries) != 1 || entries[0].Name() != "locker.lock" {
				names := make([]string, 0, len(entries))
				for _, e := range entries {
					names = append(names, e.Name())
				}
				t.Fatalf("directory contents = %v, want only locker.lock", names)
			}

			info, err := os.Stat(path)
			if err != nil {
				t.Fatalf("Stat() error = %v", err)
			}
			if perm := info.Mode().Perm(); perm != 0o644 {
				t.Errorf("mode = %o, want 644", perm)
			}

			got, err := ReadLockfile(path)
			if err != nil {
				t.Fatalf("ReadLockfile() error = %v", err)
			}
			if got.User != "new" {
				t.Errorf("User = %q, want %q", got.User, "new")
			}
		})
	}
}

func TestWriteLockfileMissingDirectory(t *testing.T) {
	path := filepath.Join(lockDir(t), "missing", "locker.lock")
	if err := (LockFile{User: "alice"}).WriteLockfile(path); err == nil {
		t.Fatal("WriteLockfile() error = nil, want error for missing directory")
	}
}

func TestReadLockfileErrors(t *testing.T) {
	tests := []struct {
		name         string
		content      *string
		wantNotExist bool
		wantCorrupt  bool
	}{
		{name: "missing file", wantNotExist: true},
		{name: "empty file", content: ptr(""), wantCorrupt: true},
		{name: "truncated json", content: ptr(`{"user": "ali`), wantCorrupt: true},
		{name: "not json", content: ptr("locked by alice"), wantCorrupt: true},
		{name: "wrong type", content: ptr(`{"uid": "abc"}`), wantCorrupt: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(lockDir(t), "locker.lock")
			if tt.content != nil {
				if err := os.WriteFile(path, []byte(*tt.content), 0o644); err != nil {
					t.Fatalf("WriteFile() error = %v", err)
				}
			}

			lf, err := ReadLockfile(path)
			if err == nil {
				t.Fatalf("ReadLockfile() = %+v, want error", lf)
			}
			if lf != nil {
				t.Errorf("ReadLockfile() lockfile = %+v, want nil", lf)
			}
			// os.IsNotExist does not unwrap, and the PAM module relies on it.
			if got := os.IsNotExist(err); got != tt.wantNotExist {
				t.Errorf("os.IsNotExist(err) = %v, want %v (err = %v)", got, tt.wantNotExist, err)
			}
			if got := errors.Is(err, ErrCorruptLockfile); got != tt.wantCorrupt {
				t.Errorf("errors.Is(err, ErrCorruptLockfile) = %v, want %v (err = %v)", got, tt.wantCorrupt, err)
			}
		})
	}
}

func TestReadLockfileLegacyFormat(t *testing.T) {
	// Lockfiles written before locked_at existed must still parse.
	legacy := `{
  "user": "alice",
  "uid": 1000,
  "unlock_time": "0001-01-01T00:00:00Z",
  "unlock_on_exit": false
}`
	path := filepath.Join(lockDir(t), "locker.lock")
	if err := os.WriteFile(path, []byte(legacy), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	lf, err := ReadLockfile(path)
	if err != nil {
		t.Fatalf("ReadLockfile() error = %v", err)
	}
	if lf.User != "alice" || lf.UID != 1000 || !lf.LockedAt.IsZero() {
		t.Errorf("ReadLockfile() = %+v, want alice/1000 with zero LockedAt", lf)
	}
}

func TestRemoveLockfile(t *testing.T) {
	tests := []struct {
		name    string
		create  bool
		wantErr error
	}{
		{name: "existing file", create: true},
		{name: "missing file", wantErr: ErrNoLockfile},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(lockDir(t), "locker.lock")
			lf := LockFile{User: "alice"}
			if tt.create {
				if err := lf.WriteLockfile(path); err != nil {
					t.Fatalf("WriteLockfile() error = %v", err)
				}
			}

			err := lf.RemoveLockfile(path)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("RemoveLockfile() error = %v, want %v", err, tt.wantErr)
			}
			if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
				t.Errorf("lockfile still present after RemoveLockfile (stat err = %v)", statErr)
			}
		})
	}
}

func ptr(s string) *string { return &s }

// lockDir returns a fresh directory with mode 0755, independent of the umask, so it passes CheckLockDir.
func lockDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatalf("Chmod() error = %v", err)
	}
	return dir
}
