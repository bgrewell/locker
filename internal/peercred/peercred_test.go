package peercred

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

// shortDir returns a temporary directory with a path short enough for a unix socket.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "pc")
	if err != nil {
		t.Fatalf("MkdirTemp() error = %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatalf("Chmod() error = %v", err)
	}
	return dir
}

func self() Creds {
	return Creds{UID: uint32(os.Getuid()), GID: uint32(os.Getgid()), PID: int32(os.Getpid())}
}

func TestRead(t *testing.T) {
	path := filepath.Join(shortDir(t), "r.sock")
	lis, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("Listen() error = %v", err)
	}
	defer func() { _ = lis.Close() }()
	go func() {
		c, err := net.Dial("unix", path)
		if err == nil {
			time.Sleep(100 * time.Millisecond)
			_ = c.Close()
		}
	}()
	conn, err := lis.Accept()
	if err != nil {
		t.Fatalf("Accept() error = %v", err)
	}
	defer func() { _ = conn.Close() }()

	got, err := Read(conn)
	if err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	if got != self() {
		t.Errorf("Read() = %v, want %v", got, self())
	}

	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen(tcp) error = %v", err)
	}
	defer func() { _ = tcp.Close() }()
	client, err := net.Dial("tcp", tcp.Addr().String())
	if err != nil {
		t.Fatalf("Dial(tcp) error = %v", err)
	}
	defer func() { _ = client.Close() }()
	if _, err := Read(client); !errors.Is(err, ErrNotUnixSocket) {
		t.Errorf("Read(tcp) error = %v, want ErrNotUnixSocket", err)
	}
}

func TestFromContext(t *testing.T) {
	want := Creds{UID: 1000, GID: 1000, PID: 42}
	tests := []struct {
		name    string
		ctx     context.Context
		wantErr bool
	}{
		{name: "peercred peer", ctx: NewContext(context.Background(), want)},
		{name: "pointer auth info", ctx: peer.NewContext(context.Background(), &peer.Peer{AuthInfo: &AuthInfo{Creds: want}})},
		{name: "nil pointer auth info", ctx: peer.NewContext(context.Background(), &peer.Peer{AuthInfo: (*AuthInfo)(nil)}), wantErr: true},
		{name: "no peer", ctx: context.Background(), wantErr: true},
		{name: "no auth info", ctx: peer.NewContext(context.Background(), &peer.Peer{}), wantErr: true},
		{name: "other auth info", ctx: peer.NewContext(context.Background(), &peer.Peer{AuthInfo: credentials.TLSInfo{}}), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := FromContext(tt.ctx)
			if tt.wantErr {
				if status.Code(err) != codes.Unauthenticated {
					t.Fatalf("FromContext() error = %v, want Unauthenticated", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("FromContext() error = %v", err)
			}
			if got != want {
				t.Errorf("FromContext() = %v, want %v", got, want)
			}
		})
	}
}

func TestCreds(t *testing.T) {
	c := Creds{UID: 1000, GID: 100, PID: 7}
	if got := c.String(); got != "uid=1000 gid=100 pid=7" {
		t.Errorf("String() = %q", got)
	}
	if c.IsRoot() || !(Creds{}).IsRoot() {
		t.Error("IsRoot() is wrong")
	}
	if (AuthInfo{}).AuthType() != AuthType {
		t.Errorf("AuthType() = %q", (AuthInfo{}).AuthType())
	}
}

func TestTransportCredentials(t *testing.T) {
	tc := NewTransportCredentials()
	if tc.Info().SecurityProtocol != AuthType {
		t.Errorf("Info() = %+v", tc.Info())
	}
	if tc.Clone() == nil {
		t.Error("Clone() = nil")
	}
	if _, _, err := tc.ClientHandshake(context.Background(), "x", nil); err == nil {
		t.Error("ClientHandshake() error = nil, want an error")
	}
}

func TestInterceptors(t *testing.T) {
	ok := func(context.Context, any) (any, error) { return "ran", nil }
	tests := []struct {
		name     string
		ctx      context.Context
		wantCode codes.Code
	}{
		{name: "authenticated", ctx: NewContext(context.Background(), self())},
		{name: "unauthenticated", ctx: context.Background(), wantCode: codes.Unauthenticated},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := UnaryServerInterceptor(tt.ctx, nil, &grpc.UnaryServerInfo{}, ok)
			if status.Code(err) != tt.wantCode {
				t.Fatalf("UnaryServerInterceptor() error = %v, want %v", err, tt.wantCode)
			}
			if (got == "ran") != (tt.wantCode == codes.OK) {
				t.Errorf("handler ran = %t, want %t", got == "ran", tt.wantCode == codes.OK)
			}
			ran := false
			err = StreamServerInterceptor(nil, fakeStream{ctx: tt.ctx}, &grpc.StreamServerInfo{},
				func(any, grpc.ServerStream) error { ran = true; return nil })
			if status.Code(err) != tt.wantCode || ran != (tt.wantCode == codes.OK) {
				t.Errorf("StreamServerInterceptor() error = %v, ran = %t", err, ran)
			}
		})
	}
}

type fakeStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (f fakeStream) Context() context.Context { return f.ctx }

// peerRecorder is a health server that records the peer credentials of each Check call.
type peerRecorder struct {
	healthpb.HealthServer
	got chan Creds
}

func (p *peerRecorder) Check(ctx context.Context, req *healthpb.HealthCheckRequest) (*healthpb.HealthCheckResponse, error) {
	c, err := FromContext(ctx)
	if err != nil {
		return nil, err
	}
	p.got <- c
	return p.HealthServer.Check(ctx, req)
}

// TestServerOverSockets serves gRPC with these credentials over a unix socket, where the peer's credentials reach
// the handler, and over TCP, where every connection is refused during the handshake.
func TestServerOverSockets(t *testing.T) {
	tests := []struct {
		name     string
		network  string
		wantCode codes.Code
	}{
		{name: "unix socket", network: "unix"},
		{name: "tcp refused", network: "tcp", wantCode: codes.Unavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var lis net.Listener
			var target string
			var err error
			if tt.network == "unix" {
				path := filepath.Join(shortDir(t), "g.sock")
				lis, err = net.Listen("unix", path)
				target = "unix://" + path
			} else {
				lis, err = net.Listen("tcp", "127.0.0.1:0")
				if err == nil {
					target = lis.Addr().String()
				}
			}
			if err != nil {
				t.Fatalf("Listen() error = %v", err)
			}
			rec := &peerRecorder{HealthServer: health.NewServer(), got: make(chan Creds, 1)}
			srv := grpc.NewServer(grpc.Creds(NewTransportCredentials()), grpc.ChainUnaryInterceptor(UnaryServerInterceptor))
			healthpb.RegisterHealthServer(srv, rec)
			go func() { _ = srv.Serve(lis) }()
			t.Cleanup(srv.Stop)

			conn, err := grpc.NewClient(target, grpc.WithTransportCredentials(insecure.NewCredentials()))
			if err != nil {
				t.Fatalf("NewClient() error = %v", err)
			}
			defer func() { _ = conn.Close() }()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_, err = healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{})
			if status.Code(err) != tt.wantCode {
				t.Fatalf("Check() error = %v, want %v", err, tt.wantCode)
			}
			if tt.wantCode != codes.OK {
				return
			}
			if got := <-rec.got; got != self() {
				t.Errorf("handler saw %v, want %v", got, self())
			}
		})
	}
}
