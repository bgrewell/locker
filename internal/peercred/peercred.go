// Package peercred authenticates gRPC clients connected over a unix socket by the kernel-reported credentials of
// the connecting process (SO_PEERCRED).
//
// TransportCredentials reads the peer's uid, gid and pid when a connection is accepted and attaches them to every
// RPC on that connection as the peer's AuthInfo. Handlers read them back with FromContext. The credentials are
// those of the process at the time it called connect(2); they cannot be forged by the client.
package peercred

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

// AuthType is the authentication type reported by AuthInfo.
const AuthType = "peercred"

// ErrNotUnixSocket is returned (wrapped) by the server handshake when a connection is not a unix socket.
var ErrNotUnixSocket = errors.New("connection is not a unix socket")

// Creds holds the credentials of the process at the other end of a unix socket.
type Creds struct {
	// UID is the peer's effective user ID.
	UID uint32
	// GID is the peer's effective group ID.
	GID uint32
	// PID is the peer's process ID when it connected.
	PID int32
}

// String returns the credentials as "uid=<uid> gid=<gid> pid=<pid>".
func (c Creds) String() string {
	return "uid=" + strconv.FormatUint(uint64(c.UID), 10) + " gid=" + strconv.FormatUint(uint64(c.GID), 10) +
		" pid=" + strconv.FormatInt(int64(c.PID), 10)
}

// IsRoot reports whether the peer runs as root.
func (c Creds) IsRoot() bool { return c.UID == 0 }

// AuthInfo is the credentials.AuthInfo attached to connections accepted by TransportCredentials.
type AuthInfo struct {
	credentials.CommonAuthInfo
	// Creds are the peer's credentials.
	Creds Creds
}

// AuthType returns AuthType.
func (AuthInfo) AuthType() string { return AuthType }

// FromContext returns the peer credentials of the RPC whose context is ctx. It returns an error with code
// codes.Unauthenticated when the RPC did not arrive over a connection accepted by TransportCredentials.
func FromContext(ctx context.Context) (Creds, error) {
	p, ok := peer.FromContext(ctx)
	if !ok || p == nil {
		return Creds{}, status.Error(codes.Unauthenticated, "no peer information")
	}
	switch ai := p.AuthInfo.(type) {
	case AuthInfo:
		return ai.Creds, nil
	case *AuthInfo:
		if ai != nil {
			return ai.Creds, nil
		}
	}
	return Creds{}, status.Error(codes.Unauthenticated, "the client is not connected over the lockerd unix socket")
}

// NewContext returns a copy of ctx carrying a peer authenticated with creds, as TransportCredentials would attach
// it. It lets tests and in-process callers invoke handlers directly.
func NewContext(ctx context.Context, creds Creds) context.Context {
	return peer.NewContext(ctx, &peer.Peer{
		Addr:     &net.UnixAddr{Name: "@", Net: "unix"},
		AuthInfo: AuthInfo{CommonAuthInfo: credentials.CommonAuthInfo{SecurityLevel: credentials.PrivacyAndIntegrity}, Creds: creds},
	})
}

// UnaryServerInterceptor rejects, with codes.Unauthenticated, every unary RPC that does not carry peer
// credentials, before the handler runs.
func UnaryServerInterceptor(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	if _, err := FromContext(ctx); err != nil {
		return nil, err
	}
	return handler(ctx, req)
}

// StreamServerInterceptor rejects, with codes.Unauthenticated, every streaming RPC that does not carry peer
// credentials.
func StreamServerInterceptor(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	if _, err := FromContext(ss.Context()); err != nil {
		return err
	}
	return handler(srv, ss)
}

// Read returns the credentials of the process at the other end of conn, which must be a *net.UnixConn.
func Read(conn net.Conn) (Creds, error) {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return Creds{}, fmt.Errorf("%w: %T", ErrNotUnixSocket, conn)
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return Creds{}, fmt.Errorf("access socket: %w", err)
	}
	var cred *unix.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return Creds{}, fmt.Errorf("access socket: %w", err)
	}
	if credErr != nil {
		return Creds{}, fmt.Errorf("read SO_PEERCRED: %w", credErr)
	}
	return Creds{UID: cred.Uid, GID: cred.Gid, PID: cred.Pid}, nil
}

// transportCredentials implements credentials.TransportCredentials for the server side of a unix socket.
type transportCredentials struct{}

// NewTransportCredentials returns server-side transport credentials that accept only unix socket connections and
// attach the peer's SO_PEERCRED credentials to them as an AuthInfo. No bytes are exchanged during the handshake,
// so clients connect with insecure credentials. A connection that is not a unix socket, or whose credentials
// cannot be read, is refused.
func NewTransportCredentials() credentials.TransportCredentials {
	return transportCredentials{}
}

// ClientHandshake refuses to run: these credentials are for servers only.
func (transportCredentials) ClientHandshake(context.Context, string, net.Conn) (net.Conn, credentials.AuthInfo, error) {
	return nil, nil, errors.New("peercred: client handshake is not supported")
}

// ServerHandshake reads the credentials of the process at the other end of conn.
func (transportCredentials) ServerHandshake(conn net.Conn) (net.Conn, credentials.AuthInfo, error) {
	creds, err := Read(conn)
	if err != nil {
		return nil, nil, fmt.Errorf("peercred: %w", err)
	}
	return conn, AuthInfo{
		// The connection never leaves the host, so it is as private as the kernel makes it.
		CommonAuthInfo: credentials.CommonAuthInfo{SecurityLevel: credentials.PrivacyAndIntegrity},
		Creds:          creds,
	}, nil
}

// Info describes the protocol.
func (transportCredentials) Info() credentials.ProtocolInfo {
	return credentials.ProtocolInfo{SecurityProtocol: AuthType}
}

// Clone returns a copy of the credentials.
func (t transportCredentials) Clone() credentials.TransportCredentials { return t }

// OverrideServerName does nothing; the credentials do not use a server name. It is deprecated in gRPC but still
// part of the interface.
func (transportCredentials) OverrideServerName(string) error { return nil }
