package main

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"

	api "locker/api/go"
)

// shortSocketDir returns a temporary directory with mode 0755 and a path short enough for a unix socket.
func shortSocketDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "cli")
	if err != nil {
		t.Fatalf("MkdirTemp() error = %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatalf("Chmod() error = %v", err)
	}
	return dir
}

// TestDial checks dial against a unix socket that serves gRPC and against sockets the CLI cannot use. All of
// them live in a temporary directory.
func TestDial(t *testing.T) {
	dir := shortSocketDir(t)

	servingPath := filepath.Join(dir, "serving.sock")
	serving, err := net.Listen("unix", servingPath)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := grpc.NewServer()
	api.RegisterLockerServiceServer(srv, api.UnimplementedLockerServiceServer{})
	go func() {
		_ = srv.Serve(serving) // Serve returns when the server is stopped at the end of the test.
	}()
	t.Cleanup(srv.Stop)

	stalePath := filepath.Join(dir, "stale.sock")
	stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: stalePath, Net: "unix"})
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	stale.SetUnlinkOnClose(false)
	if err := stale.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// A socket the test user may not write to stands in for lockerd's root:locker 0660 socket seen by a user
	// outside the locker group.
	deniedPath := filepath.Join(dir, "denied.sock")
	denied, err := net.Listen("unix", deniedPath)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = denied.Close() })
	if err := os.Chmod(deniedPath, 0o000); err != nil {
		t.Fatalf("chmod: %v", err)
	}

	tests := []struct {
		name       string
		path       string
		wantExit   int
		wantErr    error
		wantMsg    string
		skipAsRoot bool
	}{
		{name: "daemon running", path: servingPath, wantExit: exitOK},
		{name: "daemon not running", path: filepath.Join(dir, "missing.sock"), wantExit: exitUnavailable,
			wantErr: errUnavailable, wantMsg: "is the lockerd service running?"},
		{name: "stale socket", path: stalePath, wantExit: exitUnavailable, wantErr: errUnavailable,
			wantMsg: "is the lockerd service running?"},
		{name: "permission denied", path: deniedPath, wantExit: exitPermission, wantErr: errPermission,
			wantMsg:    "permission denied connecting to lockerd; you must be root or in the 'locker' group (usermod -aG locker $USER, then log in again)",
			skipAsRoot: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.skipAsRoot && os.Geteuid() == 0 {
				t.Skip("root bypasses socket permissions")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			start := time.Now()
			client, closeConn, err := grpcConnector(tt.path)(ctx)
			if exitCodeFor(err) != tt.wantExit {
				t.Fatalf("exit code = %d, want %d (err = %v)", exitCodeFor(err), tt.wantExit, err)
			}
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("error = %v, want %v", err, tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantMsg) {
					t.Errorf("error = %q, want it to contain %q", err, tt.wantMsg)
				}
				if elapsed := time.Since(start); elapsed > readyTimeout+time.Second {
					t.Errorf("dial took %v, want at most about %v", elapsed, readyTimeout)
				}
				return
			}
			if err != nil {
				t.Fatalf("connect: %v", err)
			}
			if client == nil {
				t.Fatal("client is nil")
			}
			if err := closeConn(); err != nil {
				t.Errorf("close: %v", err)
			}
		})
	}
}

// TestRunReportsDialErrors runs whole commands against a socket the CLI cannot connect to and checks the message
// and exit code users see.
func TestRunReportsDialErrors(t *testing.T) {
	missing := filepath.Join(shortSocketDir(t), "missing.sock")
	for _, args := range [][]string{{"lock"}, {"unlock"}, {"status"}} {
		t.Run(args[0], func(t *testing.T) {
			var stdout, stderr strings.Builder
			c := newCLI(withOutput(&stdout, &stderr), withConnector(grpcConnector(missing)))
			if got := c.run(args); got != exitUnavailable {
				t.Fatalf("exit = %d, want %d; stderr:\n%s", got, exitUnavailable, stderr.String())
			}
			if want := "locker: cannot reach lockerd at " + missing; !strings.Contains(stderr.String(), want) {
				t.Errorf("stderr = %q, want it to contain %q", stderr.String(), want)
			}
		})
	}
}

func TestSocketPath(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		want string
	}{
		{name: "default", env: nil, want: "/run/locker/lockerd.sock"},
		{name: "override", env: map[string]string{"LOCKER_SOCKET": "/tmp/test.sock"}, want: "/tmp/test.sock"},
		{name: "empty override ignored", env: map[string]string{"LOCKER_SOCKET": ""}, want: "/run/locker/lockerd.sock"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := socketPath(func(k string) string { return tt.env[k] }); got != tt.want {
				t.Errorf("socketPath() = %q, want %q", got, tt.want)
			}
		})
	}
}
