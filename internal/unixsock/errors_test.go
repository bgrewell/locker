package unixsock

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// TestListenSetupErrors checks the failures Listen reports before it binds the socket.
func TestListenSetupErrors(t *testing.T) {
	tests := []struct {
		name    string
		path    func(t *testing.T, dir string) string
		wantErr error
		wantMsg string
	}{
		{
			name: "directory cannot be created",
			path: func(t *testing.T, dir string) string {
				parent := filepath.Join(dir, "file")
				if err := os.WriteFile(parent, nil, 0o644); err != nil {
					t.Fatalf("WriteFile() error = %v", err)
				}
				return filepath.Join(parent, "sub", "d.sock")
			},
			wantMsg: "create socket directory",
		},
		{
			// A symlinked directory could be repointed by whoever owns the link, so it is refused even when its
			// target would pass the checks.
			name: "directory is a symlink",
			path: func(t *testing.T, dir string) string {
				real := filepath.Join(dir, "real")
				if err := os.Mkdir(real, 0o755); err != nil {
					t.Fatalf("Mkdir() error = %v", err)
				}
				if err := os.Chmod(real, 0o755); err != nil {
					t.Fatalf("Chmod() error = %v", err)
				}
				link := filepath.Join(dir, "link")
				if err := os.Symlink(real, link); err != nil {
					t.Fatalf("Symlink() error = %v", err)
				}
				return filepath.Join(link, "d.sock")
			},
			wantErr: ErrUntrustedDir,
			wantMsg: "is not a directory",
		},
		{
			name: "path too long to bind",
			path: func(t *testing.T, dir string) string {
				return filepath.Join(dir, strings.Repeat("s", 120)+".sock")
			},
			wantMsg: "listen on",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := tt.path(t, sockDir(t))
			lis, err := Listen(path)
			if err == nil {
				_ = lis.Close()
				t.Fatal("Listen() error = nil, want an error")
			}
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Errorf("Listen() error = %v, want %v", err, tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantMsg) {
				t.Errorf("Listen() error = %q, want it to contain %q", err, tt.wantMsg)
			}
			if fi, err := os.Lstat(path); err == nil {
				t.Errorf("a %v was created at the socket path", fi.Mode().Type())
			}
		})
	}
}

// TestRemoveStaleErrors checks that RemoveStale reports, rather than ignores, a path it cannot inspect, probe or
// remove.
func TestRemoveStaleErrors(t *testing.T) {
	tests := []struct {
		name     string
		setup    func(t *testing.T, dir string) string
		wantMsg  string
		skipRoot bool
	}{
		{
			name: "path cannot be inspected",
			setup: func(t *testing.T, dir string) string {
				parent := filepath.Join(dir, "file")
				if err := os.WriteFile(parent, nil, 0o644); err != nil {
					t.Fatalf("WriteFile() error = %v", err)
				}
				return filepath.Join(parent, "s.sock")
			},
			wantMsg: "inspect",
		},
		{
			// Connecting needs write permission on the socket, so the probe fails with EACCES rather than
			// ECONNREFUSED, and the socket cannot be shown to be stale.
			name: "socket cannot be probed",
			setup: func(t *testing.T, dir string) string {
				path := filepath.Join(dir, "s.sock")
				staleSocket(t, path)
				if err := os.Chmod(path, 0); err != nil {
					t.Fatalf("Chmod() error = %v", err)
				}
				return path
			},
			wantMsg:  "probe existing socket",
			skipRoot: true,
		},
		{
			name: "stale socket cannot be removed",
			setup: func(t *testing.T, dir string) string {
				path := filepath.Join(dir, "s.sock")
				staleSocket(t, path)
				if err := os.Chmod(dir, 0o555); err != nil {
					t.Fatalf("Chmod() error = %v", err)
				}
				return path
			},
			wantMsg:  "remove stale socket",
			skipRoot: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.skipRoot && os.Geteuid() == 0 {
				t.Skip("root bypasses the file permissions this case relies on")
			}
			path := tt.setup(t, sockDir(t))
			err := RemoveStale(path)
			if err == nil || !strings.Contains(err.Error(), tt.wantMsg) {
				t.Fatalf("RemoveStale() error = %v, want one containing %q", err, tt.wantMsg)
			}
			if errors.Is(err, ErrNotSocket) || errors.Is(err, ErrInUse) {
				t.Errorf("RemoveStale() error = %v, want neither ErrNotSocket nor ErrInUse", err)
			}
		})
	}
}

func TestSetGroup(t *testing.T) {
	gid := os.Getegid()
	regularFile := func(t *testing.T, path string) {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}
	}
	symlinkToSocket := func(t *testing.T, path string) {
		staleSocket(t, path+".target")
		if err := os.Symlink(path+".target", path); err != nil {
			t.Fatalf("Symlink() error = %v", err)
		}
	}
	tests := []struct {
		name     string
		setup    func(t *testing.T, path string)
		gid      int
		wantErr  error // with anyErr false, nil means SetGroup must succeed
		anyErr   bool
		skipRoot bool
	}{
		{name: "own group", setup: staleSocket, gid: gid},
		{name: "negative gid", setup: staleSocket, gid: -1, anyErr: true},
		{name: "nothing at the path", gid: gid, wantErr: fs.ErrNotExist},
		{name: "regular file refused", setup: regularFile, gid: gid, wantErr: ErrNotSocket},
		{name: "symlink to a socket refused", setup: symlinkToSocket, gid: gid, wantErr: ErrNotSocket},
		{name: "group the process is not in", setup: staleSocket, gid: foreignGID(t), wantErr: syscall.EPERM,
			skipRoot: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.skipRoot && os.Geteuid() == 0 {
				t.Skip("root may give a file to any group")
			}
			path := filepath.Join(sockDir(t), "s.sock")
			var before fs.FileInfo
			if tt.setup != nil {
				tt.setup(t, path)
				var err error
				if before, err = os.Lstat(path); err != nil {
					t.Fatalf("Lstat() error = %v", err)
				}
			}

			err := SetGroup(path, tt.gid)
			if tt.wantErr == nil && !tt.anyErr {
				if err != nil {
					t.Fatalf("SetGroup() error = %v", err)
				}
				fi, err := os.Lstat(path)
				if err != nil {
					t.Fatalf("Lstat() error = %v", err)
				}
				if fi.Mode().Perm() != GroupMode {
					t.Errorf("mode = %04o, want %04o", fi.Mode().Perm(), GroupMode)
				}
				if st := fi.Sys().(*syscall.Stat_t); int(st.Gid) != tt.gid {
					t.Errorf("gid = %d, want %d", st.Gid, tt.gid)
				}
				return
			}
			if err == nil {
				t.Fatal("SetGroup() error = nil, want an error")
			}
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Fatalf("SetGroup() error = %v, want %v", err, tt.wantErr)
			}
			if before != nil {
				after, err := os.Lstat(path)
				if err != nil {
					t.Fatalf("Lstat() error = %v", err)
				}
				if after.Mode() != before.Mode() {
					t.Errorf("mode changed from %v to %v after a failed SetGroup", before.Mode(), after.Mode())
				}
			}
		})
	}
}

// foreignGID returns a group ID the test process is not a member of, so changing a file to it fails for a
// non-root process.
func foreignGID(t *testing.T) int {
	t.Helper()
	groups, err := os.Getgroups()
	if err != nil {
		t.Fatalf("Getgroups() error = %v", err)
	}
	groups = append(groups, os.Getegid(), os.Getgid())
	for gid := 1; gid < 65534; gid++ {
		if !slices.Contains(groups, gid) {
			return gid
		}
	}
	t.Fatal("no group ID outside the process's groups")
	return -1
}
