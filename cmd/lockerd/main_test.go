package main

import (
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.uber.org/fx"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"locker/internal/config"
	"locker/internal/session"
)

// env returns a getenv function backed by vars.
func env(vars map[string]string) func(string) string {
	return func(k string) string { return vars[k] }
}

func TestResolveConfigPath(t *testing.T) {
	tests := []struct {
		name         string
		args         []string
		vars         map[string]string
		wantPath     string
		wantExplicit bool
		wantErr      bool
		wantHelp     bool
	}{
		{name: "default", wantPath: config.DefaultPath},
		{name: "env", vars: map[string]string{configEnv: "/srv/locker.yaml"}, wantPath: "/srv/locker.yaml", wantExplicit: true},
		{name: "flag", args: []string{"--config", "/opt/locker.yaml"}, wantPath: "/opt/locker.yaml", wantExplicit: true},
		{name: "flag with equals", args: []string{"-config=/opt/locker.yaml"}, wantPath: "/opt/locker.yaml", wantExplicit: true},
		{
			name: "flag wins over env", args: []string{"--config", "/opt/locker.yaml"},
			vars: map[string]string{configEnv: "/srv/locker.yaml"}, wantPath: "/opt/locker.yaml", wantExplicit: true,
		},
		{name: "unknown flag", args: []string{"--verbose"}, wantErr: true},
		{name: "missing flag value", args: []string{"--config"}, wantErr: true},
		{name: "positional argument", args: []string{"extra"}, wantErr: true},
		{name: "help", args: []string{"-h"}, wantErr: true, wantHelp: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path, explicit, err := resolveConfigPath(tt.args, env(tt.vars), io.Discard)
			if (err != nil) != tt.wantErr {
				t.Fatalf("resolveConfigPath() error = %v, wantErr %v", err, tt.wantErr)
			}
			if got := errors.Is(err, flag.ErrHelp); got != tt.wantHelp {
				t.Errorf("errors.Is(err, flag.ErrHelp) = %v, want %v", got, tt.wantHelp)
			}
			if path != tt.wantPath || explicit != tt.wantExplicit {
				t.Errorf("resolveConfigPath() = %q, %v; want %q, %v", path, explicit, tt.wantPath, tt.wantExplicit)
			}
		})
	}
}

func TestLoggerConfig(t *testing.T) {
	entry := zapcore.Entry{
		Level:   zapcore.InfoLevel,
		Time:    time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC),
		Message: "lock acquired",
	}
	tests := []struct {
		name          string
		level         string
		vars          map[string]string
		wantLevel     zapcore.Level
		wantTimestamp bool
		wantErr       bool
	}{
		{name: "info outside journald", level: "info", wantLevel: zapcore.InfoLevel, wantTimestamp: true},
		{name: "debug", level: "debug", wantLevel: zapcore.DebugLevel, wantTimestamp: true},
		{name: "warn", level: "warn", wantLevel: zapcore.WarnLevel, wantTimestamp: true},
		{name: "error", level: "error", wantLevel: zapcore.ErrorLevel, wantTimestamp: true},
		{name: "journald omits timestamps", level: "info", vars: map[string]string{"JOURNAL_STREAM": "8:1234"},
			wantLevel: zapcore.InfoLevel},
		{name: "invalid level", level: "verbose", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			zc, err := loggerConfig(tt.level, env(tt.vars))
			if (err != nil) != tt.wantErr {
				t.Fatalf("loggerConfig() error = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil {
				return
			}
			if got := zc.Level.Level(); got != tt.wantLevel {
				t.Errorf("level = %v, want %v", got, tt.wantLevel)
			}
			if zc.Encoding != "console" || zc.Development || zc.Sampling != nil {
				t.Errorf("config = encoding %q, development %v, sampling %v; want console, false, nil",
					zc.Encoding, zc.Development, zc.Sampling)
			}

			buf, err := zapcore.NewConsoleEncoder(zc.EncoderConfig).EncodeEntry(entry, nil)
			if err != nil {
				t.Fatalf("EncodeEntry() error = %v", err)
			}
			line := buf.String()
			if strings.Contains(line, "\x1b[") {
				t.Errorf("log line %q contains colour codes", line)
			}
			if !strings.Contains(line, "INFO") || !strings.Contains(line, "lock acquired") {
				t.Errorf("log line %q lacks level or message", line)
			}
			if got := strings.Contains(line, "2026-03-01T12:00:00"); got != tt.wantTimestamp {
				t.Errorf("log line %q has ISO 8601 timestamp = %v, want %v", line, got, tt.wantTimestamp)
			}
		})
	}
}

func TestNewLogger(t *testing.T) {
	if _, err := NewLogger("verbose", env(nil)); err == nil {
		t.Error("NewLogger(verbose) error = nil, want an error")
	}
	log, err := NewLogger("warn", env(nil))
	if err != nil {
		t.Fatalf("NewLogger() error = %v", err)
	}
	if log.Core().Enabled(zapcore.InfoLevel) || !log.Core().Enabled(zapcore.WarnLevel) {
		t.Error("NewLogger(warn) does not filter at warn")
	}
}

func TestLoadConfigFallsBackToDefaults(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatalf("Chmod() error = %v", err)
	}
	// A file owned by the test user is untrusted unless the tests run as root.
	untrusted := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(untrusted, []byte("fail_open: true\n"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	invalid := filepath.Join(dir, "invalid.yaml")
	if err := os.WriteFile(invalid, []byte("no_such_key: 1\n"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	tests := []struct {
		name     string
		path     string
		explicit bool
		skipRoot bool
	}{
		{name: "missing default path", path: filepath.Join(dir, "missing.yaml")},
		{name: "missing explicit path", path: filepath.Join(dir, "missing.yaml"), explicit: true},
		{name: "invalid file", path: invalid, explicit: true},
		{name: "untrusted file", path: untrusted, explicit: true, skipRoot: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.skipRoot && os.Geteuid() == 0 {
				t.Skip("a file created by root is trusted")
			}
			cfg, log, err := loadConfig(tt.path, tt.explicit, env(map[string]string{"JOURNAL_STREAM": "1:1"}))
			if err != nil {
				t.Fatalf("loadConfig() error = %v", err)
			}
			if log == nil {
				t.Fatal("loadConfig() returned a nil logger")
			}
			if !reflect.DeepEqual(cfg, config.Default()) {
				t.Errorf("loadConfig() = %+v, want defaults", cfg)
			}
		})
	}
}

func TestIsNotExist(t *testing.T) {
	dir := t.TempDir()
	existing := filepath.Join(dir, "present")
	if err := os.WriteFile(existing, []byte("x"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	tests := []struct {
		path string
		want bool
	}{
		{path: existing, want: false},
		{path: filepath.Join(dir, "absent"), want: true},
	}
	for _, tt := range tests {
		if got := isNotExist(tt.path); got != tt.want {
			t.Errorf("isNotExist(%q) = %v, want %v", tt.path, got, tt.want)
		}
	}
}

func TestAppOptionsGraph(t *testing.T) {
	if err := fx.ValidateApp(appOptions(config.Default(), zap.NewNop())); err != nil {
		t.Fatalf("ValidateApp() error = %v", err)
	}
}

func TestNewControllerUsesSessionChecker(t *testing.T) {
	if _, ok := NewSessionChecker().(*session.Checker); !ok {
		t.Errorf("NewSessionChecker() = %T, want *session.Checker", NewSessionChecker())
	}
	if NewController(config.Default(), zap.NewNop(), NewSessionChecker()) == nil {
		t.Error("NewController() = nil")
	}
}

func TestWarnIfPAMMismatch(t *testing.T) {
	const warning = "LOCKS WILL NOT BE ENFORCED AT LOGIN"
	moved := config.Default()
	moved.LockFileLocation = "/srv/locker/locker.lock"
	loader := func(cfg *config.Configuration, err error) func() (*config.Configuration, error) {
		return func() (*config.Configuration, error) { return cfg, err }
	}

	tests := []struct {
		name     string
		path     string
		cfg      *config.Configuration
		loadPAM  func() (*config.Configuration, error)
		wantWarn bool
	}{
		{name: "default path never warns", path: config.DefaultPath, cfg: moved, loadPAM: loader(config.Default(), nil)},
		{name: "default path uncleaned", path: "/etc/locker/./config.yaml", cfg: moved, loadPAM: loader(config.Default(), nil)},
		{name: "same lockfile", path: "/srv/locker.yaml", cfg: config.Default(), loadPAM: loader(config.Default(), nil)},
		{name: "different lockfile", path: "/srv/locker.yaml", cfg: moved, loadPAM: loader(config.Default(), nil), wantWarn: true},
		{name: "pam config also moved", path: "/srv/locker.yaml", cfg: moved, loadPAM: loader(moved, nil)},
		{name: "pam config unloadable uses defaults", path: "/srv/locker.yaml", cfg: moved,
			loadPAM: loader(nil, errors.New("untrusted")), wantWarn: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			core, logs := observer.New(zapcore.DebugLevel)
			warnIfPAMMismatch(zap.New(core), tt.path, tt.cfg, tt.loadPAM)
			entries := logs.FilterMessageSnippet(warning).All()
			if got := len(entries) == 1; got != tt.wantWarn {
				t.Fatalf("warned = %v, want %v (logs %v)", got, tt.wantWarn, logs.All())
			}
			if tt.wantWarn && entries[0].Level != zapcore.WarnLevel {
				t.Errorf("level = %v, want warn", entries[0].Level)
			}
		})
	}
}
