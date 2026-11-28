package main

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"

	api "locker/api/go"
)

// TestDial checks dial against a loopback listener that serves gRPC and against a port with nothing listening.
// Both stay on the local host.
func TestDial(t *testing.T) {
	serving, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := grpc.NewServer()
	api.RegisterLockerServiceServer(srv, api.UnimplementedLockerServiceServer{})
	go func() {
		_ = srv.Serve(serving) // Serve returns when the server is stopped at the end of the test.
	}()
	t.Cleanup(srv.Stop)

	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	closedAddr := closed.Addr().String()
	if err := closed.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	tests := []struct {
		name            string
		addr            string
		wantUnavailable bool
	}{
		{name: "daemon running", addr: serving.Addr().String()},
		{name: "daemon not running", addr: closedAddr, wantUnavailable: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			start := time.Now()
			client, closeConn, err := grpcConnector(tt.addr)(ctx)
			if tt.wantUnavailable {
				if !errors.Is(err, errUnavailable) {
					t.Fatalf("error = %v, want errUnavailable", err)
				}
				if exitCodeFor(err) != exitUnavailable {
					t.Errorf("exit code = %d, want %d", exitCodeFor(err), exitUnavailable)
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
