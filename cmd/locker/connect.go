package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"syscall"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"

	api "locker/api/go"
)

// defaultSocket is the unix socket lockerd listens on by default.
const defaultSocket = "/run/locker/lockerd.sock"

// socketEnv names the environment variable that overrides the socket path. It exists for testing; lockerd's
// socket_path setting does not change where the CLI connects.
const socketEnv = "LOCKER_SOCKET"

// readyTimeout bounds how long dial waits for lockerd to accept the connection.
const readyTimeout = 2 * time.Second

// permissionHint is shown when the caller may not connect to lockerd's socket.
const permissionHint = "permission denied connecting to lockerd; you must be root or in the 'locker' group " +
	"(usermod -aG locker $USER, then log in again)"

// socketPath returns the socket the CLI connects to: the value of LOCKER_SOCKET read through getenv, or
// defaultSocket.
func socketPath(getenv func(string) string) string {
	if p := getenv(socketEnv); p != "" {
		return p
	}
	return defaultSocket
}

// dialRecorder dials the unix socket and remembers the last dial error, so that dial can explain why a
// connection failed instead of only reporting that it did.
type dialRecorder struct {
	path string

	mu      sync.Mutex
	lastErr error
}

// dial connects to the socket. The address chosen by gRPC is ignored.
func (d *dialRecorder) dial(ctx context.Context, _ string) (net.Conn, error) {
	var nd net.Dialer
	conn, err := nd.DialContext(ctx, "unix", d.path)
	d.mu.Lock()
	d.lastErr = err
	d.mu.Unlock()
	return conn, err
}

// err returns the error of the last dial attempt.
func (d *dialRecorder) err() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lastErr
}

// dial connects to lockerd on the unix socket at path and waits, for at most readyTimeout or until ctx ends, for
// the connection to become ready, so that a daemon that is not running is reported straight away with a clear
// message. The returned error wraps errPermission when the caller may not use the socket, and errUnavailable when
// lockerd cannot be reached for any other reason.
//
// All connection setup for the CLI lives here so the transport can be replaced in one place.
func dial(ctx context.Context, path string) (*grpc.ClientConn, error) {
	rec := &dialRecorder{path: path}
	conn, err := grpc.NewClient("passthrough:///lockerd",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(rec.dial),
	)
	if err != nil {
		return nil, fmt.Errorf("connect to lockerd at %s: %w", path, err)
	}
	ctx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()
	if err := waitReady(ctx, conn, rec.err); err != nil {
		_ = conn.Close() // The connection was never usable; its close error adds nothing.
		return nil, dialError(path, err)
	}
	return conn, nil
}

// dialError explains why connecting to lockerd at path failed with err.
func dialError(path string, err error) error {
	if errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) {
		return fmt.Errorf("%w: %s (socket %s)", errPermission, permissionHint, path)
	}
	return fmt.Errorf("%w at %s; is the lockerd service running? (check with 'systemctl status lockerd')",
		errUnavailable, path)
}

// waitReady starts connecting conn and blocks until it is ready or ctx ends. If the connection fails and lastErr
// reports why, that error is returned at once rather than waiting for the timeout, since retrying will not help.
func waitReady(ctx context.Context, conn *grpc.ClientConn, lastErr func() error) error {
	conn.Connect()
	for {
		state := conn.GetState()
		switch state {
		case connectivity.Ready:
			return nil
		case connectivity.TransientFailure:
			if err := lastErr(); err != nil {
				return err
			}
		}
		if !conn.WaitForStateChange(ctx, state) {
			if err := lastErr(); err != nil {
				return err
			}
			return ctx.Err()
		}
	}
}

// grpcConnector returns a connectFunc that dials lockerd on the unix socket at path.
func grpcConnector(path string) connectFunc {
	return func(ctx context.Context) (api.LockerServiceClient, func() error, error) {
		conn, err := dial(ctx, path)
		if err != nil {
			return nil, nil, err
		}
		return api.NewLockerServiceClient(conn), conn.Close, nil
	}
}
