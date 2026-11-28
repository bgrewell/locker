package server

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"

	locker "locker/api/go"
	"locker/internal/lock"
	"locker/internal/peercred"
	"locker/internal/session"
)

// recorder captures what the server asked the identity functions about.
type recorder struct {
	mu   sync.Mutex
	uids []uint32
	pids []int32
}

func (r *recorder) uid(u uint32) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.uids = append(r.uids, u)
}

func (r *recorder) pid(p int32) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pids = append(r.pids, p)
}

// serveOnSocket serves svc on a unix socket in a temporary directory with peer-credential authentication and
// returns a connected client.
func serveOnSocket(t *testing.T, svc locker.LockerServiceServer) locker.LockerServiceClient {
	t.Helper()
	dir, err := os.MkdirTemp("", "srv")
	if err != nil {
		t.Fatalf("MkdirTemp() error = %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatalf("Chmod() error = %v", err)
	}
	path := filepath.Join(dir, "d.sock")
	lis, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("Listen() error = %v", err)
	}
	srv := grpc.NewServer(
		grpc.Creds(peercred.NewTransportCredentials()),
		grpc.ChainUnaryInterceptor(peercred.UnaryServerInterceptor),
	)
	locker.RegisterLockerServiceServer(srv, svc)
	go func() {
		_ = srv.Serve(lis) // Serve returns when the server is stopped at the end of the test.
	}()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient("unix://"+path, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return locker.NewLockerServiceClient(conn)
}

// TestRPCsOverUnixSocket runs the RPCs through a real unix socket and checks that the server identifies the
// caller by its kernel credentials: the test process's own uid and pid, whatever the request says.
func TestRPCsOverUnixSocket(t *testing.T) {
	uid, pid := uint32(os.Getuid()), int32(os.Getpid())
	tests := []struct {
		name     string
		groups   []string
		holder   *lock.LockFile
		call     func(ctx context.Context, c locker.LockerServiceClient) error
		wantCode codes.Code
		check    func(t *testing.T, ctrl *fakeController)
	}{
		{
			name:   "lock as member",
			groups: []string{"me", "locker"},
			call: func(ctx context.Context, c locker.LockerServiceClient) error {
				_, err := c.Lock(ctx, &locker.LockRequest{User: "root", Uid: 0, SessionId: "1", Tty: "pts/0", UnlockOnExit: true})
				return err
			},
			check: func(t *testing.T, ctrl *fakeController) {
				if ctrl.locked == nil || ctrl.locked.User != "me" || ctrl.locked.UID != int(uid) {
					t.Fatalf("locked = %+v, want holder me (uid %d)", ctrl.locked, uid)
				}
				if ctrl.locked.Session != "9" || ctrl.locked.TTY != "pts/7" {
					t.Errorf("session = %q/%q, want 9/pts/7", ctrl.locked.Session, ctrl.locked.TTY)
				}
			},
		},
		{
			name:   "lock as non-member",
			groups: []string{"me"},
			call: func(ctx context.Context, c locker.LockerServiceClient) error {
				_, err := c.Lock(ctx, &locker.LockRequest{})
				return err
			},
			wantCode: codes.PermissionDenied,
		},
		{
			name:   "unlock own lock",
			holder: &lock.LockFile{User: "me", UID: int(uid)},
			call: func(ctx context.Context, c locker.LockerServiceClient) error {
				_, err := c.Unlock(ctx, &locker.UnlockRequest{})
				return err
			},
		},
		{
			name:   "unlock someone else's lock",
			holder: &lock.LockFile{User: "other", UID: int(uid) + 1},
			call: func(ctx context.Context, c locker.LockerServiceClient) error {
				_, err := c.Unlock(ctx, &locker.UnlockRequest{})
				return err
			},
			wantCode: codes.PermissionDenied,
		},
		{
			name: "status",
			call: func(ctx context.Context, c locker.LockerServiceClient) error {
				_, err := c.Status(ctx, &locker.StatusRequest{})
				return err
			},
		},
		{
			name: "email of another user",
			call: func(ctx context.Context, c locker.LockerServiceClient) error {
				_, err := c.Email(ctx, &locker.EmailRequest{Username: "someone-else"})
				return err
			},
			wantCode: codes.PermissionDenied,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if uid == 0 && tt.wantCode == codes.PermissionDenied {
				t.Skip("root is allowed everything")
			}
			rec := &recorder{}
			ctrl := &fakeController{lockfile: tt.holder, status: lock.StatusUnlocked}
			svc := NewLockerServiceServer(ctrl, nil,
				WithUserName(func(_ context.Context, u uint32) (string, error) { rec.uid(u); return "me", nil }),
				WithGroups(func(_ context.Context, u uint32) ([]string, error) { rec.uid(u); return tt.groups, nil }),
				WithSessionOf(func(_ context.Context, p int32) (string, error) { rec.pid(p); return "9", nil }),
				WithSessionQuery(func(context.Context, string) (session.Info, error) {
					return session.Info{State: "active", UID: int(uid), TTY: "pts/7"}, nil
				}),
			)
			client := serveOnSocket(t, svc)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			err := tt.call(ctx, client)
			checkCode(t, tt.name, err, tt.wantCode, "")
			rec.mu.Lock()
			defer rec.mu.Unlock()
			for _, u := range rec.uids {
				if u != uid {
					t.Errorf("server resolved uid %d, want the peer uid %d", u, uid)
				}
			}
			for _, p := range rec.pids {
				if p != pid {
					t.Errorf("server looked up the session of pid %d, want the peer pid %d", p, pid)
				}
			}
			if tt.check != nil {
				tt.check(t, ctrl)
			}
		})
	}
}
