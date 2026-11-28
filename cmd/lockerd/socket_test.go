package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	locker "locker/api/go"
	"locker/internal/lock"
	"locker/internal/nss"
	"locker/internal/unixsock"
	"locker/pkg/controller"
	"locker/pkg/server"
)

// socketDir returns a short temporary directory with mode 0755 for a socket.
func socketDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "ld")
	if err != nil {
		t.Fatalf("MkdirTemp() error = %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatalf("Chmod() error = %v", err)
	}
	return dir
}

func TestListenSocket(t *testing.T) {
	gid := os.Getegid()
	found := func(context.Context, string) (uint32, error) { return uint32(gid), nil }
	missing := func(_ context.Context, name string) (uint32, error) {
		return 0, fmt.Errorf("group %s: %w", name, nss.ErrNotFound)
	}
	broken := func(context.Context, string) (uint32, error) { return 0, errors.New("sssd is down") }

	tests := []struct {
		name      string
		groupID   GroupIDFunc
		setup     func(t *testing.T, path string)
		wantMode  fs.FileMode
		wantWarn  string
		wantErr   error
		wantRetry bool
	}{
		{name: "group exists", groupID: found, wantMode: unixsock.GroupMode},
		{name: "group missing", groupID: missing, wantMode: unixsock.DefaultMode, wantWarn: "GROUP WAS NOT FOUND",
			wantRetry: true},
		{name: "group lookup fails", groupID: broken, wantMode: unixsock.DefaultMode, wantWarn: "CANNOT LOOK UP",
			wantRetry: true},
		{
			name: "stale socket replaced", groupID: found, wantMode: unixsock.GroupMode,
			setup: func(t *testing.T, path string) {
				l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
				if err != nil {
					t.Fatalf("ListenUnix() error = %v", err)
				}
				l.SetUnlinkOnClose(false)
				_ = l.Close()
			},
		},
		{
			name: "regular file refused", groupID: found, wantErr: unixsock.ErrNotSocket,
			setup: func(t *testing.T, path string) {
				if err := os.WriteFile(path, []byte("keep me"), 0o644); err != nil {
					t.Fatalf("WriteFile() error = %v", err)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(socketDir(t), "lockerd.sock")
			if tt.setup != nil {
				tt.setup(t, path)
			}
			core, logs := observer.New(zapcore.DebugLevel)
			lis, retry, err := listenSocket(path, "locker", tt.groupID, zap.New(core))
			if (retry != nil) != tt.wantRetry {
				t.Errorf("retrier returned = %t, want %t", retry != nil, tt.wantRetry)
			}
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("listenSocket() error = %v, want %v", err, tt.wantErr)
				}
				if data, err := os.ReadFile(path); err != nil || string(data) != "keep me" {
					t.Errorf("the file at the socket path was disturbed: %q, %v", data, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("listenSocket() error = %v", err)
			}
			defer func() { _ = lis.Close() }()
			fi, err := os.Lstat(path)
			if err != nil {
				t.Fatalf("Lstat() error = %v", err)
			}
			if fi.Mode().Perm() != tt.wantMode {
				t.Errorf("mode = %04o, want %04o", fi.Mode().Perm(), tt.wantMode)
			}
			if st := fi.Sys().(*syscall.Stat_t); int(st.Gid) != gid {
				t.Errorf("gid = %d, want %d", st.Gid, gid)
			}
			warned := logs.FilterLevelExact(zapcore.WarnLevel).FilterMessageSnippet(tt.wantWarn).Len() > 0
			if tt.wantWarn != "" && !warned {
				t.Errorf("no warning containing %q; logs %v", tt.wantWarn, logs.All())
			}
			if tt.wantWarn == "" && logs.FilterLevelExact(zapcore.WarnLevel).Len() > 0 {
				t.Errorf("unexpected warnings: %v", logs.FilterLevelExact(zapcore.WarnLevel).All())
			}
		})
	}
}

func TestNewLockerService(t *testing.T) {
	tests := []struct {
		name string
		sc   controller.SessionChecker
	}{
		{name: "logind checker", sc: NewSessionChecker()},
		{name: "other checker", sc: controller.NopSessionChecker{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if NewLockerService(fakeCtrl{}, zap.NewNop(), NewResolver(), tt.sc) == nil {
				t.Error("NewLockerService() = nil")
			}
		})
	}
}

// fakeCtrl is a controller that reports the system unlocked and refuses everything else.
type fakeCtrl struct{ controller.LockController }

func (fakeCtrl) Status() (lock.LockStatus, *lock.LockFile, error) {
	return lock.StatusUnlocked, nil, nil
}

// TestAuthenticatedServer serves the API through newAuthenticatedServer on a real socket and checks that RPCs
// from the test process are authenticated.
func TestAuthenticatedServer(t *testing.T) {
	path := filepath.Join(socketDir(t), "lockerd.sock")
	lis, err := unixsock.Listen(path)
	if err != nil {
		t.Fatalf("Listen() error = %v", err)
	}
	srv := newAuthenticatedServer(server.NewLockerServiceServer(fakeCtrl{}, nil))
	go func() { _ = srv.Serve(lis) }()
	defer srv.Stop()

	conn, err := grpc.NewClient("unix://"+path, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := locker.NewLockerServiceClient(conn).Status(ctx, &locker.StatusRequest{})
	if err != nil {
		t.Fatalf("Status() error = %v (code %v)", err, status.Code(err))
	}
	if resp.GetState() != locker.StatusResponse_UNLOCKED {
		t.Errorf("Status() = %v, want UNLOCKED", resp.GetState())
	}
	if status.Code(err) != codes.OK {
		t.Errorf("code = %v", status.Code(err))
	}
}
