package main

import (
	"context"
	"fmt"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"

	api "locker/api/go"
)

// defaultAddress is the address lockerd listens on by default.
const defaultAddress = "localhost:5128"

// readyTimeout bounds how long dial waits for lockerd to accept the connection.
const readyTimeout = 2 * time.Second

// dial connects to lockerd at addr and waits, for at most readyTimeout or until ctx ends, for the connection to
// become ready, so that a daemon that is not running is reported straight away with a clear message. The
// returned error wraps errUnavailable in that case.
//
// All connection setup for the CLI lives here so the transport can be replaced in one place.
func dial(ctx context.Context, addr string) (*grpc.ClientConn, error) {
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, fmt.Errorf("connect to lockerd at %s: %w", addr, err)
	}
	ctx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()
	if err := waitReady(ctx, conn); err != nil {
		_ = conn.Close() // The connection was never usable; its close error adds nothing.
		return nil, fmt.Errorf("%w at %s; is the lockerd service running? (check with 'systemctl status lockerd')",
			errUnavailable, addr)
	}
	return conn, nil
}

// waitReady starts connecting conn and blocks until it is ready or ctx ends.
func waitReady(ctx context.Context, conn *grpc.ClientConn) error {
	conn.Connect()
	for {
		state := conn.GetState()
		if state == connectivity.Ready {
			return nil
		}
		if !conn.WaitForStateChange(ctx, state) {
			return ctx.Err()
		}
	}
}

// grpcConnector returns a connectFunc that dials lockerd at addr.
func grpcConnector(addr string) connectFunc {
	return func(ctx context.Context) (api.LockerServiceClient, func() error, error) {
		conn, err := dial(ctx, addr)
		if err != nil {
			return nil, nil, err
		}
		return api.NewLockerServiceClient(conn), conn.Close, nil
	}
}
