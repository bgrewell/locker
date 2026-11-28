package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"go.uber.org/fx/fxtest"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	locker "locker/api/go"
	"locker/internal/config"
	"locker/internal/nss"
	"locker/internal/unixsock"
	"locker/pkg/controller"
	"locker/pkg/server"
)

// exitStatus is an error carrying a command's exit status, like *exec.ExitError.
type exitStatus int

func (e exitStatus) Error() string { return "exit status " + strconv.Itoa(int(e)) }
func (e exitStatus) ExitCode() int { return int(e) }

// groupResolver returns an NSS resolver whose getent answers a lookup of the locker group with gid, or reports
// the group missing when gid is negative.
func groupResolver(gid int) *nss.Resolver {
	return nss.New(nss.WithRunner(func(_ context.Context, name string, args ...string) ([]byte, []byte, error) {
		if name != "getent" || len(args) != 3 || args[0] != "group" || args[2] != server.DefaultLockerGroup {
			return nil, nil, fmt.Errorf("unexpected command %s %v", name, args)
		}
		if gid < 0 {
			return nil, nil, exitStatus(2) // getent's "key not found" status
		}
		return []byte(fmt.Sprintf("%s:x:%d:\n", server.DefaultLockerGroup, gid)), nil, nil
	}))
}

// TestNewGRPCServer runs the server through its fx lifecycle on a real socket: it must serve authenticated RPCs
// once started, stop promptly even while a group lookup retry is pending, and remove its socket when stopped.
func TestNewGRPCServer(t *testing.T) {
	tests := []struct {
		name      string
		gid       int
		wantMode  fs.FileMode
		wantRetry bool
	}{
		{name: "locker group exists", gid: os.Getegid(), wantMode: unixsock.GroupMode},
		{name: "locker group missing", gid: -1, wantMode: unixsock.DefaultMode, wantRetry: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.SocketPath = filepath.Join(socketDir(t), "lockerd.sock")
			core, logs := observer.New(zapcore.DebugLevel)
			svc := server.NewLockerServiceServer(fakeCtrl{}, nil)
			lc := fxtest.NewLifecycle(t)

			srv, err := NewGRPCServer(lc, cfg, zap.New(core), svc, groupResolver(tt.gid))
			if err != nil {
				t.Fatalf("NewGRPCServer() error = %v", err)
			}
			if srv == nil {
				t.Fatal("NewGRPCServer() returned a nil server")
			}
			fi, err := os.Lstat(cfg.SocketPath)
			if err != nil {
				t.Fatalf("Lstat() error = %v", err)
			}
			if fi.Mode().Perm() != tt.wantMode {
				t.Errorf("socket mode = %04o, want %04o", fi.Mode().Perm(), tt.wantMode)
			}
			warned := logs.FilterLevelExact(zapcore.WarnLevel).FilterMessageSnippet("GROUP WAS NOT FOUND").Len() > 0
			if warned != tt.wantRetry {
				t.Errorf("missing group warning logged = %t, want %t", warned, tt.wantRetry)
			}

			lc.RequireStart()
			if got := callStatus(t, cfg.SocketPath); got != locker.StatusResponse_UNLOCKED {
				t.Errorf("Status() = %v, want UNLOCKED", got)
			}

			stopped := make(chan struct{})
			go func() {
				defer close(stopped)
				lc.RequireStop()
			}()
			select {
			case <-stopped:
			case <-time.After(5 * time.Second):
				t.Fatal("stopping the server did not return; the group retry was not cancelled")
			}
			if _, err := os.Lstat(cfg.SocketPath); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("socket still present after stop: %v", err)
			}
		})
	}
}

// TestNewGRPCServerListenError checks that a socket that cannot be created is reported to fx as an error, so the
// daemon fails to start instead of running without an API.
func TestNewGRPCServerListenError(t *testing.T) {
	dir := socketDir(t)
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatalf("Chmod() error = %v", err)
	}
	cfg := config.Default()
	cfg.SocketPath = filepath.Join(dir, "lockerd.sock")

	srv, err := NewGRPCServer(fxtest.NewLifecycle(t), cfg, zap.NewNop(),
		server.NewLockerServiceServer(fakeCtrl{}, nil), groupResolver(os.Getegid()))
	if !errors.Is(err, unixsock.ErrUntrustedDir) {
		t.Fatalf("NewGRPCServer() error = %v, want %v", err, unixsock.ErrUntrustedDir)
	}
	if srv != nil {
		t.Error("NewGRPCServer() returned a server along with an error")
	}
	if _, err := os.Lstat(cfg.SocketPath); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a socket was created despite the error: %v", err)
	}
}

// callStatus asks the server listening at path for the lock status.
func callStatus(t *testing.T, path string) locker.StatusResponse_LockState {
	t.Helper()
	conn, err := grpc.NewClient("unix://"+path, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := locker.NewLockerServiceClient(conn).Status(ctx, &locker.StatusRequest{})
	if err != nil {
		t.Fatalf("Status() error = %v", err)
	}
	return resp.GetState()
}

// lifecycleCtrl is a controller that records Start and Stop and returns the configured errors.
type lifecycleCtrl struct {
	controller.LockController
	startErr, stopErr error
	started, stopped  int
}

func (c *lifecycleCtrl) Start() error { c.started++; return c.startErr }
func (c *lifecycleCtrl) Stop() error  { c.stopped++; return c.stopErr }

func TestRegisterControllerLifecycle(t *testing.T) {
	errStart := errors.New("lockfile directory is unsafe")
	errStop := errors.New("stop failed")
	tests := []struct {
		name        string
		ctrl        *lifecycleCtrl
		wantStart   error
		wantStop    error
		wantStopped int
	}{
		{name: "start and stop", ctrl: &lifecycleCtrl{}, wantStopped: 1},
		// fx does not run the stop hook of a hook whose start failed.
		{name: "start fails", ctrl: &lifecycleCtrl{startErr: errStart}, wantStart: errStart},
		{name: "stop fails", ctrl: &lifecycleCtrl{stopErr: errStop}, wantStop: errStop, wantStopped: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lc := fxtest.NewLifecycle(t)
			RegisterControllerLifecycle(lc, tt.ctrl)
			ctx := context.Background()

			if err := lc.Start(ctx); !errors.Is(err, tt.wantStart) {
				t.Fatalf("Start() error = %v, want %v", err, tt.wantStart)
			}
			if tt.ctrl.started != 1 {
				t.Errorf("controller started %d times, want 1", tt.ctrl.started)
			}
			if err := lc.Stop(ctx); !errors.Is(err, tt.wantStop) {
				t.Errorf("Stop() error = %v, want %v", err, tt.wantStop)
			}
			if tt.ctrl.stopped != tt.wantStopped {
				t.Errorf("controller stopped %d times, want %d", tt.ctrl.stopped, tt.wantStopped)
			}
		})
	}
}
