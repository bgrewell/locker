package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"go.uber.org/fx"
	"go.uber.org/zap"
	"google.golang.org/grpc"

	locker "locker/api/go"
	"locker/internal/config"
	"locker/internal/nss"
	"locker/internal/peercred"
	"locker/internal/unixsock"
	"locker/pkg/server"
)

// groupLookupTimeout bounds each lookup of the locker group.
const groupLookupTimeout = 10 * time.Second

// Group lookup retry schedule: every groupRetryFastDelay for groupRetryFastAttempts attempts (three minutes),
// then every groupRetrySlowDelay until the lookup gives an answer or lockerd stops.
const (
	groupRetryFastDelay    = 10 * time.Second
	groupRetryFastAttempts = 18
	groupRetrySlowDelay    = time.Minute
)

// groupNotFoundGrace is how long after start-up a "group not found" answer is still retried, because SSSD that is
// not ready yet also makes getent report a missing group.
const groupNotFoundGrace = groupRetryFastAttempts * groupRetryFastDelay

// GroupIDFunc returns the ID of the named group, or an error wrapping nss.ErrNotFound if there is no such group.
type GroupIDFunc func(ctx context.Context, name string) (uint32, error)

// groupRetryDelay returns how long to wait before retry attempt n (counting from 0).
func groupRetryDelay(n int) time.Duration {
	if n < groupRetryFastAttempts {
		return groupRetryFastDelay
	}
	return groupRetrySlowDelay
}

// groupRetrier keeps looking up the locker group after it could not be looked up at start-up, for example because
// SSSD was not ready yet, and hands the socket to the group once it resolves.
type groupRetrier struct {
	path     string
	group    string
	lookup   GroupIDFunc
	setGroup func(path string, gid int) error
	delay    func(attempt int) time.Duration
	log      *zap.Logger
	now      func() time.Time
	// notFoundUntil is the time until which a "not found" answer is treated as NSS not being ready yet.
	notFoundUntil time.Time
}

// run retries until the group resolves, NSS reports that it does not exist after notFoundUntil, the socket cannot
// be changed or ctx ends. It logs once when it gives the socket to the group, and once if it gives up.
func (r *groupRetrier) run(ctx context.Context) {
	timer := time.NewTimer(r.delay(0))
	defer timer.Stop()
	for attempt := 0; ; attempt++ {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		lctx, cancel := context.WithTimeout(ctx, groupLookupTimeout)
		gid, err := r.lookup(lctx, r.group)
		cancel()
		switch {
		case err == nil:
			if err := r.setGroup(r.path, int(gid)); err != nil {
				r.log.Error("the '"+r.group+"' group is now available, but the socket could not be given to it; "+
					"restart lockerd", zap.String("socket", r.path), zap.Uint32("gid", gid), zap.Error(err))
				return
			}
			r.log.Info("the '"+r.group+"' group is now available; members can use the locker CLI again",
				zap.String("socket", r.path), zap.String("mode", fmt.Sprintf("%04o", unixsock.GroupMode)),
				zap.Uint32("gid", gid), zap.Int("attempts", attempt+1))
			return
		case errors.Is(err, nss.ErrNotFound) && !r.now().Before(r.notFoundUntil):
			r.log.Warn(missingGroupMessage(r.group), zap.String("socket", r.path))
			return
		case ctx.Err() != nil:
			return
		default:
			r.log.Debug("locker group lookup failed again", zap.String("group", r.group), zap.Error(err),
				zap.Int("attempt", attempt+1))
		}
		timer.Reset(r.delay(attempt + 1))
	}
}

// missingGroupMessage is the warning logged when the locker group does not exist.
func missingGroupMessage(group string) string {
	return "THE '" + group + "' GROUP DOES NOT EXIST: only root can use the locker CLI. Create it with " +
		"'groupadd --system " + group + "', add users with 'usermod -aG " + group + " USER' and restart lockerd"
}

// listenSocket creates the API socket at path. It is owned by the group named group (looked up with groupID) and
// has mode 0660, so root and members of that group can connect.
//
// If the group cannot be found, the socket starts at mode 0600, so only root can connect, and a warning is logged.
// The returned retrier, when run, keeps looking the group up in the background and hands the socket to the group
// once it resolves. A lookup failure (NSS not ready at boot, SSSD down) is retried until lockerd stops. A clean
// "not found" is retried for groupNotFoundGrace after start-up, since SSSD that is not ready yet answers the same
// way; after that a "not found" logs a warning and ends the retries. lockerd starts either way so that existing
// locks keep being enforced. The retrier is nil when the group resolved at once.
func listenSocket(path, group string, groupID GroupIDFunc, log *zap.Logger) (net.Listener, *groupRetrier, error) {
	return listenSocketAt(path, group, groupID, log, time.Now)
}

// listenSocketAt is listenSocket with the clock injected.
func listenSocketAt(path, group string, groupID GroupIDFunc, log *zap.Logger, now func() time.Time) (net.Listener, *groupRetrier, error) {
	ctx, cancel := context.WithTimeout(context.Background(), groupLookupTimeout)
	defer cancel()

	var opts []unixsock.Option
	var retry *groupRetrier
	mode := unixsock.DefaultMode
	gid, err := groupID(ctx, group)
	switch {
	case err == nil:
		opts = append(opts, unixsock.WithGroup(int(gid)))
		mode = unixsock.GroupMode
	case errors.Is(err, nss.ErrNotFound):
		log.Warn("THE '"+group+"' GROUP WAS NOT FOUND: only root can use the locker CLI. lockerd checks again for "+
			groupNotFoundGrace.String()+" in case NSS is not ready yet; otherwise create it with 'groupadd --system "+
			group+"' and restart lockerd", zap.String("socket", path))
	default:
		log.Warn("CANNOT LOOK UP THE '"+group+"' GROUP YET: only root can use the locker CLI until it resolves; "+
			"lockerd keeps retrying in the background", zap.String("socket", path), zap.Error(err))
	}
	if err != nil {
		retry = &groupRetrier{
			path: path, group: group, lookup: groupID, setGroup: unixsock.SetGroup, delay: groupRetryDelay, log: log,
			now: now, notFoundUntil: now().Add(groupNotFoundGrace),
		}
	}

	lis, err := unixsock.Listen(path, opts...)
	if err != nil {
		return nil, nil, fmt.Errorf("listen on %s: %w", path, err)
	}
	fields := []zap.Field{zap.String("socket", path), zap.String("mode", fmt.Sprintf("%04o", mode))}
	if mode == unixsock.GroupMode {
		fields = append(fields, zap.String("group", group), zap.Uint32("gid", gid))
	}
	log.Info("listening on unix socket", fields...)
	return lis, retry, nil
}

// NewGRPCServer creates the gRPC server, registers the LockerService and sets up lifecycle hooks. The server
// listens on the unix socket at cfg.SocketPath and authenticates every connection with the peer's SO_PEERCRED
// credentials; RPCs without them are rejected with codes.Unauthenticated. A background retry of the locker group
// lookup, if one is needed, runs while the server does.
func NewGRPCServer(lc fx.Lifecycle, cfg *config.Configuration, log *zap.Logger, svc locker.LockerServiceServer, res *nss.Resolver) (*grpc.Server, error) {
	lis, retry, err := listenSocket(cfg.SocketPath, server.DefaultLockerGroup, res.GroupID, log)
	if err != nil {
		return nil, err
	}
	srv := newAuthenticatedServer(svc)
	retryCtx, stopRetry := context.WithCancel(context.Background())
	var retryDone sync.WaitGroup

	lc.Append(fx.Hook{
		OnStart: func(ctx context.Context) error {
			log.Info("Starting gRPC server", zap.String("socket", cfg.SocketPath))
			go func() {
				if err := srv.Serve(lis); err != nil {
					log.Error("gRPC server error", zap.Error(err))
				}
			}()
			if retry != nil {
				retryDone.Add(1)
				go func() {
					defer retryDone.Done()
					retry.run(retryCtx)
				}()
			}
			return nil
		},
		OnStop: func(ctx context.Context) error {
			log.Info("Stopping gRPC server")
			stopRetry()
			retryDone.Wait()
			srv.GracefulStop() // Closes the listener, which removes the socket.
			return nil
		},
	})
	return srv, nil
}

// newAuthenticatedServer returns a gRPC server for svc that accepts only unix socket connections, attaches the
// peer credentials to every RPC and rejects RPCs without them.
func newAuthenticatedServer(svc locker.LockerServiceServer) *grpc.Server {
	srv := grpc.NewServer(
		grpc.Creds(peercred.NewTransportCredentials()),
		grpc.ChainUnaryInterceptor(peercred.UnaryServerInterceptor),
		grpc.ChainStreamInterceptor(peercred.StreamServerInterceptor),
	)
	locker.RegisterLockerServiceServer(srv, svc)
	return srv
}
