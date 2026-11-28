// Command lockerd is the locker daemon. It holds the lock state, serves the gRPC API used by the locker CLI and
// releases locks when their unlock conditions are met.
//
// The API is served only on a unix socket (socket_path, by default /run/locker/lockerd.sock) owned by root and the
// locker group with mode 0660, and every RPC is authenticated by the caller's kernel-reported credentials
// (SO_PEERCRED). If the locker group does not exist the socket is restricted to root.
//
// Usage:
//
//	lockerd [--config PATH]
//
// The configuration is read from --config, else from the LOCKER_CONFIG environment variable, else from
// /etc/locker/config.yaml. Only lockerd honours these overrides; the PAM module always reads the fixed path.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"go.uber.org/fx"
	"go.uber.org/fx/fxevent"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"google.golang.org/grpc"

	locker "locker/api/go"
	"locker/internal/config"
	"locker/internal/nss"
	"locker/internal/session"
	"locker/pkg/controller"
	"locker/pkg/server"
)

// configEnv names the environment variable that overrides the configuration path when --config is not given.
const configEnv = "LOCKER_CONFIG"

// NewResolver returns the NSS resolver used to identify callers and to find the locker group.
func NewResolver() *nss.Resolver {
	return nss.New()
}

// NewLockerService returns the LockerService implementation. Callers are resolved through res, and their sessions
// are checked with sc when it is a *session.Checker.
func NewLockerService(ctrl controller.LockController, log *zap.Logger, res *nss.Resolver, sc controller.SessionChecker) locker.LockerServiceServer {
	opts := []server.Option{
		server.WithUserName(res.UserName),
		server.WithGroups(res.GroupNames),
		server.WithLockerGroup(server.DefaultLockerGroup),
	}
	if q, ok := sc.(*session.Checker); ok {
		opts = append(opts, server.WithSessionQuery(q.Query), server.WithUserSession(q.UserSession))
	}
	return server.NewLockerServiceServer(ctrl, log, opts...)
}

// RegisterControllerLifecycle starts the lock controller (restoring any lock left on disk) when the application
// starts and stops its background loops when the application stops.
func RegisterControllerLifecycle(lc fx.Lifecycle, ctrl controller.LockController) {
	lc.Append(fx.Hook{
		OnStart: func(ctx context.Context) error {
			return ctrl.Start()
		},
		OnStop: func(ctx context.Context) error {
			return ctrl.Stop()
		},
	})
}

// NewSessionChecker returns the logind-based session checker used for the unlock-on-exit and unlock-on-idle
// conditions.
func NewSessionChecker() controller.SessionChecker {
	return session.New()
}

// NewController returns the lock controller, wired to the session checker.
func NewController(cfg *config.Configuration, log *zap.Logger, sc controller.SessionChecker) controller.LockController {
	return controller.NewLockController(cfg, log, controller.WithSessionChecker(sc))
}

// resolveConfigPath returns the configuration path selected by the --config flag in args, else by the
// LOCKER_CONFIG variable read through getenv, else config.DefaultPath. explicit reports whether an override was
// used. It returns flag.ErrHelp when args ask for help.
func resolveConfigPath(args []string, getenv func(string) string, usage io.Writer) (path string, explicit bool, err error) {
	fset := flag.NewFlagSet("lockerd", flag.ContinueOnError)
	fset.SetOutput(usage)
	flagPath := fset.String("config", "", "path of the configuration file (overrides $"+configEnv+"; default "+config.DefaultPath+")")
	if err := fset.Parse(args); err != nil {
		return "", false, err
	}
	if fset.NArg() > 0 {
		return "", false, fmt.Errorf("unexpected arguments: %q", fset.Args())
	}
	switch {
	case *flagPath != "":
		return *flagPath, true, nil
	case getenv(configEnv) != "":
		return getenv(configEnv), true, nil
	default:
		return config.DefaultPath, false, nil
	}
}

// loggerConfig returns the zap configuration for level: production settings with a colourless console encoder,
// no sampling (every lock and unlock line is kept) and no stack traces. When getenv reports JOURNAL_STREAM, set by
// systemd when output goes to the journal, timestamps are omitted because journald adds its own; otherwise they
// are ISO 8601. An unknown level is an error.
func loggerConfig(level string, getenv func(string) string) (zap.Config, error) {
	lvl, err := zapcore.ParseLevel(level)
	if err != nil {
		return zap.Config{}, err
	}
	zc := zap.NewProductionConfig()
	zc.Level = zap.NewAtomicLevelAt(lvl)
	zc.Encoding = "console"
	zc.Sampling = nil
	zc.DisableStacktrace = true
	zc.EncoderConfig.EncodeLevel = zapcore.CapitalLevelEncoder
	zc.EncoderConfig.EncodeTime = zapcore.ISO8601TimeEncoder
	if getenv("JOURNAL_STREAM") != "" {
		zc.EncoderConfig.TimeKey = ""
	}
	zc.OutputPaths = []string{"stderr"}
	zc.ErrorOutputPaths = []string{"stderr"}
	return zc, nil
}

// NewLogger returns the daemon logger at the given level. See loggerConfig.
func NewLogger(level string, getenv func(string) string) (*zap.Logger, error) {
	zc, err := loggerConfig(level, getenv)
	if err != nil {
		return nil, err
	}
	return zc.Build()
}

// loadConfig loads the configuration at path and logs the outcome. Load errors are logged and the secure defaults
// are used, so a broken file never stops the daemon from enforcing locks.
func loadConfig(path string, explicit bool, getenv func(string) string) (*config.Configuration, *zap.Logger, error) {
	cfg, loadErr := config.Load(path)
	log, err := NewLogger(cfg.LogLevel, getenv)
	if err != nil {
		return nil, nil, fmt.Errorf("create logger: %w", err)
	}

	switch {
	case config.IsWarning(loadErr):
		log.Warn("configuration has deprecated settings, which are ignored; update the file",
			zap.String("path", path), zap.Error(loadErr))
	case loadErr != nil:
		log.Error("failed to load configuration; using secure defaults", zap.String("path", path), zap.Error(loadErr))
	case explicit && isNotExist(path):
		log.Warn("configuration file not found; using defaults", zap.String("path", path))
	}
	if explicit {
		warnIfPAMMismatch(log, path, cfg, config.ReadConfiguration)
	}
	log.Info("configuration",
		zap.String("path", path),
		zap.String("lock_file_location", cfg.LockFileLocation),
		zap.String("log_level", cfg.LogLevel),
		zap.Bool("fail_open", cfg.FailOpen),
		zap.String("socket_path", cfg.SocketPath),
		zap.Strings("bypass_users", cfg.BypassUsers),
		zap.Strings("bypass_groups", cfg.BypassGroups),
	)
	return cfg, log, nil
}

// warnIfPAMMismatch logs a prominent warning when lockerd was pointed at a configuration file other than
// config.DefaultPath whose lock_file_location differs from the one in the configuration the PAM module reads
// (loaded by loadPAM). The PAM module only ever reads config.DefaultPath, so it would not see locks taken by this
// daemon and logins would not be restricted.
func warnIfPAMMismatch(log *zap.Logger, path string, cfg *config.Configuration, loadPAM func() (*config.Configuration, error)) {
	if filepath.Clean(path) == config.DefaultPath {
		return
	}
	pamCfg, err := loadPAM()
	if pamCfg == nil {
		pamCfg = config.Default()
	}
	if pamCfg.LockFileLocation == cfg.LockFileLocation {
		return
	}
	fields := []zap.Field{
		zap.String("config", path),
		zap.String("lock_file_location", cfg.LockFileLocation),
		zap.String("pam_config", config.DefaultPath),
		zap.String("pam_lock_file_location", pamCfg.LockFileLocation),
	}
	if err != nil {
		fields = append(fields, zap.NamedError("pam_config_error", err))
	}
	log.Warn("LOCKS WILL NOT BE ENFORCED AT LOGIN: the PAM module reads "+config.DefaultPath+
		" and looks for the lockfile elsewhere, so it will not see locks taken by this daemon", fields...)
}

// isNotExist reports whether nothing exists at path.
func isNotExist(path string) bool {
	_, err := os.Lstat(path)
	return errors.Is(err, fs.ErrNotExist)
}

func main() {
	path, explicit, err := resolveConfigPath(os.Args[1:], os.Getenv, os.Stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		fmt.Fprintln(os.Stderr, "lockerd:", err)
		os.Exit(2)
	}
	cfg, log, err := loadConfig(path, explicit, os.Getenv)
	if err != nil {
		fmt.Fprintln(os.Stderr, "lockerd:", err)
		os.Exit(1)
	}
	defer func() {
		_ = log.Sync() // Syncing stderr fails on some terminals; there is nowhere left to report it.
	}()

	fx.New(appOptions(cfg, log)).Run()
}

// appOptions returns the fx options that assemble the daemon from cfg and log.
func appOptions(cfg *config.Configuration, log *zap.Logger) fx.Option {
	return fx.Options(
		fx.WithLogger(func(log *zap.Logger) fxevent.Logger {
			l := &fxevent.ZapLogger{Logger: log}
			l.UseLogLevel(zapcore.DebugLevel)
			return l
		}),
		fx.Supply(cfg, log),
		fx.Provide(
			NewSessionChecker,
			NewController,
			NewResolver,
			NewLockerService,
			NewGRPCServer,
		),
		// The controller hook is registered first so it starts before, and stops after, the gRPC server.
		fx.Invoke(RegisterControllerLifecycle),
		fx.Invoke(func(s *grpc.Server) {}),
	)
}
