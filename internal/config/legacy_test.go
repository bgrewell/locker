package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// legacyConfig is a configuration file as shipped and customised under v0.1.x, when lockerd listened on TCP.
const legacyConfig = `# Locker configuration
---
lock_file_location: "/var/lib/locker/locker.lock"
log_level: "info"
fail_open: false
grpc_address: "localhost:5128"
bypass_users: ["root", "ops"]
bypass_groups: ["wheel"]
`

func TestLoadLegacyConfig(t *testing.T) {
	path := filepath.Join(configDir(t), "config.yaml")
	writeConfig(t, path, legacyConfig, 0o644)

	got, err := Load(path, WithTrustedOwners(os.Geteuid()))
	if !errors.Is(err, ErrDeprecatedConfig) {
		t.Fatalf("Load() error = %v, want ErrDeprecatedConfig", err)
	}
	if !IsWarning(err) {
		t.Errorf("IsWarning(%v) = false, want true", err)
	}
	if !strings.Contains(err.Error(), "line 6: grpc_address is deprecated and ignored") {
		t.Errorf("Load() error = %q, want it to name grpc_address and its line", err)
	}
	want := Default()
	want.BypassUsers = []string{"root", "ops"}
	want.BypassGroups = []string{"wheel"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Load() = %+v, want the file's custom values %+v", got, want)
	}
}

func TestIsWarning(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "deprecated", err: fmt.Errorf("%w: x", ErrDeprecatedConfig), want: true},
		{name: "invalid", err: fmt.Errorf("%w: x", ErrInvalidConfig), want: false},
		{name: "untrusted", err: fmt.Errorf("%w: x", ErrUntrustedConfig), want: false},
		{name: "read error", err: errors.New("permission denied"), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsWarning(tt.err); got != tt.want {
				t.Errorf("IsWarning() = %t, want %t", got, tt.want)
			}
		})
	}
}
