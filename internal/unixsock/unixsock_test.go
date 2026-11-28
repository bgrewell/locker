package unixsock

import (
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// sockDir returns a short temporary directory with mode 0755, so socket paths stay under the kernel's length
// limit and the directory passes the trust checks whatever the umask.
func sockDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "us")
	if err != nil {
		t.Fatalf("MkdirTemp() error = %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(dir, 0o755) // Lets the removal below succeed after tests that change the mode.
		_ = os.RemoveAll(dir)
	})
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatalf("Chmod() error = %v", err)
	}
	return dir
}

// staleSocket leaves a socket file at path that nothing listens on.
func staleSocket(t *testing.T, path string) {
	t.Helper()
	lis, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatalf("ListenUnix() error = %v", err)
	}
	lis.SetUnlinkOnClose(false)
	if err := lis.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
}

func TestListen(t *testing.T) {
	uid, gid := os.Geteuid(), os.Getegid()
	tests := []struct {
		name     string
		setup    func(t *testing.T, path string)
		opts     []Option
		subdir   bool
		wantErr  error
		anyErr   bool
		wantMode fs.FileMode
		wantKept bool // whatever was at the path must still be there
	}{
		{name: "fresh", wantMode: DefaultMode},
		{name: "with group", opts: []Option{WithGroup(gid)}, wantMode: GroupMode},
		{name: "negative group ignored", opts: []Option{WithGroup(-1)}, wantMode: DefaultMode},
		{name: "creates directory", subdir: true, wantMode: DefaultMode},
		{name: "stale socket replaced", setup: staleSocket, wantMode: DefaultMode},
		{
			name: "live socket refused",
			setup: func(t *testing.T, path string) {
				lis, err := net.Listen("unix", path)
				if err != nil {
					t.Fatalf("Listen() error = %v", err)
				}
				t.Cleanup(func() { _ = lis.Close() })
			},
			wantErr: ErrInUse, wantKept: true,
		},
		{
			name: "regular file refused",
			setup: func(t *testing.T, path string) {
				if err := os.WriteFile(path, []byte("data"), 0o644); err != nil {
					t.Fatalf("WriteFile() error = %v", err)
				}
			},
			wantErr: ErrNotSocket, wantKept: true,
		},
		{
			name: "directory refused",
			setup: func(t *testing.T, path string) {
				if err := os.Mkdir(path, 0o755); err != nil {
					t.Fatalf("Mkdir() error = %v", err)
				}
			},
			wantErr: ErrNotSocket, wantKept: true,
		},
		{
			name: "symlink refused",
			setup: func(t *testing.T, path string) {
				target := path + ".target"
				staleSocket(t, target)
				if err := os.Symlink(target, path); err != nil {
					t.Fatalf("Symlink() error = %v", err)
				}
			},
			wantErr: ErrNotSocket, wantKept: true,
		},
		{
			name: "group writable directory",
			setup: func(t *testing.T, path string) {
				if err := os.Chmod(filepath.Dir(path), 0o775); err != nil {
					t.Fatalf("Chmod() error = %v", err)
				}
			},
			wantErr: ErrUntrustedDir,
		},
		{
			name: "world writable directory",
			setup: func(t *testing.T, path string) {
				if err := os.Chmod(filepath.Dir(path), 0o757); err != nil {
					t.Fatalf("Chmod() error = %v", err)
				}
			},
			wantErr: ErrUntrustedDir,
		},
		{name: "directory owned by someone else", opts: []Option{WithDirOwners(uid + 1)}, wantErr: ErrUntrustedDir},
		{
			name:    "chown failure",
			opts:    []Option{WithGroup(gid), withChown(func(string, int, int) error { return syscall.EPERM })},
			wantErr: syscall.EPERM,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := sockDir(t)
			if tt.subdir {
				dir = filepath.Join(dir, "sub")
			}
			path := filepath.Join(dir, "d.sock")
			if tt.setup != nil {
				tt.setup(t, path)
			}
			var before fs.FileInfo
			if tt.wantKept {
				var err error
				if before, err = os.Lstat(path); err != nil {
					t.Fatalf("Lstat() error = %v", err)
				}
			}

			lis, err := Listen(path, tt.opts...)
			if tt.wantErr != nil || tt.anyErr {
				if err == nil {
					_ = lis.Close()
					t.Fatal("Listen() error = nil, want an error")
				}
				if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
					t.Fatalf("Listen() error = %v, want %v", err, tt.wantErr)
				}
				if tt.wantKept {
					after, err := os.Lstat(path)
					if err != nil || !os.SameFile(before, after) {
						t.Errorf("the existing %s at the socket path was disturbed (err %v)", before.Mode().Type(), err)
					}
				} else if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("socket left behind after a failed Listen: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Listen() error = %v", err)
			}

			fi, err := os.Lstat(path)
			if err != nil {
				t.Fatalf("Lstat() error = %v", err)
			}
			if fi.Mode().Type() != fs.ModeSocket {
				t.Errorf("type = %v, want socket", fi.Mode().Type())
			}
			if fi.Mode().Perm() != tt.wantMode {
				t.Errorf("mode = %04o, want %04o", fi.Mode().Perm(), tt.wantMode)
			}
			if st := fi.Sys().(*syscall.Stat_t); int(st.Gid) != gid {
				t.Errorf("gid = %d, want %d", st.Gid, gid)
			}
			if tt.subdir {
				di, err := os.Stat(dir)
				if err != nil || di.Mode().Perm()&0o022 != 0 {
					t.Errorf("created directory mode = %v (err %v), want no group or other write", di.Mode(), err)
				}
			}

			conn, err := net.Dial("unix", path)
			if err != nil {
				t.Fatalf("Dial() error = %v", err)
			}
			_ = conn.Close()
			if err := lis.Close(); err != nil {
				t.Fatalf("Close() error = %v", err)
			}
			if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("socket not removed on Close: %v", err)
			}
		})
	}
}

func TestListenRejectsBadPaths(t *testing.T) {
	for _, p := range []string{"", "relative.sock", "/tmp/../tmp/x.sock", "/tmp/x/"} {
		t.Run(p, func(t *testing.T) {
			lis, err := Listen(p)
			if err == nil {
				_ = lis.Close()
				t.Fatalf("Listen(%q) error = nil, want an error", p)
			}
		})
	}
}

func TestRemoveStale(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(t *testing.T, path string)
		wantErr error
		gone    bool
	}{
		{name: "nothing there", gone: true},
		{name: "stale socket", setup: staleSocket, gone: true},
		{
			name: "regular file",
			setup: func(t *testing.T, path string) {
				if err := os.WriteFile(path, nil, 0o600); err != nil {
					t.Fatalf("WriteFile() error = %v", err)
				}
			},
			wantErr: ErrNotSocket,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(sockDir(t), "s.sock")
			if tt.setup != nil {
				tt.setup(t, path)
			}
			err := RemoveStale(path)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("RemoveStale() error = %v, want %v", err, tt.wantErr)
			}
			_, statErr := os.Lstat(path)
			if gone := errors.Is(statErr, fs.ErrNotExist); gone != tt.gone {
				t.Errorf("path removed = %t, want %t", gone, tt.gone)
			}
		})
	}
}

func TestTypeName(t *testing.T) {
	tests := []struct {
		mode fs.FileMode
		want string
	}{
		{0, "regular file"},
		{fs.ModeDir, "directory"},
		{fs.ModeSymlink, "symlink"},
		{fs.ModeNamedPipe, "named pipe"},
		{fs.ModeDevice, "device"},
		{fs.ModeSocket, "non-socket file"},
	}
	for _, tt := range tests {
		if got := typeName(tt.mode); got != tt.want {
			t.Errorf("typeName(%v) = %q, want %q", tt.mode, got, tt.want)
		}
	}
}
