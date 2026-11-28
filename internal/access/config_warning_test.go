package access

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"locker/internal/config"
	"locker/internal/lock"
)

// TestConfigurationWarnings checks that a deprecated-settings warning keeps the loaded configuration and is sent
// to the debug logger only, while real load errors still reach the main logger.
func TestConfigurationWarnings(t *testing.T) {
	custom := config.Default()
	custom.BypassUsers = []string{"root", "ops"}
	tests := []struct {
		name      string
		cfg       *config.Configuration
		err       error
		user      string
		wantOK    bool
		wantLog   string
		wantDebug string
	}{
		{name: "deprecated key keeps custom bypass", cfg: custom,
			err: fmt.Errorf("%w: grpc_address is deprecated", config.ErrDeprecatedConfig), user: "ops", wantOK: true,
			wantDebug: "grpc_address is deprecated"},
		{name: "invalid config is logged", cfg: config.Default(),
			err: fmt.Errorf("%w: bad", config.ErrInvalidConfig), user: "ops", wantLog: "built-in defaults"},
		{name: "plain error is logged", cfg: config.Default(), err: errors.New("io"), user: "ops", wantLog: "io"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			log, debug := &testLogger{}, &testLogger{}
			c := NewChecker(
				WithConfigLoader(func() (*config.Configuration, error) { return tt.cfg, tt.err }),
				WithLockfileReader(func(string) (*lock.LockFile, error) { return activeLock(), nil }),
				WithGroupChecker(func(string, string) (bool, error) { return false, nil }),
				WithClock(func() time.Time { return testNow }),
				WithLogger(log.logf),
				WithDebugLogger(debug.logf),
			)
			ok, _ := c.CheckAccess(tt.user)
			if ok != tt.wantOK {
				t.Errorf("CheckAccess() = %t, want %t", ok, tt.wantOK)
			}
			logs, debugs := log.joined(), debug.joined()
			if tt.wantLog != "" && !strings.Contains(logs, tt.wantLog) {
				t.Errorf("logs = %q, want %q", logs, tt.wantLog)
			}
			if tt.wantDebug != "" {
				if !strings.Contains(debugs, tt.wantDebug) {
					t.Errorf("debug logs = %q, want %q", debugs, tt.wantDebug)
				}
				if strings.Contains(logs, tt.wantDebug) {
					t.Errorf("warning reached the main log: %q", logs)
				}
			}
		})
	}
}
